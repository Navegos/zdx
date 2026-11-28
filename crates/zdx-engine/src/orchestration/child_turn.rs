//! Chat turns in a child process (`[engine] chat_turns = "child"`, SPEC §18
//! Chat turn runner): a pilot of running turns outside the engine service.
//!
//! The service keeps everything it owns today: the queue, the thread's run
//! lease, subscriptions, steering, and cancel. Only the turn moves: a child
//! `zdx engine chat-turn` runs [`run_ordinary`], the same function the
//! service runs in process, so the recorded user message, the prompt, and the
//! saved turn are the same.
//!
//! The boundary, per turn:
//! - **Lease.** The service's locked lease file is the child's descriptor 3
//!   ([`ThreadRunLease::adopt_inherited`]): one open file, so the lock is held
//!   while either side has it open. The child closes it once the turn is
//!   saved, before it waits for background commands.
//! - **Input.** A file (`0600`) with the message text and images, or the
//!   rerun flag, removed when the child exits.
//! - **Steers.** The service moves steers from the turn's inbox to a steer
//!   file the child reads at safe points; a steer the child never reported
//!   in `user_message_injected` goes back to the inbox unread.
//! - **Events.** One JSON line per agent event on the child's stdout, then
//!   [`ChildLine::Persisted`] once the turn is on disk. Lines the service
//!   does not know are skipped, so a newer child works under an older
//!   service.
//! - **Cancel.** `SIGINT` to the child, which ends the turn as interrupted
//!   and saves it; after [`CANCEL_GRACE`] the supervisor stops it.
//! - **Thread controls.** A persistent-profile turn's worker tools run in
//!   the service: the child writes [`ChildLine::ToolCall`], and the service
//!   answers on the child's stdin ([`ToolReply`]) after it runs the call with
//!   its own worker manager, as the turn's thread, with the profile's tools
//!   only ([`super::runtime::ThreadControlScope`]). The channel is the
//!   child's own pipes, so no other client can use it. The service refuses
//!   calls once the turn is cancelled or finished, and closes the channel
//!   when the turn ends.
//!
//! Ordinary-thread turns of the chat TUI, editors (ACP), and the bot's
//! Telegram topics, and persistent-profile turns, run here ([`eligible`]).

use std::collections::HashSet;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use anyhow::{Context, Result};
use serde::{Deserialize, Serialize};
use tokio_util::sync::CancellationToken;

use super::protocol::Route;
use super::runtime::{
    OrdinaryClient, OrdinaryTurn, ProfileTurn, TurnRequest, failed, run_ordinary, run_profile,
};
use super::updates::InputImage;
use crate::config::paths;
use crate::core::agent::{AgentEventTx, create_event_channel};
use crate::core::events::{AgentEvent, ToolOutput};
use crate::core::steer::{SteerFile, SteerInbox, SteerItem, SteerSource};
use crate::core::thread_lease::ThreadRunLease;
use crate::core::thread_persistence::ThreadEvent;
use crate::core::workers::{WorkerManager, WorkerSnapshot};
use crate::tools::orchestrator::{OrchestratorTool, RemoteThreadControls};

/// How long a cancelled child gets to save its interrupted turn.
const CANCEL_GRACE: Duration = Duration::from_secs(15);
/// How often the service moves new steers to the child's steer file.
const STEER_POLL: Duration = Duration::from_millis(50);
/// After a stop request, how long the supervisor waits before it kills.
const SHUTDOWN_GRACE: Duration = Duration::from_secs(5);

/// One line of a child turn's stdout.
#[derive(Debug, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ChildLine {
    /// An agent event of the turn, in order. `TurnFinished` comes last, and
    /// only once the turn is on disk.
    Event(Box<AgentEvent>),
    /// The turn is on disk and every event and steer report was written.
    Persisted,
    /// A thread-control tool call of a persistent-profile turn, for the
    /// service to run; answered by a [`ToolReply`] with the same `id`.
    ToolCall {
        id: u64,
        tool: String,
        input: serde_json::Value,
    },
}

/// The service's answer to a [`ChildLine::ToolCall`], one line on the
/// child's stdin.
#[derive(Debug, Serialize, Deserialize)]
pub struct ToolReply {
    pub id: u64,
    pub output: ToolOutput,
}

