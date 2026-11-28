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
//! - **Compatibility.** The service passes `--protocol` [`CHILD_PROTOCOL`];
//!   the child's stdin is one channel for the whole turn. The child reads
//!   its input, then answers [`ChildLine::Hello`] with the same number, or
//!   [`ChildLine::Refused`], and runs nothing until the service writes
//!   [`GO_LINE`] on its stdin; thread-control replies follow on the same
//!   stdin. A child that refuses, exits, answers another number, or does not
//!   answer in time never got the go, so it ran nothing, and the turn is
//!   given back to the service ([`run_in_child`] returns it). A cancel before
//!   the go ends the turn interrupted without running it. A child that
//!   writes a turn line before its hello, or a go that may have been partly
//!   written, fails the turn once and never runs it again. Builds from
//!   before the check reject `--protocol` as an unknown argument, so they
//!   never start a turn.
//! - **Coordinator gone.** Before the turn is saved, the end of stdin means
//!   the service is gone, and the child stops without saving. A coordinator
//!   without a supervisor writes [`STDIN_HELD_LINE`] after the go and keeps
//!   stdin open until the child exits; then the end of stdin also stops a
//!   child that waits for background commands after the turn is saved.
//!
//! Every turn of the service runs here ([`eligible`]): ordinary turns of the
//! chat TUI, editors (ACP), the bot's Telegram topics, and `zdx engine send
//! --ordinary`, and persistent-profile turns.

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
/// How long the service waits for the child's answer to the check.
const HELLO_TIMEOUT: Duration = Duration::from_secs(30);

/// The service/child protocol this build speaks. Bump it with any change to
/// the input file, to the meaning or order of the lines, or to what the
/// service writes on the child's stdin: a service and a child with
/// different numbers never run a turn together. 1: the check (text, chat,
/// editor, Telegram, image, and rerun turns). 2: persistent-profile turns
/// with thread controls over stdin. [`STDIN_HELD_LINE`] needs no bump: a
/// child that does not know it skips it and behaves as without it.
pub const CHILD_PROTOCOL: u32 = 2;

/// The line the service writes on the child's stdin to start the turn.
pub const GO_LINE: &[u8] = b"\"go\"\n";

/// A line a coordinator without a supervisor (the Go coordinator) may
/// write after [`GO_LINE`]: it keeps the child's stdin open until the child
/// exits, so the end of stdin, even after the turn is saved, means the
/// coordinator is gone. The child then stops, as a service's children stop
/// with it: moved commands stop with it, `background: true` ones keep
/// running. The engine service never writes it: it closes the channel when
/// the turn ends, and its supervisor stops the child when it dies.
pub const STDIN_HELD_LINE: &str = "\"stdin_held\"";

/// One line of a child turn's stdout.
#[derive(Debug, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ChildLine {
    /// The child read its input and can run it with this protocol; it
    /// waits for [`GO_LINE`].
    Hello { protocol: u32 },
    /// The child will not run the turn, and ran nothing.
    Refused { reason: String },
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
/// or images (the service refuses them). `profile` marks a
/// persistent-profile turn, with the thread's workers as the service held
/// them when the turn started. A field this build does not know refuses the
/// turn: it could change what the turn means.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct ChildInput {
    text: String,
    route: Option<Route>,
    images: Vec<InputImage>,
    rerun: bool,
    config_root: PathBuf,
    client: OrdinaryClient,
    profile: Option<Vec<WorkerSnapshot>>,
    /// The thread controls a profile turn may offer its model (a Go
    /// coordinator serves only some); absent: every one of the profile's.
    #[serde(default)]
    thread_controls: Option<Vec<String>>,
    /// A Go coordinator's profile turn: the worker exec contract it runs
    /// its workers with (`coordinator_ops::WORKER_EXEC`). Another number
    /// refuses the turn before anything runs, as a build from before the
    /// field does (an unknown field); absent for the engine service.
    #[serde(default)]
    worker_exec: Option<u32>,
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
    profile: Option<&'a [WorkerSnapshot]>,
}

/// The input a pilot service from before the check writes (no
/// `--protocol`): the first pilot had no `client` (chat TUI turns only),
/// later ones added route, images, and rerun, then `profile`.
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
    #[serde(default)]
    profile: Option<Vec<WorkerSnapshot>>,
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
            profile: input.profile,
            thread_controls: None,
            worker_exec: None,
        }
    }
}

/// Whether `request` runs in a child: every turn does on Unix (ordinary
/// turns of every client, routed or not, and persistent-profile turns). The
/// service keeps a routed turn's delivery hold and the workers; only the
/// turn moves.
#[must_use]
pub fn eligible(_request: &TurnRequest) -> bool {
    cfg!(unix)
}

