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
//! - **Compatibility.** The service passes `--protocol` [`CHILD_PROTOCOL`]
//!   and a pipe as stdin. The child reads its input, then answers
//!   [`ChildLine::Hello`] with the same number, or [`ChildLine::Refused`],
//!   and runs nothing until the service writes [`GO_LINE`]. A child that
//!   refuses, exits, or answers another number never got the go, so it ran
//!   nothing and the service runs the turn itself. Builds from before the
//!   check reject `--protocol` as an unknown argument, so they never start.
//!
//! Only ordinary-thread turns of the chat TUI, editors (ACP), and the bot's
//! Telegram topics run here ([`eligible`]); persistent-profile turns stay in
//! the service.

use std::collections::HashSet;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use anyhow::{Context, Result};
use serde::{Deserialize, Serialize};
use tokio_util::sync::CancellationToken;

use super::protocol::Route;
use super::runtime::{OrdinaryClient, OrdinaryTurn, TurnRequest, failed, run_ordinary};
use super::updates::InputImage;
use crate::config::paths;
use crate::core::agent::{AgentEventTx, create_event_channel};
use crate::core::events::AgentEvent;
use crate::core::steer::{SteerFile, SteerInbox, SteerItem, SteerSource};
use crate::core::thread_lease::ThreadRunLease;
use crate::core::thread_persistence::ThreadEvent;

/// How long a cancelled child gets to save its interrupted turn.
const CANCEL_GRACE: Duration = Duration::from_secs(15);
/// How often the service moves new steers to the child's steer file.
const STEER_POLL: Duration = Duration::from_millis(50);
/// After a stop request, how long the supervisor waits before it kills.
const SHUTDOWN_GRACE: Duration = Duration::from_secs(5);
/// How long the service waits for the child's answer to the check.
const HELLO_TIMEOUT: Duration = Duration::from_secs(30);

/// The service/child protocol this build speaks. Bump it with any change to
/// the input file, to the meaning or order of the lines, or to the go: a
/// service and a child with different numbers never run a turn together.
pub const CHILD_PROTOCOL: u32 = 1;

/// The line the service writes on the child's stdin to start the turn.
pub const GO_LINE: &[u8] = b"\"go\"\n";

/// One line of a child turn's stdout.
#[derive(Debug, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ChildLine {
    /// The child reads its input and can run it with this protocol; it
    /// waits for [`GO_LINE`].
    Hello { protocol: u32 },
    /// The child will not run the turn, and ran nothing.
    Refused { reason: String },
    /// An agent event of the turn, in order. `TurnFinished` comes last, and
    /// only once the turn is on disk.
    Event(Box<AgentEvent>),
    /// The turn is on disk and every event and steer report was written.
    Persisted,
}

/// What a child turn reads from its input file. `config_root` is the
/// service's value as is, so config layers resolve the same; `client` picks
/// the instruction layer and the surface, as in the service; so does
/// `route`, which only a Telegram turn of the bot has. A rerun has no text
/// or images (the service refuses them). A field this build does not know
/// refuses the turn: it could change what the turn means.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct ChildInput {
    text: String,
    route: Option<Route>,
    images: Vec<InputImage>,
    rerun: bool,
    config_root: PathBuf,
    client: OrdinaryClient,
}

/// [`ChildInput`] as the service writes it.
#[derive(Serialize)]
struct ChildInputRef<'a> {
    text: &'a str,
    route: Option<&'a Route>,
    images: &'a [InputImage],
    rerun: bool,
    config_root: &'a std::path::Path,
    client: OrdinaryClient,
}

/// The input a pilot service from before the check writes (no
/// `--protocol`). The first pilot sent chat TUI turns only, with no
/// `client`; later ones added the client, then route, images, and rerun.
#[derive(Deserialize)]
struct LegacyChildInput {
    text: String,
    #[serde(default)]
    route: Option<Route>,
    #[serde(default)]
    images: Vec<InputImage>,
    #[serde(default)]
    rerun: bool,
    config_root: PathBuf,
    #[serde(default = "legacy_client")]
    client: OrdinaryClient,
}

fn legacy_client() -> OrdinaryClient {
    OrdinaryClient::Chat
}

impl From<LegacyChildInput> for ChildInput {
    fn from(input: LegacyChildInput) -> Self {
        Self {
            text: input.text,
            route: input.route,
            images: input.images,
            rerun: input.rerun,
            config_root: input.config_root,
            client: input.client,
        }
    }
}