/// What a child turn reads from its input file. `config_root` is the
/// service's value as is, so config layers resolve the same; `client` picks
/// the instruction layer and the surface, as in the service; so does
/// `route`, which only a Telegram turn of the bot has. A rerun has no text
/// or images (the service refuses them).
#[derive(Debug, Serialize, Deserialize)]
struct ChildInput {
    text: String,
    #[serde(default)]
    route: Option<Route>,
    #[serde(default)]
    images: Vec<InputImage>,
    #[serde(default)]
    rerun: bool,
    config_root: PathBuf,
    client: OrdinaryClient,
    /// A persistent-profile turn, with the thread's workers as the service
    /// held them when the turn started.
    #[serde(default)]
    profile: Option<Vec<WorkerSnapshot>>,
}

/// Whether `request` runs in a child: a turn on an ordinary thread of the
/// chat TUI or an editor (ACP), or a Telegram-routed one of the bot, or a
/// persistent-profile turn. The service keeps a routed turn's delivery hold
/// and the workers; only the turn moves.
#[must_use]
pub fn eligible(request: &TurnRequest) -> bool {
    cfg!(unix)
        && (!request.ordinary
            || match request.route {
                Some(_) => request.client == OrdinaryClient::Service,
                None => matches!(request.client, OrdinaryClient::Chat | OrdinaryClient::Acp),
            })
}

/// The service side: runs `request` as a child turn and resolves once the
/// turn is saved (or the child is gone). The child keeps running afterwards
/// while it waits for its background commands. `workers` runs the
/// thread-control calls of a persistent-profile turn.
pub async fn run_in_child(request: TurnRequest, workers: Arc<WorkerManager>) {
    #[cfg(unix)]
    {
        let events = request.events.clone();
        if let Err(err) = run_in_child_unix(request, workers).await {
            tracing::error!(err = %format!("{err:#}"), "Chat turn in a child process failed");
            let _ = events.send(Arc::new(failed(format!("{err:#}"))));
        }
    }
    #[cfg(not(unix))]
    {
        let _ = workers;
        let _ = request
            .events
            .send(Arc::new(failed("child chat turns need Unix".to_string())));
    }
}