/// The service side: runs `request` as a child turn and resolves once the
/// turn is saved (or the child is gone). The child keeps running afterwards
/// while it waits for its background commands. `workers` runs the
/// thread-control calls of a persistent-profile turn. Returns the request
/// when the child refused it before it ran anything; the caller then runs
/// it in the service.
pub async fn run_in_child(
    request: TurnRequest,
    workers: Arc<WorkerManager>,
) -> Option<TurnRequest> {
    #[cfg(unix)]
    {
        let events = request.events.clone();
        match run_in_child_unix(request, workers).await {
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
        let _ = workers;
        Some(request)
    }
}

/// How the compatibility check of a child ended.
#[derive(Debug, PartialEq, Eq)]
enum Gate {
    /// The child got the go and runs the turn.
    Accepted,
    /// The child never got the go, so it ran nothing.
    Refused(String),
    /// The turn was cancelled before the go; the child ran nothing.
    Cancelled,
    /// The child may have started without a full go (a turn line before its
    /// hello, or a go that may have been partly written): the turn must not
    /// run again.
    Unchecked(String),
}

/// What a write of the go tells about the child.
fn go_written(result: &std::io::Result<usize>) -> Gate {
    match result {
        Ok(written) if *written == GO_LINE.len() => Gate::Accepted,
        Ok(written) => Gate::Unchecked(format!(
            "only {written} of {} bytes of the go were written",
            GO_LINE.len()
        )),
        // Nothing was written: the child closed its stdin or is gone.
        Err(err)
            if matches!(
                err.kind(),
                std::io::ErrorKind::BrokenPipe
                    | std::io::ErrorKind::ConnectionReset
                    | std::io::ErrorKind::NotConnected
            ) =>
        {
            Gate::Refused(format!("it went away before the go: {err}"))
        }
        Err(err) => Gate::Unchecked(format!("the go may not have been written: {err}")),
    }
}

/// Waits for the child's answer, then writes the go when it speaks this
/// protocol. Lines it does not know are skipped.
#[cfg(unix)]
async fn open_gate(
    lines: &mut tokio::io::Lines<tokio::io::BufReader<tokio::process::ChildStdout>>,
    stdin: &tokio::net::UnixStream,
    cancel: &CancellationToken,
    thread_id: &str,
) -> Gate {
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
                Ok(ChildLine::Event(_) | ChildLine::Persisted | ChildLine::ToolCall { .. }) => {
                    return Gate::Unchecked("it wrote a turn line before its hello".to_string());
                }
                Err(err) => {
                    tracing::warn!(thread = %thread_id, %err, "Skipped an unknown chat turn line");
                }
            }
        }
    };
    let gate = tokio::select! {
        biased;
        () = cancel.cancelled() => Gate::Cancelled,
        gate = answer => gate,
        () = tokio::time::sleep(HELLO_TIMEOUT) => Gate::Refused("it did not answer the check in time".to_string()),
    };
    if gate != Gate::Accepted {
        return gate;
    }
    if cancel.is_cancelled() {
        return Gate::Cancelled;
    }
    // One write, so a partial one is seen as such (the child needs the
    // whole line to start).
    loop {
        if let Err(err) = stdin.writable().await {
            return go_written(&Err(err));
        }
        match stdin.try_write(GO_LINE) {
            Err(err) if err.kind() == std::io::ErrorKind::WouldBlock => {}
            result => return go_written(&result),
        }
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
async fn run_in_child_unix(
    mut request: TurnRequest,
    workers: Arc<WorkerManager>,
) -> Result<Option<TurnRequest>> {
    use std::os::unix::net::UnixStream;

    use tokio::io::{AsyncBufReadExt, AsyncReadExt, BufReader};
    use zdx_tools::process_supervisor::SupervisedCommand;

    let lease = super::runtime::lease_for_turn(&request.thread_id, request.run_lease.take())?;
    let thread_id = request.thread_id.clone();
    let config_root = request.config_root.clone();
    let ordinary = request.ordinary;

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
        config_root: &config_root,
        client: request.client,
        profile: (!ordinary).then_some(request.workers.as_slice()),
    };
    write_private(&files.input, &serde_json::to_vec(&input)?)
        .with_context(|| format!("write {}", files.input.display()))?;
    // A profile turn's thread controls: the scope is the service's own view
    // of the thread. When it cannot be loaded, every call is refused; the
    // child's own preparation then fails the turn as the service would.
    let controls = if ordinary {
        None
    } else {
        match super::runtime::ThreadControlScope::load(&thread_id, &config_root) {
            Ok(scope) => Some(Arc::new(scope)),
            Err(err) => {
                tracing::warn!(thread = %thread_id, err = %format!("{err:#}"), "Thread controls of the child turn are unavailable");
                None
            }
        }
    };
    // The child's stdin, for the whole turn: the go, then thread-control
    // replies.
    let (ours, theirs) = UnixStream::pair()?;
    ours.set_nonblocking(true)?;
    let ours = tokio::net::UnixStream::from_std(ours)?;

    let saved_lines = line_count(&thread_file(&thread_id));
    let protocol = CHILD_PROTOCOL.to_string();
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
        .pass_fd3(lease.as_raw_fd());
    {
        use std::os::fd::AsRawFd as _;
        command.stdin_from(theirs.as_raw_fd());
    }
    let mut child = command
        .spawn(SHUTDOWN_GRACE)
        .await
        .context("start the chat turn process")?;
    // Only the child keeps its end of its stdin.
    drop(theirs);
    let pid = child.identity.pid;
    let stdout = child.stdout.take().context("chat turn stdout")?;
    let mut stderr = child.stderr.take().context("chat turn stderr")?;
    let stderr_task = tokio::spawn(async move {
        let mut text = String::new();
        let _ = stderr.read_to_string(&mut text).await;
        text
    });
    let mut lines = BufReader::new(stdout).lines();

    let gate = open_gate(&mut lines, &ours, &request.cancel, &thread_id).await;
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
        workers: worker_snapshots,
        events,
        cancel,
        steer,
        ..
    } = request;
    let bridge = SteerBridge::new(steer.clone(), files.steer.clone());
    let stopped = match gate {
        Gate::Cancelled => Some(Stopped::Cancelled),
        Gate::Unchecked(reason) => Some(Stopped::Unchecked(reason)),
        Gate::Accepted | Gate::Refused(_) => None,
    };
    if let Some(stopped) = stopped {
        // The child never ran the turn (cancelled) or must not be trusted
        // with it (unchecked): stop it, then save what the turn leaves.
        child.cancel();
        let _ = child.wait().await;
        let stderr = stderr_task.await.unwrap_or_default();
        files.remove();
        bridge.finish(&HashSet::new());
        let unsaved = (!rerun).then_some((text, images.as_slice()));
        let profile = (!ordinary).then_some(worker_snapshots.as_slice());
        return match stopped {
            Stopped::Cancelled => {
                tracing::info!(thread = %thread_id, pid, "The turn was cancelled before its chat turn process started it");
                super::runtime::save_unfinished_turn(
                    &thread_id,
                    &config_root,
                    client,
                    route,
                    profile,
                    unsaved,
                    lease,
                    super::runtime::Unfinished::Interrupted,
                );
                let _ = events.send(Arc::new(AgentEvent::TurnFinished {
                    status: crate::core::events::TurnStatus::Interrupted,
                    final_text: String::new(),
                    messages: Vec::new(),
                    prior_message_count: 0,
                }));
                Ok(None)
            }
            Stopped::Unchecked(reason) => {
                tracing::error!(thread = %thread_id, pid, reason = %reason, stderr = %stderr_tail(&stderr), "The chat turn process may have started without the check; the turn fails and is not run again");
                let err = anyhow::anyhow!(
                    "the chat turn process may have started without the compatibility check: {reason}"
                );
                super::runtime::save_unfinished_turn(
                    &thread_id,
                    &config_root,
                    client,
                    route,
                    profile,
                    unsaved,
                    lease,
                    super::runtime::Unfinished::Failed(&err),
                );
                Err(err)
            }
        };
    }
    tracing::info!(thread = %thread_id, pid, "Chat turn runs in a child process");
    let (reply_tx, reply_rx) = tokio::sync::mpsc::unbounded_channel::<ToolReply>();
    let reply_task = tokio::spawn(write_replies(ours, reply_rx));
    let input = ChildInput {
        text,
        route,
        images,
        rerun,
        config_root: config_root.clone(),
        client,
        profile: (!ordinary).then_some(worker_snapshots),
        thread_controls: None,
        worker_exec: None,
    };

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
                    Ok(ChildLine::Hello { .. } | ChildLine::Refused { .. }) => {
                        tracing::warn!(thread = %thread_id, "Skipped a check line after the go");
                    }
                    Ok(ChildLine::ToolCall { id, tool, input }) => {
                        let tx = reply_tx.clone();
                        let scope = controls.clone();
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
    let err = anyhow::anyhow!(
        "the chat turn process exited before the turn was saved: {}",
        stderr_tail(&stderr)
    );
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
            super::runtime::Unfinished::Failed(&err),
        );
    }
    Err(err)
}