/// Whether `request` runs in a child: a turn on an ordinary thread of the
/// chat TUI or an editor (ACP), or a Telegram-routed one of the bot. The
/// service keeps a routed turn's delivery hold; only the turn moves.
#[must_use]
pub fn eligible(request: &TurnRequest) -> bool {
    cfg!(unix)
        && request.ordinary
        && match request.route {
            Some(_) => request.client == OrdinaryClient::Service,
            None => matches!(request.client, OrdinaryClient::Chat | OrdinaryClient::Acp),
        }
}

/// The service side: runs `request` as a child turn and resolves once the
/// turn is saved (or the child is gone). The child keeps running afterwards
/// while it waits for its background commands. Returns the request when the
/// child refused it before it ran anything: the caller runs it in process.
pub async fn run_in_child(request: TurnRequest) -> Option<TurnRequest> {
    #[cfg(unix)]
    {
        let events = request.events.clone();
        match run_in_child_unix(request).await {
            Ok(back) => back,
            Err(err) => {
                tracing::error!(err = %format!("{err:#}"), "Chat turn in a child process failed");
                let _ = events.send(Arc::new(failed(format!("{err:#}"))));
                None
            }
        }
    }
    #[cfg(not(unix))]
    {
        Some(request)
    }
}

/// How the compatibility check of a child ended.
#[derive(Debug, PartialEq, Eq)]
enum Gate {
    /// It got the go and runs the turn.
    Accepted,
    /// It never got the go, so it ran nothing.
    Refused(String),
    /// It sent turn lines without the check: it may have run part of the
    /// turn, so the turn must not run again.
    Ungated,
}

/// Waits for the child's answer, then writes the go when it speaks this
/// protocol. Lines it does not know are skipped.
#[cfg(unix)]
async fn open_gate(
    lines: &mut tokio::io::Lines<tokio::io::BufReader<tokio::process::ChildStdout>>,
    stdin: Option<std::io::PipeWriter>,
    cancel: &CancellationToken,
    thread_id: &str,
) -> Gate {
    use std::io::Write as _;
    let answer = async {
        loop {
            let Ok(Some(line)) = lines.next_line().await else {
                return Gate::Refused("it exited before it answered the check".to_string());
            };
            match serde_json::from_str::<ChildLine>(&line) {
                Ok(ChildLine::Hello { protocol }) if protocol == CHILD_PROTOCOL => {
                    return Gate::Accepted;
                }
                Ok(ChildLine::Hello { protocol }) => {
                    return Gate::Refused(format!(
                        "it speaks child protocol {protocol}, this service {CHILD_PROTOCOL}"
                    ));
                }
                Ok(ChildLine::Refused { reason }) => return Gate::Refused(reason),
                Ok(ChildLine::Event(_) | ChildLine::Persisted) => return Gate::Ungated,
                Err(err) => {
                    tracing::warn!(thread = %thread_id, %err, "Skipped an unknown chat turn line");
                }
            }
        }
    };
    let gate = tokio::select! {
        gate = answer => gate,
        () = cancel.cancelled() => Gate::Refused("the turn was cancelled before it started".to_string()),
        () = tokio::time::sleep(HELLO_TIMEOUT) => Gate::Refused("it did not answer the check in time".to_string()),
    };
    if gate != Gate::Accepted {
        return gate;
    }
    // A write to a pipe whose reader is gone fails, so a child that did not
    // get the go cannot be taken for one that did.
    match stdin.map(|mut stdin| stdin.write_all(GO_LINE)) {
        Some(Ok(())) => Gate::Accepted,
        Some(Err(err)) => Gate::Refused(format!("it went away before the go: {err}")),
        None => Gate::Refused("no stdin to start it".to_string()),
    }
}

/// The last lines of a child's stderr, for an error message.
fn stderr_tail(stderr: &str) -> String {
    stderr
        .lines()
        .rev()
        .take(5)
        .collect::<Vec<_>>()
        .into_iter()
        .rev()
        .collect::<Vec<_>>()
        .join("\n")
}