#[cfg(unix)]
#[allow(clippy::too_many_lines)] // one turn's spawn, relay, cancel, and cleanup
async fn run_in_child_unix(request: TurnRequest, workers: Arc<WorkerManager>) -> Result<()> {
    use tokio::io::{AsyncBufReadExt, AsyncReadExt, BufReader};
    use zdx_tools::process_supervisor::SupervisedCommand;

    let TurnRequest {
        thread_id,
        ordinary,
        workers: worker_snapshots,
        client,
        rerun,
        config_root,
        route,
        text,
        images,
        events,
        cancel,
        steer,
        run_lease,
        ..
    } = request;
    let lease = super::runtime::lease_for_turn(&thread_id, run_lease)?;

    let dir = turn_files_dir();
    std::fs::create_dir_all(&dir).with_context(|| format!("create {}", dir.display()))?;
    let name = uuid::Uuid::new_v4();
    let files = TurnFiles {
        input: dir.join(format!("{name}.input.json")),
        steer: dir.join(format!("{name}.steer.jsonl")),
    };
    let input = ChildInput {
        text,
        route,
        images,
        rerun,
        config_root: config_root.clone(),
        client,
        profile: (!ordinary).then_some(worker_snapshots),
    };
    // A profile turn's thread controls: the scope is the service's own view
    // of the thread. When it cannot be loaded, every call is refused; the
    // child's own preparation then fails the turn as the service would.
    let controls = if ordinary {
        None
    } else {
        Some(
            match super::runtime::ThreadControlScope::load(&thread_id, &config_root) {
                Ok(scope) => Some(Arc::new(scope)),
                Err(err) => {
                    tracing::warn!(thread = %thread_id, err = %format!("{err:#}"), "Thread controls of the child turn are unavailable");
                    None
                }
            },
        )
    };
    let (reply_tx, reply_task) = match &controls {
        Some(_) => {
            use std::os::unix::net::UnixStream;
            let (ours, theirs) = UnixStream::pair()?;
            ours.set_nonblocking(true)?;
            let ours = tokio::net::UnixStream::from_std(ours)?;
            let (tx, rx) = tokio::sync::mpsc::unbounded_channel::<ToolReply>();
            (
                Some(tx),
                Some((theirs, tokio::spawn(write_replies(ours, rx)))),
            )
        }
        None => (None, None),
    };
    write_private(&files.input, &serde_json::to_vec(&input)?)
        .with_context(|| format!("write {}", files.input.display()))?;

    let saved_lines = line_count(&thread_file(&thread_id));
    let program = std::env::current_exe().context("locate the zdx binary")?;
    let mut command = SupervisedCommand::new(&program);
    command
        .args([
            "--root".as_ref(),
            config_root.as_os_str(),
            "engine".as_ref(),
            "chat-turn".as_ref(),
            "--thread".as_ref(),
            thread_id.as_ref(),
            "--input".as_ref(),
            files.input.as_os_str(),
            "--steer-file".as_ref(),
            files.steer.as_os_str(),
            "--run-lease-fd".as_ref(),
            "3".as_ref(),
        ])
        .current_dir(&config_root)
        .pass_fd3(lease.as_raw_fd());
    match &reply_task {
        Some((theirs, _)) => {
            use std::os::fd::AsRawFd as _;
            command.stdin_from(theirs.as_raw_fd());
        }
        None => {
            command.stdin_null();
        }
    }
    let mut child = command
        .spawn(SHUTDOWN_GRACE)
        .await
        .context("start the chat turn process")?;
    // Only the child keeps its end of the thread-control channel.
    let reply_task = reply_task.map(|(theirs, task)| {
        drop(theirs);
        task
    });
    let pid = child.identity.pid;
    tracing::info!(thread = %thread_id, pid, "Chat turn runs in a child process");
    let stdout = child.stdout.take().context("chat turn stdout")?;
    let mut stderr = child.stderr.take().context("chat turn stderr")?;
    let stderr_task = tokio::spawn(async move {
        let mut text = String::new();
        let _ = stderr.read_to_string(&mut text).await;
        text
    });

    let bridge = SteerBridge::new(steer.clone(), files.steer.clone());
    let mut lines = BufReader::new(stdout).lines();
    let mut injected: HashSet<String> = HashSet::new();
    let mut persisted = false;
    let mut finished = false;
    let mut interrupted_at: Option<tokio::time::Instant> = None;
    let mut steer_tick = tokio::time::interval(STEER_POLL);
    loop {
        let grace = async {
            match interrupted_at {
                Some(at) => tokio::time::sleep_until(at + CANCEL_GRACE).await,
                None => std::future::pending().await,
            }
        };
        tokio::select! {
            line = lines.next_line() => {
                let Ok(Some(line)) = line else { break };
                match serde_json::from_str::<ChildLine>(&line) {
                    Ok(ChildLine::Event(event)) => {
                        match &*event {
                            AgentEvent::UserMessageInjected { id, .. } => {
                                injected.insert(id.clone());
                            }
                            AgentEvent::TurnFinished { .. } => finished = true,
                            _ => {}
                        }
                        let _ = events.send(Arc::new(*event));
                    }
                    Ok(ChildLine::Persisted) => {
                        persisted = true;
                        break;
                    }
                    Ok(ChildLine::ToolCall { id, tool, input }) => {
                        let Some(tx) = reply_tx.clone() else {
                            tracing::warn!(thread = %thread_id, "Skipped a thread-control call of a turn without thread controls");
                            continue;
                        };
                        let scope = controls.clone().flatten();
                        let ended = finished || interrupted_at.is_some();
                        let manager = Arc::clone(&workers);
                        tokio::spawn(async move {
                            let output = match scope {
                                _ if ended => ToolOutput::failure(
                                    "turn_ended",
                                    "This turn has ended; its thread controls are closed",
                                    None,
                                ),
                                Some(scope) => scope.call(&manager, &tool, &input).await,
                                None => ToolOutput::failure(
                                    "orchestrator_unavailable",
                                    "The engine service could not load this thread's controls",
                                    None,
                                ),
                            };
                            let _ = tx.send(ToolReply { id, output });
                        });
                    }
                    Err(err) => {
                        tracing::warn!(thread = %thread_id, %err, "Skipped an unknown chat turn line");
                    }
                }
            }
            () = cancel.cancelled(), if interrupted_at.is_none() => {
                // SAFETY: `pid` is the supervised target, alive until reaped
                // by its supervisor, which this handle still leases.
                unsafe { libc::kill(pid.cast_signed(), libc::SIGINT) };
                interrupted_at = Some(tokio::time::Instant::now());
            }
            () = grace => {
                tracing::warn!(thread = %thread_id, "Cancelled chat turn did not stop; stopping it");
                child.cancel();
                break;
            }
            _ = steer_tick.tick() => bridge.forward(),
        }
    }
    bridge.finish(&injected);
    // Closes the thread-control channel once calls already running answer.
    drop(reply_tx);
    drop(reply_task);

    if persisted {
        // The child keeps running while it drains its background commands;
        // it must not be stopped, so its handle lives on until it exits.
        tokio::spawn(async move {
            while let Ok(Some(_)) = lines.next_line().await {}
            let _ = child.wait().await;
            let _ = stderr_task.await;
            files.remove();
        });
        return Ok(());
    }
    child.cancel();
    let _ = child.wait().await;
    let stderr = stderr_task.await.unwrap_or_default();
    files.remove();
    if finished {
        // Its `TurnFinished` is the saved outcome; only the line after it
        // is missing.
        tracing::warn!(thread = %thread_id, "The chat turn process exited after its turn was saved");
        return Ok(());
    }
    let tail: String = stderr
        .lines()
        .rev()
        .take(5)
        .collect::<Vec<_>>()
        .into_iter()
        .rev()
        .collect::<Vec<_>>()
        .join("\n");
    let err = anyhow::anyhow!("the chat turn process exited before the turn was saved: {tail}");
    // The child is gone and the lease is still this turn's, so nothing else
    // wrote the thread since `saved_lines`.
    let written = events_after(&thread_file(&thread_id), saved_lines);
    let input_saved = written
        .iter()
        .any(|event| matches!(event, ThreadEvent::Message { role, .. } if role == "user"));
    let failure_saved = written.iter().any(|event| {
        matches!(event, ThreadEvent::Notice { kind, .. } if *kind == zdx_types::NoticeKind::TurnFailed)
    });
    if !failure_saved {
        let unsaved =
            (!input.rerun && !input_saved).then_some((input.text, input.images.as_slice()));
        super::runtime::save_unfinished_turn(
            &thread_id,
            &config_root,
            client,
            input.route,
            input.profile.as_deref(),
            unsaved,
            lease,
            &err,
        );
    }
    Err(err)
}