/// Why a turn whose child never got a full go stops.
enum Stopped {
    Cancelled,
    Unchecked(String),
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
            let input = match bytes.and_then(|bytes| check_input(protocol, &bytes)) {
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
            // A profile turn's thread-control reader watches stdin itself.
            if input.profile.is_none() {
                std::thread::spawn(|| {
                    use std::io::BufRead as _;
                    for line in std::io::stdin().lock().lines() {
                        let Ok(line) = line else { break };
                        note_stdin_line(&line);
                    }
                    service_gone();
                });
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
    TURN_SAVED.store(true, std::sync::atomic::Ordering::SeqCst);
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

/// Set once the child's turn is on disk: stdin closing after that is the
/// service's normal end of the channel, unless the service holds it
/// ([`STDIN_HELD`]).
static TURN_SAVED: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(false);

/// Set once the service wrote [`STDIN_HELD_LINE`].
static STDIN_HELD: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(false);

/// Notes [`STDIN_HELD_LINE`] among the lines read from stdin after the go.
fn note_stdin_line(line: &str) -> bool {
    let held = line.trim() == STDIN_HELD_LINE;
    if held {
        STDIN_HELD.store(true, std::sync::atomic::Ordering::SeqCst);
    }
    held
}

/// A checked child's stdin closed (protocol 2: the service holds its end
/// for the whole turn). Before the turn is saved, that means the service
/// is gone: stop now, without saving, as a service's supervisor stops its
/// children when it dies, so the thread's run lease is free again. After
/// it, only a service that holds stdin until the child exits
/// ([`STDIN_HELD_LINE`]) is gone: stop waiting for background commands.
/// Exiting closes the supervision leases of the moved commands, so they
/// stop; `background: true` commands are not this process's and keep
/// running.
fn service_gone() {
    use std::io::Write as _;
    use std::sync::atomic::Ordering;
    // Never `eprintln!`: with the service gone, stderr is a broken pipe, and
    // a failed print would panic this thread instead of stopping.
    if !TURN_SAVED.load(Ordering::SeqCst) {
        let _ = writeln!(
            std::io::stderr(),
            "zdx engine chat-turn: the service closed the turn's channel before the turn was saved; stopping"
        );
        std::process::exit(3);
    }
    if STDIN_HELD.load(Ordering::SeqCst) {
        let _ = writeln!(
            std::io::stderr(),
            "zdx engine chat-turn: the coordinator is gone; stopping the wait for background commands"
        );
        std::process::exit(3);
    }
}

/// The input of a service that speaks `protocol`, when this build can run
/// it exactly.
fn check_input(protocol: u32, bytes: &[u8]) -> Result<ChildInput> {
    anyhow::ensure!(
        protocol == CHILD_PROTOCOL,
        "this build speaks child protocol {CHILD_PROTOCOL}, the service {protocol}"
    );
    let input: ChildInput = serde_json::from_slice(bytes).context("parse the chat turn input")?;
    // Only a Go coordinator names thread controls; one that does not name
    // its worker exec contract cannot run this build's workers.
    if input.worker_exec.is_some() || input.thread_controls.is_some() {
        super::coordinator_ops::check_worker_exec(input.worker_exec)?;
    }
    Ok(input)
}

/// Whether the service wrote the go as the first line of stdin; `false`
/// when stdin ends or starts with anything else. Reads through the
/// process's one stdin buffer, which the thread-control replies use next.
#[cfg(unix)]
async fn wait_for_go() -> bool {
    tokio::task::spawn_blocking(|| {
        use std::io::BufRead as _;
        let mut line = Vec::new();
        std::io::stdin().lock().read_until(b'\n', &mut line).is_ok() && line == GO_LINE
    })
    .await
    .unwrap_or(false)
}

/// What `zdx engine reconcile-turn` was handed: a runner's turn that
/// ended without a saved outcome, found after the thread file's first
/// `since_lines` lines (counted as [`line_count`] counts them).
pub struct ReconcileArgs {
    pub thread_id: String,
    pub input: PathBuf,
    pub since_lines: usize,
    pub run_lease_fd: i32,
    pub protocol: u32,
}

/// How a turn looks in its thread after its runner stopped. `last_user`:
/// no user message follows the turn's own, so a rerun answers it.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct Reconciled {
    pub protocol: u32,
    pub state: ReconciledState,
    /// This call saved the turn's failure.
    pub wrote_failure: bool,
    pub last_user: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum ReconciledState {
    /// The turn's message is not in the thread, and nothing of a turn is:
    /// the runner stopped before it recorded the message, so no model
    /// request or tool ran.
    NotRecorded,
    /// The message is saved and the turn ended failed (its `turn_failed`
    /// notice), or this call saved that failure.
    Failed,
    /// The message is saved and the turn ended interrupted.
    Interrupted,
    /// The message is saved, its turn has no outcome, and a later user
    /// message follows it: nothing is written.
    Superseded,
    /// The thread does not say (a cut last line, an unreadable line, turn
    /// events without the message, another message where it should be, or
    /// an assistant message as the turn's last line: a completed turn has
    /// no end line, and a tool round cut while it was written looks the
    /// same, so it is no evidence the turn finished).
    Unknown,
}

/// The failure a reconciled turn without an outcome gets.
const RECONCILED_FAILURE: &str =
    "The turn's runner stopped before it saved the turn; part of it may have run";

/// The service-free side of a turn whose runner stopped (a coordinator's
/// recovery): under the inherited run lease, reads the thread after
/// `since_lines` and finds the turn's message (the input's `text`; with
/// `rerun`, the message the rerun answered). A saved message whose turn has
/// no outcome gets a `turn_failed` notice, so a rerun answers it; calling
/// it again writes nothing more. It never runs a turn.
///
/// # Errors
/// When the lease or the input cannot be used, or the failure cannot be
/// saved.
#[cfg(unix)]
pub fn reconcile_turn(args: &ReconcileArgs) -> Result<Reconciled> {
    let lease = ThreadRunLease::adopt_inherited(&args.thread_id, args.run_lease_fd)?;
    let input = check_input(
        args.protocol,
        &std::fs::read(&args.input).with_context(|| format!("read {}", args.input.display()))?,
    )?;
    // A message of images alone is saved with empty text: it is found by
    // that text, as the first user message after `since_lines`.
    anyhow::ensure!(
        !input.text.is_empty() || !input.images.is_empty(),
        "the turn's message is empty"
    );
    let path = thread_file(&args.thread_id);
    let bytes = match std::fs::read(&path) {
        Ok(bytes) => bytes,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => Vec::new(),
        Err(err) => return Err(err).with_context(|| format!("read {}", path.display())),
    };
    let mut found = classify(&bytes, args.since_lines, &input.text);
    if found.state == ReconciledState::Failed && found.reason.as_deref() == Some(NO_OUTCOME) {
        let mut thread = crate::core::thread_persistence::Thread::with_id(args.thread_id.clone())?;
        thread
            .append(&ThreadEvent::turn_failed(RECONCILED_FAILURE))
            .context("save the turn's failure")?;
        found.wrote_failure = true;
        found.reason = None;
    }
    drop(lease);
    Ok(found)
}

/// The thread's last user message and the number of lines before it: the
/// `text` and `since_lines` of a rerun input for a thread a coordinator
/// kept no input for (a failure saved by another run). The rerun then
/// checks it with [`reconcile_turn`] under the lease, as any rerun.
///
/// # Errors
/// `not_found` when the thread does not exist; `invalid` when it has no
/// user message with text, or a line cannot be read.
pub fn last_user_message(thread_id: &str) -> Result<(usize, String)> {
    use super::protocol::ErrorCode;
    use super::thread_ops::coded;
    super::thread_ops::validate_thread_id(thread_id)?;
    let path = thread_file(thread_id);
    let bytes = match std::fs::read(&path) {
        Ok(bytes) => bytes,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
            return Err(coded(
                ErrorCode::NotFound,
                "`rerun` needs an existing thread",
            ));
        }
        Err(err) => return Err(err).with_context(|| format!("read {}", path.display())),
    };
    let mut found = None;
    for (index, line) in bytes.split_inclusive(|byte| *byte == b'\n').enumerate() {
        if line.iter().all(u8::is_ascii_whitespace) {
            continue;
        }
        match serde_json::from_slice::<ThreadEvent>(line) {
            Ok(ThreadEvent::Message { role, text, .. }) if role == "user" => {
                found = Some((index, text));
            }
            Ok(_) => {}
            Err(_) => {
                return Err(coded(
                    ErrorCode::Invalid,
                    format!("line {} of thread '{thread_id}' cannot be read", index + 1),
                ));
            }
        }
    }
    match found {
        Some((since, text)) if !text.is_empty() => Ok((since, text)),
        _ => Err(coded(
            ErrorCode::Invalid,
            format!("thread '{thread_id}' has no user message with text to answer again"),
        )),
    }
}

/// Marks a turn [`classify`] found without an outcome, for
/// [`reconcile_turn`] to save its failure.
const NO_OUTCOME: &str = "no outcome";

/// Reads a thread file's bytes after `since` lines for the turn whose
/// message is `text`. Pure: [`reconcile_turn`] writes.
fn classify(bytes: &[u8], since: usize, text: &str) -> Reconciled {
    let result = |state, last_user, reason: Option<&str>| Reconciled {
        protocol: CHILD_PROTOCOL,
        state,
        wrote_failure: false,
        last_user,
        reason: reason.map(str::to_string),
    };
    let unknown = |reason: &str| result(ReconciledState::Unknown, false, Some(reason));
    if bytes.last().is_some_and(|last| *last != b'\n') {
        return unknown("the thread file ends in a cut line");
    }
    let lines: Vec<&[u8]> = bytes.split_inclusive(|byte| *byte == b'\n').collect();
    if lines.len() < since {
        return unknown("the thread file is shorter than when the turn started");
    }
    let mut events = Vec::new();
    for line in &lines[since..] {
        if line.iter().all(u8::is_ascii_whitespace) {
            continue;
        }
        match serde_json::from_slice::<ThreadEvent>(line) {
            Ok(event) => events.push(event),
            Err(_) => return unknown("a line of the turn cannot be read"),
        }
    }
    // Lines other runs may append while a turn holds the lease, and the
    // thread's meta line: not part of a turn.
    let turn: Vec<&ThreadEvent> = events
        .iter()
        .filter(|event| {
            !matches!(
                event,
                ThreadEvent::Meta { .. }
                    | ThreadEvent::Delivery { .. }
                    | ThreadEvent::Posted { .. }
            )
        })
        .collect();
    let is_user =
        |event: &ThreadEvent| matches!(event, ThreadEvent::Message { role, .. } if role == "user");
    let Some(start) = turn.iter().position(|event| is_user(event)) else {
        return if turn.is_empty() {
            result(ReconciledState::NotRecorded, true, None)
        } else {
            unknown("turn events without the turn's message")
        };
    };
    if start > 0 {
        return unknown("turn events before the turn's message");
    }
    if !matches!(turn[0], ThreadEvent::Message { text: saved, .. } if saved == text) {
        return unknown("another message is where the turn's message should be");
    }
    let end = turn[1..]
        .iter()
        .position(|event| is_user(event))
        .map_or(turn.len(), |at| at + 1);
    let last_user = end == turn.len();
    let outcome = turn[1..end].last().copied();
    match outcome {
        // Not evidence the turn finished: a completed turn writes no end
        // line, and a runner killed between the text and the tool calls of
        // one round leaves the same last line.
        Some(ThreadEvent::Message { role, .. }) if role == "assistant" => result(
            ReconciledState::Unknown,
            last_user,
            Some(
                "the turn's last line is an assistant message, which does not show the turn finished (a tool round cut while it was written looks the same)",
            ),
        ),
        Some(ThreadEvent::Notice { kind, .. }) if *kind == zdx_types::NoticeKind::TurnFailed => {
            result(ReconciledState::Failed, last_user, None)
        }
        Some(ThreadEvent::Interrupted { .. }) => {
            result(ReconciledState::Interrupted, last_user, None)
        }
        _ if last_user => result(ReconciledState::Failed, true, Some(NO_OUTCOME)),
        _ => result(ReconciledState::Superseded, false, None),
    }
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
        let controls: Arc<dyn RemoteThreadControls> =
            ServiceControls::start(args.protocol.is_some());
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
            thread_controls: input.thread_controls,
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
    /// `checked`: a protocol 2 child, whose stdin closing before the turn
    /// is saved means the service is gone ([`service_gone`]).
    fn start(checked: bool) -> Arc<Self> {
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
                if note_stdin_line(&line) {
                    continue;
                }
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
            if checked {
                service_gone();
            }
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

    /// Protocol 2 on the wire, byte for byte: the input the service writes,
    /// the check lines, and the go. A coordinator in another language
    /// relies on them; a change here needs a new [`CHILD_PROTOCOL`].
    #[test]
    fn protocol_wire_shape() {
        assert_eq!(CHILD_PROTOCOL, 2);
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
            profile: Some(&[]),
        };
        let json = serde_json::to_string(&input).unwrap();
        assert_eq!(
            json,
            r#"{"text":"hi","route":{"chat":-100,"topic":5},"images":[{"mime_type":"image/png","data":"AAAA"}],"rerun":false,"config_root":"/r","client":"service","profile":[]}"#
        );
        let read = check_input(2, json.as_bytes()).unwrap();
        assert_eq!(read.text, "hi");
        assert_eq!(read.route, Some(route));
        assert_eq!(read.images.len(), 1);
        assert_eq!(read.client, OrdinaryClient::Service);
        assert!(read.profile.is_some_and(|workers| workers.is_empty()));
        assert_eq!(
            serde_json::to_string(&ChildLine::Hello { protocol: 2 }).unwrap(),
            r#"{"hello":{"protocol":2}}"#
        );
        assert_eq!(
            serde_json::to_string(&ChildLine::Refused {
                reason: "x".to_string()
            })
            .unwrap(),
            r#"{"refused":{"reason":"x"}}"#
        );
        assert_eq!(
            serde_json::to_string(&ChildLine::ToolCall {
                id: 1,
                tool: "Get_Thread_Status".to_string(),
                input: serde_json::json!({}),
            })
            .unwrap(),
            r#"{"tool_call":{"id":1,"tool":"Get_Thread_Status","input":{}}}"#
        );
        assert_eq!(GO_LINE, b"\"go\"\n");
        assert_eq!(STDIN_HELD_LINE, r#""stdin_held""#);
    }

    /// A child refuses what it cannot run exactly: another protocol, a field
    /// it does not know, or a missing one.
    #[test]
    fn a_child_refuses_an_input_it_cannot_run_exactly() {
        let good = r#"{"text":"hi","route":null,"images":[],"rerun":false,"config_root":"/r","client":"chat","profile":null}"#;
        assert!(check_input(2, good.as_bytes()).is_ok());
        let other = check_input(1, good.as_bytes()).unwrap_err().to_string();
        assert!(other.contains("protocol 2, the service 1"), "{other}");
        let unknown = good.replace(r#""profile":null"#, r#""profile":null,"selections":[]"#);
        assert!(check_input(2, unknown.as_bytes()).is_err());
        let missing = good.replace(r#""images":[],"#, "");
        assert!(check_input(2, missing.as_bytes()).is_err());
        // A Go coordinator's profile turn names the worker exec contract
        // it runs its workers with: only this build's runs.
        let with = |n: u32| {
            good.replace(
                r#""profile":null"#,
                &format!(r#""profile":[],"worker_exec":{n}"#),
            )
        };
        let ours = super::super::coordinator_ops::WORKER_EXEC;
        assert!(check_input(2, with(ours).as_bytes()).is_ok());
        let other = check_input(2, with(ours + 1).as_bytes())
            .unwrap_err()
            .to_string();
        assert!(other.contains("worker exec"), "{other}");
        // A coordinator from before the contract (thread controls, no
        // number) is refused; the engine service's profile turn (neither)
        // runs.
        let unpaired = good.replace(r#""profile":null"#, r#""profile":[],"thread_controls":[]"#);
        assert!(check_input(2, unpaired.as_bytes()).is_err());
        let service = good.replace(r#""profile":null"#, r#""profile":[]"#);
        assert!(check_input(2, service.as_bytes()).is_ok());
    }

    /// The inputs of pilot services from before the check: the first one had
    /// no `client` (chat TUI turns only), later ones no route, images, rerun,
    /// or `profile`, and the last one sent profile turns.
    #[test]
    fn legacy_inputs_read_as_their_service_meant_them() {
        let first: ChildInput =
            serde_json::from_str::<LegacyChildInput>(r#"{"text":"hi","config_root":"/r"}"#)
                .unwrap()
                .into();
        assert_eq!(first.client, OrdinaryClient::Chat);
        assert!(first.route.is_none() && first.images.is_empty() && !first.rerun);
        assert!(first.profile.is_none());
        let profile: ChildInput = serde_json::from_str::<LegacyChildInput>(
            r#"{"text":"hi","config_root":"/r","client":"service","profile":[]}"#,
        )
        .unwrap()
        .into();
        assert!(profile.profile.is_some(), "a profile turn stays one");
    }

    /// Only a go written whole starts a turn; a write that wrote nothing
    /// because the child went away is a refusal (it ran nothing), and any
    /// other result may have started it.
    #[test]
    fn only_a_whole_go_starts_a_turn() {
        assert_eq!(go_written(&Ok(GO_LINE.len())), Gate::Accepted);
        assert!(matches!(go_written(&Ok(2)), Gate::Unchecked(_)));
        for kind in [
            std::io::ErrorKind::BrokenPipe,
            std::io::ErrorKind::ConnectionReset,
            std::io::ErrorKind::NotConnected,
        ] {
            assert!(matches!(
                go_written(&Err(std::io::Error::from(kind))),
                Gate::Refused(_)
            ));
        }
        assert!(matches!(
            go_written(&Err(std::io::Error::other("x"))),
            Gate::Unchecked(_)
        ));
    }

    fn lines(events: &[serde_json::Value]) -> Vec<u8> {
        let mut out = Vec::new();
        for event in events {
            out.extend(serde_json::to_vec(event).unwrap());
            out.push(b'\n');
        }
        out
    }

    fn message(role: &str, text: &str) -> serde_json::Value {
        serde_json::json!({"type": "message", "role": role, "text": text, "ts": "t"})
    }

    /// How a stopped runner's turn reads, for each place the runner can
    /// stop: before the message, after it, after its answer, after a
    /// failure or interruption it saved, and around later lines.
    #[test]
    #[allow(clippy::too_many_lines)] // one table of stop points
    fn classify_finds_the_turns_outcome() {
        use ReconciledState::{Failed, Interrupted, NotRecorded, Superseded, Unknown};
        let meta = serde_json::json!({"type": "meta", "schema_version": 1, "ts": "t"});
        let usage = serde_json::json!({"type": "usage", "input_tokens": 1, "output_tokens": 0, "cache_read_tokens": 0, "cache_write_tokens": 0, "ts": "t"});
        let tool_use = serde_json::json!({"type": "tool_use", "id": "a", "name": "Bash", "input": {}, "ts": "t"});
        let failed =
            serde_json::json!({"type": "notice", "kind": "turn_failed", "message": "x", "ts": "t"});
        let interrupted = serde_json::json!({"type": "interrupted", "ts": "t"});
        let before = lines(&[
            meta.clone(),
            message("user", "OLD"),
            message("assistant", "OLD-ANSWER"),
        ]);
        let state = |after: &[serde_json::Value], text: &str| {
            let mut bytes = before.clone();
            bytes.extend(lines(after));
            classify(&bytes, 3, text)
        };
        assert_eq!(state(&[], "NEW").state, NotRecorded);
        assert_eq!(classify(&[], 0, "NEW").state, NotRecorded);
        assert_eq!(
            classify(&lines(std::slice::from_ref(&meta)), 0, "NEW").state,
            NotRecorded
        );
        let saved = state(&[message("user", "NEW")], "NEW");
        assert_eq!(
            (saved.state, saved.reason.as_deref(), saved.last_user),
            (Failed, Some(NO_OUTCOME), true)
        );
        for partial in [usage.clone(), tool_use.clone()] {
            assert_eq!(
                state(&[message("user", "NEW"), partial], "NEW")
                    .reason
                    .as_deref(),
                Some(NO_OUTCOME)
            );
        }
        // An assistant message last is no evidence of a final answer: the
        // same lines are left by a round cut between its text and its tool
        // calls. A round whose tool calls were written has no outcome.
        for last in [
            vec![
                message("user", "NEW"),
                usage.clone(),
                message("assistant", "NEW-ANSWER"),
            ],
            vec![
                message("user", "NEW"),
                message("assistant", "NEW-ANSWER"),
                message("user", "LATER"),
            ],
        ] {
            let found = state(&last, "NEW");
            assert_eq!(found.state, Unknown, "{last:?}");
            assert!(found.reason.unwrap().contains("assistant message"));
        }
        let with_call = state(
            &[
                message("user", "NEW"),
                message("assistant", "LOOKING"),
                tool_use.clone(),
            ],
            "NEW",
        );
        assert_eq!(with_call.reason.as_deref(), Some(NO_OUTCOME));
        let done = state(&[message("user", "NEW"), failed.clone()], "NEW");
        assert_eq!((done.state, done.reason), (Failed, None));
        assert_eq!(
            state(&[message("user", "NEW"), interrupted], "NEW").state,
            Interrupted
        );
        // A rerun after a saved failure that wrote nothing yet: the failure
        // is still the last outcome; one that wrote a partial round has none.
        assert_eq!(
            state(&[message("user", "NEW"), failed.clone()], "NEW").reason,
            None
        );
        assert_eq!(
            state(
                &[message("user", "NEW"), failed.clone(), usage.clone()],
                "NEW"
            )
            .reason
            .as_deref(),
            Some(NO_OUTCOME)
        );
        let later = state(
            &[
                message("user", "NEW"),
                failed.clone(),
                message("user", "LATER"),
            ],
            "NEW",
        );
        assert_eq!((later.state, later.last_user), (Failed, false));
        let superseded = state(&[message("user", "NEW"), message("user", "LATER")], "NEW");
        assert_eq!(
            (superseded.state, superseded.last_user),
            (Superseded, false)
        );
        // Lines of other runs and meta lines are not part of a turn.
        let delivery = serde_json::json!({"type": "delivery", "id": "d", "surface": "telegram", "items": [], "ts": "t"});
        assert_eq!(
            state(&[delivery, message("user", "NEW"), failed], "NEW").state,
            Failed
        );
        for (after, why) in [
            (vec![usage.clone()], "without"),
            (vec![message("user", "OTHER")], "another message"),
            (vec![usage, message("user", "NEW")], "before"),
        ] {
            let found = state(&after, "NEW");
            assert_eq!(found.state, Unknown, "{after:?}");
            assert!(found.reason.unwrap().contains(why));
        }
        let mut cut = before.clone();
        cut.extend(b"{\"type\":\"message\",\"role\":\"user\"");
        assert_eq!(classify(&cut, 3, "NEW").state, Unknown);
        let mut garbage = before.clone();
        garbage.extend(b"not json\n");
        assert_eq!(classify(&garbage, 3, "NEW").state, Unknown);
        assert_eq!(classify(&before, 9, "NEW").state, Unknown);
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