#[cfg(unix)]
#[allow(clippy::too_many_lines)] // one turn's spawn, check, relay, cancel, and cleanup
async fn run_in_child_unix(mut request: TurnRequest) -> Result<Option<TurnRequest>> {
    use tokio::io::{AsyncBufReadExt, AsyncReadExt, BufReader};
    use zdx_tools::process_supervisor::SupervisedCommand;

    let lease = super::runtime::lease_for_turn(&request.thread_id, request.run_lease.take())?;

    let dir = turn_files_dir();
    std::fs::create_dir_all(&dir).with_context(|| format!("create {}", dir.display()))?;
    let name = uuid::Uuid::new_v4();
    let files = TurnFiles {
        input: dir.join(format!("{name}.input.json")),
        steer: dir.join(format!("{name}.steer.jsonl")),
    };
    let input = ChildInputRef {
        text: &request.text,
        route: request.route.as_ref(),
        images: &request.images,
        rerun: request.rerun,
        config_root: &request.config_root,
        client: request.client,
    };
    write_private(&files.input, &serde_json::to_vec(&input)?)
        .with_context(|| format!("write {}", files.input.display()))?;

    let thread_id = request.thread_id.clone();
    let config_root = request.config_root.clone();
    let protocol = CHILD_PROTOCOL.to_string();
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
            "--protocol".as_ref(),
            protocol.as_ref(),
        ])
        .current_dir(&config_root)
        .stdin_pipe()
        .pass_fd3(lease.as_raw_fd());
    let mut child = command
        .spawn(SHUTDOWN_GRACE)
        .await
        .context("start the chat turn process")?;
    let pid = child.identity.pid;
    let stdout = child.stdout.take().context("chat turn stdout")?;
    let mut stderr = child.stderr.take().context("chat turn stderr")?;
    let stderr_task = tokio::spawn(async move {
        let mut text = String::new();
        let _ = stderr.read_to_string(&mut text).await;
        text
    });
    let mut lines = BufReader::new(stdout).lines();

    let gate = open_gate(&mut lines, child.stdin.take(), &request.cancel, &thread_id).await;
    if let Gate::Refused(reason) = &gate {
        child.cancel();
        let _ = child.wait().await;
        let stderr = stderr_task.await.unwrap_or_default();
        files.remove();
        tracing::warn!(
            thread = %thread_id,
            pid,
            reason = %reason,
            stderr = %stderr_tail(&stderr),
            "The chat turn process refused the turn before it ran anything; the turn runs in the service"
        );
        request.run_lease = Some(lease);
        return Ok(Some(request));
    }
    let TurnRequest {
        client,
        rerun,
        route,
        text,
        images,
        events,
        cancel,
        steer,
        ..
    } = request;
    let ungated = gate == Gate::Ungated;
    if ungated {
        tracing::error!(thread = %thread_id, pid, "The chat turn process ran without the compatibility check; stopping it");
    } else {
        tracing::info!(thread = %thread_id, pid, "Chat turn runs in a child process");
    }

    let bridge = SteerBridge::new(steer.clone(), files.steer.clone());
    let mut injected: HashSet<String> = HashSet::new();
    let mut persisted = false;
    let mut finished = false;
    let mut interrupted_at: Option<tokio::time::Instant> = None;
    let mut steer_tick = tokio::time::interval(STEER_POLL);
    loop {
        if ungated {
            break;
        }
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
                    Ok(ChildLine::Hello { .. } | ChildLine::Refused { .. }) => {
                        tracing::warn!(thread = %thread_id, "Skipped a check line after the go");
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

    if persisted {
        // The child keeps running while it drains its background commands;
        // it must not be stopped, so its handle lives on until it exits.
        tokio::spawn(async move {
            while let Ok(Some(_)) = lines.next_line().await {}
            let _ = child.wait().await;
            let _ = stderr_task.await;
            files.remove();
        });
        return Ok(None);
    }
    child.cancel();
    let _ = child.wait().await;
    let stderr = stderr_task.await.unwrap_or_default();
    files.remove();
    if finished {
        // Its `TurnFinished` is the saved outcome; only the line after it
        // is missing.
        tracing::warn!(thread = %thread_id, "The chat turn process exited after its turn was saved");
        return Ok(None);
    }
    let err = if ungated {
        anyhow::anyhow!("the chat turn process ran without the compatibility check")
    } else {
        anyhow::anyhow!(
            "the chat turn process exited before the turn was saved: {}",
            stderr_tail(&stderr)
        )
    };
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
        let unsaved = (!rerun && !input_saved).then_some((text, images.as_slice()));
        super::runtime::save_unfinished_turn(
            &thread_id,
            &config_root,
            client,
            route.is_some(),
            unsaved,
            lease,
            &err,
        );
    }
    Err(err)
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
    /// The protocol the service speaks; `None` from a pilot service from
    /// before the compatibility check.
    pub protocol: Option<u32>,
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
    let bytes =
        std::fs::read(&args.input).with_context(|| format!("read {}", args.input.display()));
    let input = match args.protocol {
        None => ChildInput::from(
            serde_json::from_slice::<LegacyChildInput>(&bytes?)
                .context("parse the chat turn input")?,
        ),
        Some(protocol) => {
            let checked = bytes.and_then(|bytes| check_input(protocol, &bytes));
            let input = match checked {
                Ok(input) => input,
                Err(err) => {
                    write_line(&ChildLine::Refused {
                        reason: format!("{err:#}"),
                    })?;
                    return Ok(());
                }
            };
            write_line(&ChildLine::Hello {
                protocol: CHILD_PROTOCOL,
            })?;
            if !wait_for_go().await {
                return Ok(());
            }
            input
        }
    };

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

/// The input of a service that speaks `protocol`, when this build can run
/// it exactly.
fn check_input(protocol: u32, bytes: &[u8]) -> Result<ChildInput> {
    anyhow::ensure!(
        protocol == CHILD_PROTOCOL,
        "this build speaks child protocol {CHILD_PROTOCOL}, the service {protocol}"
    );
    serde_json::from_slice(bytes).context("parse the chat turn input")
}

/// Whether the service wrote the go on stdin; `false` once stdin ends
/// without it.
#[cfg(unix)]
async fn wait_for_go() -> bool {
    tokio::task::spawn_blocking(|| {
        use std::io::BufRead as _;
        let mut line = String::new();
        std::io::stdin().lock().read_line(&mut line).is_ok() && line.as_bytes() == GO_LINE
    })
    .await
    .unwrap_or(false)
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
        steer: SteerSource::File(Arc::new(SteerFile::new(args.steer_file.clone()))),
        run_lease: Some(lease),
    })
    .await;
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

    /// Protocol 1 on the wire, byte for byte: the input the service writes,
    /// the check lines, and the go. Another client (a coordinator in another
    /// language) relies on them; a change here needs a new
    /// [`CHILD_PROTOCOL`].
    #[test]
    fn protocol_one_wire_shape() {
        assert_eq!(CHILD_PROTOCOL, 1);
        let route = Route {
            chat: -100,
            topic: Some(5),
        };
        let image = InputImage {
            mime_type: "image/png".to_string(),
            data: "AAAA".to_string(),
        };
        let input = ChildInputRef {
            text: "hi",
            route: Some(&route),
            images: std::slice::from_ref(&image),
            rerun: false,
            config_root: std::path::Path::new("/r"),
            client: OrdinaryClient::Service,
        };
        let json = serde_json::to_string(&input).unwrap();
        assert_eq!(
            json,
            r#"{"text":"hi","route":{"chat":-100,"topic":5},"images":[{"mime_type":"image/png","data":"AAAA"}],"rerun":false,"config_root":"/r","client":"service"}"#
        );
        let read = check_input(1, json.as_bytes()).unwrap();
        assert_eq!(read.text, "hi");
        assert_eq!(read.route, Some(route));
        assert_eq!(read.images.len(), 1);
        assert_eq!(read.client, OrdinaryClient::Service);
        assert_eq!(
            serde_json::to_string(&ChildLine::Hello { protocol: 1 }).unwrap(),
            r#"{"hello":{"protocol":1}}"#
        );
        assert_eq!(
            serde_json::to_string(&ChildLine::Refused {
                reason: "x".to_string()
            })
            .unwrap(),
            r#"{"refused":{"reason":"x"}}"#
        );
        assert_eq!(GO_LINE, b"\"go\"\n");
    }

    /// A child refuses what it cannot run exactly: another protocol, a field
    /// it does not know, or a missing one.
    #[test]
    fn a_child_refuses_an_input_it_cannot_run_exactly() {
        let good = r#"{"text":"hi","route":null,"images":[],"rerun":false,"config_root":"/r","client":"chat"}"#;
        assert!(check_input(1, good.as_bytes()).is_ok());
        let other = check_input(2, good.as_bytes()).unwrap_err().to_string();
        assert!(other.contains("protocol 1, the service 2"), "{other}");
        let unknown = good.replace(r#""client":"chat""#, r#""client":"chat","selections":[]"#);
        assert!(check_input(1, unknown.as_bytes()).is_err());
        let missing = good.replace(r#""images":[],"#, "");
        assert!(check_input(1, missing.as_bytes()).is_err());
    }

    /// The inputs of pilot services from before the check: the first one had
    /// no `client` (it sent chat TUI turns only), the next no route, images,
    /// or rerun.
    #[test]
    fn legacy_inputs_read_as_their_service_meant_them() {
        let first: ChildInput =
            serde_json::from_str::<LegacyChildInput>(r#"{"text":"hi","config_root":"/r"}"#)
                .unwrap()
                .into();
        assert_eq!(first.client, OrdinaryClient::Chat);
        assert!(first.route.is_none() && first.images.is_empty() && !first.rerun);
        let editor: ChildInput = serde_json::from_str::<LegacyChildInput>(
            r#"{"text":"hi","config_root":"/r","client":"acp"}"#,
        )
        .unwrap()
        .into();
        assert_eq!(editor.client, OrdinaryClient::Acp);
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