/// Writes the service's thread-control replies to the child's stdin, one
/// line each, until every sender is gone; then closes it.
#[cfg(unix)]
async fn write_replies(
    mut stream: tokio::net::UnixStream,
    mut replies: tokio::sync::mpsc::UnboundedReceiver<ToolReply>,
) {
    use tokio::io::AsyncWriteExt as _;
    while let Some(reply) = replies.recv().await {
        let Ok(mut line) = serde_json::to_vec(&reply) else {
            continue;
        };
        line.push(b'\n');
        if stream.write_all(&line).await.is_err() {
            break;
        }
    }
    let _ = stream.shutdown().await;
}

fn thread_file(thread_id: &str) -> PathBuf {
    crate::core::thread_persistence::Thread::with_id(thread_id.to_string())
        .map(|thread| thread.path().clone())
        .unwrap_or_default()
}

/// Lines in the thread file, counted as [`events_after`] skips them (a
/// missing file has none). A meta rewrite keeps the count.
fn line_count(path: &std::path::Path) -> usize {
    use std::io::BufRead as _;
    let Ok(file) = std::fs::File::open(path) else {
        return 0;
    };
    let mut reader = std::io::BufReader::new(file);
    let mut line = Vec::new();
    let mut count = 0;
    while reader
        .read_until(b'\n', &mut line)
        .is_ok_and(|read| read > 0)
    {
        count += 1;
        line.clear();
    }
    count
}

/// The events of the thread file after its first `skip` lines.
fn events_after(path: &std::path::Path, skip: usize) -> Vec<ThreadEvent> {
    use std::io::BufRead as _;
    let Ok(file) = std::fs::File::open(path) else {
        return Vec::new();
    };
    std::io::BufReader::new(file)
        .lines()
        .skip(skip)
        .map_while(Result::ok)
        .filter_map(|line| serde_json::from_str(&line).ok())
        .collect()
}

/// Writes `bytes` to a new file only this user can read: it holds the
/// user's message and images.
#[cfg(unix)]
fn write_private(path: &std::path::Path, bytes: &[u8]) -> std::io::Result<()> {
    use std::io::Write as _;
    use std::os::unix::fs::OpenOptionsExt as _;
    std::fs::OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o600)
        .open(path)?
        .write_all(bytes)
}

fn turn_files_dir() -> PathBuf {
    paths::zdx_home().join("run").join("chat-turns")
}

/// Removes child-turn files a previous service left: one that was killed
/// never removed them. Its children were stopped with it (their supervisors
/// saw its lease close), so none of these files is in use. Called once when
/// the service starts.
pub fn remove_stale_files() {
    let Ok(entries) = std::fs::read_dir(turn_files_dir()) else {
        return;
    };
    for entry in entries.flatten() {
        if let Err(err) = std::fs::remove_file(entry.path()) {
            tracing::warn!(path = %entry.path().display(), %err, "Failed to remove a stale chat turn file");
        }
    }
}

/// The turn's input and steer files, removed once the child is gone.
struct TurnFiles {
    input: PathBuf,
    steer: PathBuf,
}

impl TurnFiles {
    fn remove(&self) {
        let _ = std::fs::remove_file(&self.input);
        let _ = std::fs::remove_file(&self.steer);
    }
}

/// Moves steers from a turn's inbox to its child's steer file.
struct SteerBridge {
    inbox: SteerInbox,
    path: PathBuf,
    sent: std::sync::Mutex<BridgeState>,
}

#[derive(Default)]
struct BridgeState {
    seq: u64,
    sent: Vec<SteerItem>,
    /// A write failed; later steers stay in the inbox.
    broken: bool,
}

impl SteerBridge {
    fn new(inbox: SteerInbox, path: PathBuf) -> Self {
        Self {
            inbox,
            path,
            sent: std::sync::Mutex::new(BridgeState::default()),
        }
    }

    fn forward(&self) {
        let mut state = self
            .sent
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if state.broken {
            return;
        }
        for item in self.inbox.take() {
            if state.broken {
                self.inbox.requeue_front(vec![item]);
                continue;
            }
            state.seq += 1;
            if let Err(err) = crate::core::steer::append_steer_item(&self.path, state.seq, &item) {
                tracing::warn!(%err, "Failed to pass a steer to the chat turn");
                state.broken = true;
                self.inbox.requeue_front(vec![item]);
                continue;
            }
            state.sent.push(item);
        }
    }

    /// Ends the turn's steering: steers the child never added go back to
    /// the inbox, which then closes as an in-process turn closes it.
    fn finish(&self, injected: &HashSet<String>) {
        let state = self
            .sent
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let unread: Vec<SteerItem> = state
            .sent
            .iter()
            .filter(|item| !injected.contains(&item.id))
            .cloned()
            .collect();
        self.inbox.requeue_front(unread);
        self.inbox.close();
    }
}

/// The child side, `zdx engine chat-turn`: what it was handed.
pub struct ChildTurnArgs {
    pub thread_id: String,
    pub input: PathBuf,
    pub steer_file: PathBuf,
    pub run_lease_fd: i32,
}

/// The child side: runs the chat turn with the inherited lease and writes
/// its events as [`ChildLine`]s to stdout. `SIGINT` interrupts the turn.
/// Returns once the turn is saved and the lease is closed; the caller then
/// waits for background commands.
///
/// # Errors
/// When the lease, the input, or stdout cannot be used. A failed turn is a
/// `TurnFinished` event, not an error.
#[cfg(unix)]
pub async fn serve_child_turn(args: ChildTurnArgs) -> Result<()> {
    let lease = Arc::new(ThreadRunLease::adopt_inherited(
        &args.thread_id,
        args.run_lease_fd,
    )?);
    let input: ChildInput = serde_json::from_slice(
        &std::fs::read(&args.input).with_context(|| format!("read {}", args.input.display()))?,
    )
    .context("parse the chat turn input")?;

    let cancel = CancellationToken::new();
    let on_interrupt = cancel.clone();
    let interrupt = tokio::spawn(async move {
        crate::core::interrupt::wait_for_interrupt().await;
        on_interrupt.cancel();
    });
    let (events, mut rx) = create_event_channel();
    // `TurnFinished` is held back until the turn is on disk, so the service
    // can take a received one as the saved outcome.
    let printer = tokio::spawn(async move {
        let mut ok = true;
        let mut finished = None;
        while let Some(event) = rx.recv().await {
            let Some(line) = child_line(&event) else {
                continue;
            };
            if matches!(event.as_ref(), AgentEvent::TurnFinished { .. }) {
                finished = Some(line);
                continue;
            }
            ok &= write_line(&line).is_ok();
        }
        (ok, finished)
    });
    run_child(&args, input, events, cancel, Arc::clone(&lease)).await;
    let (events_written, finished) = printer.await.unwrap_or((false, None));
    interrupt.abort();
    drop(lease);
    anyhow::ensure!(events_written, "write the chat turn events");
    if let Some(finished) = finished {
        write_line(&finished)?;
    }
    write_line(&ChildLine::Persisted)?;
    Ok(())
}

fn write_line(line: &ChildLine) -> std::io::Result<()> {
    use std::io::Write as _;
    let mut out = std::io::stdout().lock();
    serde_json::to_writer(&mut out, line)?;
    out.write_all(b"\n")?;
    out.flush()
}

#[cfg(unix)]
async fn run_child(
    args: &ChildTurnArgs,
    input: ChildInput,
    events: AgentEventTx,
    cancel: CancellationToken,
    lease: Arc<ThreadRunLease>,
) {
    let steer = SteerSource::File(Arc::new(SteerFile::new(args.steer_file.clone())));
    if let Some(workers) = input.profile {
        let controls: Arc<dyn RemoteThreadControls> = ServiceControls::start();
        let mut registry = crate::tools::ToolRegistry::builtins();
        for tool in OrchestratorTool::remote(&controls) {
            registry.register_boxed(Arc::new(tool));
        }
        run_profile(ProfileTurn {
            thread_id: args.thread_id.clone(),
            config_root: input.config_root,
            route: input.route,
            text: input.text,
            images: input.images,
            events,
            cancel,
            registry,
            workers,
            steer,
            run_lease: Some(lease),
        })
        .await;
        return;
    }
    run_ordinary(OrdinaryTurn {
        thread_id: args.thread_id.clone(),
        client: input.client,
        rerun: input.rerun,
        config_root: input.config_root,
        route: input.route,
        text: input.text,
        images: input.images,
        events,
        cancel,
        steer,
        run_lease: Some(lease),
    })
    .await;
}

/// The child side of the thread-control channel: calls go out as
/// [`ChildLine::ToolCall`] on stdout, replies come back on stdin. Once stdin
/// ends (the service closed the channel), every call fails.
#[cfg(unix)]
struct ServiceControls {
    next_id: std::sync::atomic::AtomicU64,
    waiting: std::sync::Mutex<
        Option<std::collections::HashMap<u64, tokio::sync::oneshot::Sender<ToolOutput>>>,
    >,
}

#[cfg(unix)]
impl ServiceControls {
    fn start() -> Arc<Self> {
        let controls = Arc::new(Self {
            next_id: std::sync::atomic::AtomicU64::new(1),
            waiting: std::sync::Mutex::new(Some(std::collections::HashMap::new())),
        });
        let reader = Arc::clone(&controls);
        // A plain thread: the read blocks until the service closes the
        // channel, and must not hold up the runtime's shutdown.
        std::thread::spawn(move || {
            use std::io::BufRead as _;
            for line in std::io::stdin().lock().lines() {
                let Ok(line) = line else { break };
                let Ok(reply) = serde_json::from_str::<ToolReply>(&line) else {
                    continue;
                };
                let sender = reader
                    .lock()
                    .as_mut()
                    .and_then(|waiting| waiting.remove(&reply.id));
                if let Some(sender) = sender {
                    let _ = sender.send(reply.output);
                }
            }
            // Dropping the senders fails the calls still waiting.
            reader.lock().take();
        });
        controls
    }

    fn lock(
        &self,
    ) -> std::sync::MutexGuard<
        '_,
        Option<std::collections::HashMap<u64, tokio::sync::oneshot::Sender<ToolOutput>>>,
    > {
        self.waiting
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
    }
}

#[cfg(unix)]
impl RemoteThreadControls for ServiceControls {
    fn call(&self, tool: String, input: serde_json::Value) -> crate::tools::ToolFuture {
        let closed = || {
            ToolOutput::failure(
                "turn_ended",
                "The engine service closed this turn's thread controls",
                None,
            )
        };
        let id = self
            .next_id
            .fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        let (tx, rx) = tokio::sync::oneshot::channel();
        let registered = self
            .lock()
            .as_mut()
            .map(|waiting| waiting.insert(id, tx))
            .is_some();
        let written = registered && write_line(&ChildLine::ToolCall { id, tool, input }).is_ok();
        Box::pin(async move {
            if !written {
                return closed();
            }
            rx.await.unwrap_or_else(|_| closed())
        })
    }
}

/// The line the child writes for `event`. The service ignores checkpoints
/// and drops the history `TurnFinished` carries, so neither crosses.
fn child_line(event: &AgentEvent) -> Option<ChildLine> {
    match event {
        AgentEvent::TurnCheckpoint { .. } => None,
        AgentEvent::TurnFinished {
            status, final_text, ..
        } => Some(ChildLine::Event(Box::new(AgentEvent::TurnFinished {
            status: status.clone(),
            final_text: final_text.clone(),
            messages: Vec::new(),
            prior_message_count: 0,
        }))),
        other => Some(ChildLine::Event(Box::new(other.clone()))),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::core::events::TurnStatus;

    /// A line of an event this build does not know is not a [`ChildLine`]
    /// (the service skips it), and known lines round-trip.
    #[test]
    fn child_lines_round_trip_and_unknown_events_do_not_parse() {
        let line = ChildLine::Event(Box::new(AgentEvent::AssistantDelta {
            text: "hi".to_string(),
        }));
        let json = serde_json::to_string(&line).unwrap();
        assert!(matches!(
            serde_json::from_str::<ChildLine>(&json).unwrap(),
            ChildLine::Event(event) if matches!(*event, AgentEvent::AssistantDelta { .. })
        ));
        let persisted = serde_json::to_string(&ChildLine::Persisted).unwrap();
        assert!(matches!(
            serde_json::from_str::<ChildLine>(&persisted).unwrap(),
            ChildLine::Persisted
        ));
        assert!(
            serde_json::from_str::<ChildLine>(r#"{"event":{"type":"from_the_future"}}"#).is_err()
        );
    }

    #[test]
    fn checkpoints_stay_in_the_child_and_turn_finished_drops_its_history() {
        assert!(
            child_line(&AgentEvent::TurnCheckpoint {
                messages: Vec::new(),
                prior_message_count: 0,
            })
            .is_none()
        );
        let finished = child_line(&AgentEvent::TurnFinished {
            status: TurnStatus::Completed,
            final_text: "done".to_string(),
            messages: vec![crate::providers::ChatMessage::user("x")],
            prior_message_count: 3,
        });
        let Some(ChildLine::Event(event)) = finished else {
            panic!("turn finished");
        };
        let AgentEvent::TurnFinished {
            messages,
            prior_message_count,
            final_text,
            ..
        } = *event
        else {
            panic!("turn finished");
        };
        assert!(messages.is_empty());
        assert_eq!(prior_message_count, 0);
        assert_eq!(final_text, "done");
    }

    /// The input file holds the user's message and images: only this user
    /// can read it, and an existing file is never reused.
    #[test]
    fn the_input_file_is_private_and_new() {
        use std::os::unix::fs::PermissionsExt as _;
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("turn.input.json");
        write_private(&path, b"{}").unwrap();
        let mode = std::fs::metadata(&path).unwrap().permissions().mode();
        assert_eq!(mode & 0o777, 0o600);
        assert!(write_private(&path, b"{}").is_err());
    }

    #[test]
    fn the_bridge_gives_back_steers_the_child_never_added() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("steer.jsonl");
        let inbox = SteerInbox::new();
        let item = |id: &str| SteerItem {
            id: id.to_string(),
            source: crate::core::steer::SOURCE_USER.to_string(),
            text: format!("text {id}"),
        };
        inbox.try_push(item("1")).unwrap();
        inbox.try_push(item("2")).unwrap();
        let bridge = SteerBridge::new(inbox.clone(), path.clone());
        bridge.forward();
        assert_eq!(inbox.pending(), 0, "both went to the file");
        let read = SteerFile::new(path);
        let taken = SteerSource::File(Arc::new(read)).take();
        assert_eq!(taken, vec![item("1"), item("2")]);
        inbox.try_push(item("3")).unwrap();
        bridge.finish(&HashSet::from(["1".to_string()]));
        assert!(!inbox.is_open());
        assert_eq!(inbox.drain_unread(), vec![item("2"), item("3")]);
    }
}
