//! `[engine] chat_turns = "child"`: text-only chat TUI turns run in a child
//! `zdx engine chat-turn` process behind the engine service, and behave as
//! the same turn run in the service.

use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::os::unix::net::UnixStream as StdUnixStream;
use std::process::Stdio;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use serde_json::{Value, json};
use tempfile::TempDir;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, Request, ResponseTemplate};

use crate::fixtures::{MOCK_MODEL, sse_response, text_sse, tool_use_sse};

const CHILD_LOG: &str = "Chat turn runs in a child process";

fn can_bind_localhost() -> bool {
    std::net::TcpListener::bind("127.0.0.1:0").is_ok()
}

/// One engine service on a temp home with `chat_turns` set.
struct Service {
    home: TempDir,
    root: TempDir,
    mock_uri: String,
    program: std::path::PathBuf,
    process: tokio::process::Child,
}

impl Service {
    async fn start(chat_turns: &str, mock: &MockServer) -> Self {
        Self::start_with(chat_turns, "", mock).await
    }

    /// Like [`Self::start`], with `extra` top-level config lines.
    async fn start_with(chat_turns: &str, extra: &str, mock: &MockServer) -> Self {
        Self::start_program(chat_turns, extra, mock, env!("CARGO_BIN_EXE_zdx").into()).await
    }

    /// Like [`Self::start_with`], running `program` as the service.
    async fn start_program(
        chat_turns: &str,
        extra: &str,
        mock: &MockServer,
        program: std::path::PathBuf,
    ) -> Self {
        let home = TempDir::new().unwrap();
        fs::write(home.path().join("extra.toml"), extra).unwrap();
        Self::spawn_on(
            home,
            TempDir::new().unwrap(),
            chat_turns,
            mock.uri(),
            program,
        )
        .await
    }

    /// Stops this service and starts one with `chat_turns` on the same home
    /// and root.
    async fn restart(self, chat_turns: &str) -> Self {
        let Self {
            home,
            root,
            mock_uri,
            program,
            mut process,
        } = self;
        process.kill().await.ok();
        let _ = process.wait().await;
        Self::spawn_on(home, root, chat_turns, mock_uri, program).await
    }

    async fn spawn_on(
        home: TempDir,
        root: TempDir,
        chat_turns: &str,
        mock_uri: String,
        program: std::path::PathBuf,
    ) -> Self {
        let extra = fs::read_to_string(home.path().join("extra.toml")).unwrap_or_default();
        fs::write(
            home.path().join("config.toml"),
            format!("{extra}\n[engine]\nchat_turns = \"{chat_turns}\"\n"),
        )
        .unwrap();
        let socket = home.path().join("run").join("engine.sock");
        let _ = fs::remove_file(&socket);
        let process = tokio::process::Command::new(&program)
            .env("ZDX_HOME", home.path())
            .env("HOME", home.path())
            .env("ANTHROPIC_API_KEY", "test-api-key")
            .env("ANTHROPIC_BASE_URL", &mock_uri)
            .current_dir(root.path())
            .args(["--root", root.path().to_str().unwrap()])
            .args(["engine", "serve"])
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(fs::File::create(home.path().join("service.log")).unwrap())
            .kill_on_drop(true)
            .spawn()
            .expect("spawn zdx engine serve");
        let service = Self {
            home,
            root,
            mock_uri,
            program,
            process,
        };
        // The socket file appears at bind, before the service listens.
        let mut waited = Duration::ZERO;
        while StdUnixStream::connect(&socket).is_err() {
            assert!(
                waited < Duration::from_secs(30),
                "service never listened: {}",
                service.log()
            );
            tokio::time::sleep(Duration::from_millis(100)).await;
            waited += Duration::from_millis(100);
        }
        service
    }

    fn socket(&self) -> std::path::PathBuf {
        self.home.path().join("run").join("engine.sock")
    }

    /// The service's stderr and every ZDX log file of this home.
    fn log(&self) -> String {
        let mut log = fs::read_to_string(self.home.path().join("service.log")).unwrap_or_default();
        for entry in fs::read_dir(self.home.path().join("logs"))
            .into_iter()
            .flatten()
            .flatten()
        {
            log.push_str(&fs::read_to_string(entry.path()).unwrap_or_default());
        }
        log
    }

    fn thread_events(&self, thread: &str) -> Vec<Value> {
        let path = self
            .home
            .path()
            .join("threads")
            .join(format!("{thread}.jsonl"));
        fs::read_to_string(&path)
            .unwrap_or_else(|err| panic!("{}: {err}", path.display()))
            .lines()
            .map(|line| serde_json::from_str(line).unwrap())
            .collect()
    }

    /// Sends one request line; the connection stays open while `Conn` lives.
    async fn open(&self, request: &Value) -> Conn {
        let stream = tokio::net::UnixStream::connect(self.socket())
            .await
            .unwrap();
        let (read, mut write) = stream.into_split();
        write
            .write_all(format!("{request}\n").as_bytes())
            .await
            .unwrap();
        Conn {
            lines: BufReader::new(read).lines(),
            _write: write,
        }
    }

    /// Sends `request` and returns its one reply line.
    async fn call(&self, request: Value) -> Value {
        let mut conn = self.open(&request).await;
        conn.next().await
    }

    /// A chat TUI submit; a new thread gets the mock model.
    fn submit(&self, thread: Option<&str>, text: &str, follow: &str) -> Value {
        let mut submit = json!({
            "op": "submit",
            "root": self.root.path(),
            "ordinary": true,
            "chat": true,
            "text": text,
            "follow": follow,
        });
        match thread {
            Some(thread) => submit["thread_id"] = json!(thread),
            None => submit["model"] = json!(MOCK_MODEL),
        }
        submit
    }

    /// Submits a chat turn and follows it to its end: the submit reply and
    /// every agent event of the turn.
    async fn chat_turn(&self, thread: Option<&str>, text: &str) -> (Value, Vec<Value>) {
        let mut conn = self.open(&self.submit(thread, text, "turn")).await;
        let reply = conn.submitted().await;
        (reply, conn.agent_events().await)
    }
}

struct Conn {
    lines: tokio::io::Lines<BufReader<tokio::net::unix::OwnedReadHalf>>,
    _write: tokio::net::unix::OwnedWriteHalf,
}

impl Conn {
    async fn next(&mut self) -> Value {
        let line = tokio::time::timeout(Duration::from_secs(30), self.lines.next_line())
            .await
            .expect("a line")
            .unwrap()
            .expect("a line before the connection closed");
        serde_json::from_str(&line).unwrap()
    }

    async fn submitted(&mut self) -> Value {
        let reply = self.next().await;
        assert_eq!(reply["reply"], "submitted", "{reply}");
        reply
    }

    /// The turn's agent events, through `turn_finished`.
    async fn agent_events(&mut self) -> Vec<Value> {
        tokio::time::timeout(Duration::from_mins(1), async {
            let mut agent = Vec::new();
            while let Some(line) = self.lines.next_line().await.unwrap() {
                let value: Value = serde_json::from_str(&line).unwrap();
                if value["event"]["type"] == "agent" {
                    let event = value["event"]["event"].clone();
                    let done = event["type"] == "turn_finished";
                    agent.push(event);
                    if done {
                        return agent;
                    }
                }
            }
            panic!("stream ended without turn_finished: {agent:?}");
        })
        .await
        .expect("the turn finished")
    }
}

fn types(events: &[Value]) -> Vec<String> {
    events
        .iter()
        .map(|event| event["type"].as_str().unwrap_or_default().to_string())
        .collect()
}

/// The thread file without what differs between two runs of one turn.
fn normalized(events: &[Value]) -> Vec<Value> {
    events
        .iter()
        .map(|event| {
            let mut event = event.clone();
            if let Some(object) = event.as_object_mut() {
                for key in ["ts", "ttft_ms", "duration_ms", "started_at", "completed_at"] {
                    object.remove(key);
                }
            }
            event
        })
        .collect()
}

/// Answers every request with `answer`; the first one after `delay_first`.
fn answer_with(
    delay_first: Option<Duration>,
    answer: &'static str,
) -> impl Fn(&Request) -> ResponseTemplate {
    let calls = Arc::new(AtomicUsize::new(0));
    move |_req: &Request| {
        let call = calls.fetch_add(1, Ordering::SeqCst);
        let response = sse_response(&text_sse(answer));
        match delay_first {
            Some(delay) if call == 0 => response.set_delay(delay),
            _ => response,
        }
    }
}

/// Whether a `zdx engine chat-turn` process runs `thread`'s turn.
fn child_turn_running(thread: &str) -> bool {
    child_turns(thread) > 0
}

/// How many `zdx engine chat-turn` processes `thread` has.
fn child_turns(thread: &str) -> usize {
    std::process::Command::new("pgrep")
        .args(["-f", &format!("engine chat-turn --thread {thread}")])
        .output()
        .map_or(0, |out| {
            String::from_utf8_lossy(&out.stdout).lines().count()
        })
}

async fn wait_until(mut done: impl FnMut() -> bool) {
    for _ in 0..150 {
        if done() {
            return;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    panic!("condition never held");
}

/// The same chat turn, on one home and root, run first in the service and
/// then in a child: the subscriber gets the same agent events, and the saved
/// thread is the same, down to the prompt's `prefix_key`. A second turn
/// continues the child's thread, and the child's files are removed.
#[tokio::test]
async fn test_child_chat_turn_matches_the_in_process_turn() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(answer_with(None, "SAME-ANSWER"))
        .mount(&mock)
        .await;

    let in_process = Service::start("in_process", &mock).await;
    let (reply_a, events_a) = in_process.chat_turn(None, "hello there").await;
    let thread_a = reply_a["thread_id"].as_str().unwrap().to_string();
    assert!(
        !in_process.log().contains(CHILD_LOG),
        "{}",
        in_process.log()
    );
    let mut child = in_process.restart("child").await;

    let (reply_b, events_b) = child.chat_turn(None, "hello there").await;
    let thread_b = reply_b["thread_id"].as_str().unwrap().to_string();
    assert_ne!(thread_a, thread_b);
    assert!(child.log().contains(CHILD_LOG), "{}", child.log());
    assert_eq!(
        types(&events_a),
        types(&events_b),
        "{events_a:?}\n{events_b:?}"
    );
    let last = events_b.last().unwrap();
    assert_eq!(last["status"]["status"], "completed", "{events_b:?}");
    assert_eq!(last["final_text"], "SAME-ANSWER");
    assert_eq!(
        normalized(&child.thread_events(&thread_a)),
        normalized(&child.thread_events(&thread_b)),
    );

    let (_, again) = child.chat_turn(Some(&thread_b), "and again").await;
    assert_eq!(
        again.last().unwrap()["status"]["status"],
        "completed",
        "{again:?}"
    );
    let saved = child.thread_events(&thread_b);
    let user_texts: Vec<&str> = saved
        .iter()
        .filter(|event| event["type"] == "message" && event["role"] == "user")
        .filter_map(|event| event["text"].as_str())
        .collect();
    assert_eq!(user_texts, ["hello there", "and again"], "{saved:?}");
    assert_eq!(child.log().matches(CHILD_LOG).count(), 2, "{}", child.log());
    // The input and steer files go once each child has exited.
    let turns = child.home.path().join("run").join("chat-turns");
    wait_until(|| fs::read_dir(&turns).is_ok_and(|mut dir| dir.next().is_none())).await;
    child.process.kill().await.ok();
}

/// While a child turn runs, the thread's run lease is the service's:
/// `zdx exec` on the thread is refused. A cancel interrupts the child, which
/// saves the interrupted turn, and the next turn runs.
#[tokio::test]
async fn test_child_chat_turn_holds_the_lease_and_cancels_cleanly() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(answer_with(Some(Duration::from_secs(30)), "AFTER-CANCEL"))
        .mount(&mock)
        .await;
    let mut service = Service::start("child", &mock).await;

    let mut conn = service
        .open(&service.submit(None, "slow one", "turn"))
        .await;
    let reply = conn.submitted().await;
    let thread = reply["thread_id"].as_str().unwrap().to_string();
    wait_until(|| child_turn_running(&thread)).await;
    tokio::time::sleep(Duration::from_millis(500)).await;

    let refused = crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", service.home.path())
        .env("ANTHROPIC_API_KEY", "test-api-key")
        .env("ANTHROPIC_BASE_URL", &service.mock_uri)
        .args(["--root", service.root.path().to_str().unwrap()])
        .args([
            "--thread", &thread, "exec", "-m", MOCK_MODEL, "-p", "intruder",
        ])
        .timeout(Duration::from_mins(1))
        .output()
        .unwrap();
    assert!(!refused.status.success());
    assert!(
        String::from_utf8_lossy(&refused.stderr).contains("turn running elsewhere"),
        "{}",
        String::from_utf8_lossy(&refused.stderr)
    );

    let started = std::time::Instant::now();
    let cancel = service
        .call(json!({"op": "cancel", "thread_id": thread}))
        .await;
    assert_ne!(cancel["reply"], "error", "{cancel}");
    let finished = conn.agent_events().await.pop().unwrap();
    assert_eq!(finished["status"]["status"], "interrupted", "{finished}");
    assert!(
        started.elapsed() < Duration::from_secs(10),
        "cancel took {:?}",
        started.elapsed()
    );
    let saved = service.thread_events(&thread);
    assert!(
        saved
            .iter()
            .any(|event| event["type"] == "message" && event["text"] == "slow one"),
        "{saved:?}"
    );
    assert!(
        saved
            .iter()
            .any(|event| event.to_string().contains("interrupt")),
        "the interrupted turn is saved: {saved:?}"
    );

    let (_, next) = service.chat_turn(Some(&thread), "next one").await;
    let last = next.last().unwrap();
    assert_eq!(last["status"]["status"], "completed", "{next:?}");
    assert_eq!(last["final_text"], "AFTER-CANCEL");
    service.process.kill().await.ok();
}

/// A steer sent while the child runs a tool joins the same turn at its next
/// safe point: the subscriber sees `user_message_injected` with the input id
/// the service accepted it under, the next model request carries it, and
/// the thread saves it once.
#[tokio::test]
async fn test_child_chat_turn_takes_a_steer() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&bodies);
    let calls = Arc::new(AtomicUsize::new(0));
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            let call = calls.fetch_add(1, Ordering::SeqCst);
            seen.lock()
                .unwrap()
                .push(String::from_utf8_lossy(&req.body).to_string());
            if call == 0 {
                sse_response(&tool_use_sse(
                    "toolu_wait_1",
                    "bash",
                    r#"{"command": "sleep 3", "description": "wait a moment"}"#,
                ))
            } else {
                sse_response(&text_sse("STEERED"))
            }
        })
        .mount(&mock)
        .await;
    let mut service = Service::start("child", &mock).await;

    let mut conn = service
        .open(&service.submit(None, "run the tool", "turn"))
        .await;
    let reply = conn.submitted().await;
    let thread = reply["thread_id"].as_str().unwrap().to_string();
    wait_until(|| bodies.lock().unwrap().len() == 1).await;
    tokio::time::sleep(Duration::from_millis(500)).await;

    let mut steer = service.submit(Some(&thread), "also mention ZEBRA", "none");
    steer["delivery"] = json!("steer");
    let steered = service.call(steer).await;
    assert_eq!(steered["reply"], "submitted", "{steered}");
    assert_eq!(steered["in_turn"], true, "{steered}");
    let steer_id = steered["input_id"].as_u64().unwrap();

    let events = conn.agent_events().await;
    let injected = events
        .iter()
        .find(|event| event["type"] == "user_message_injected")
        .unwrap_or_else(|| panic!("no steer event: {events:?}"));
    assert_eq!(injected["id"], steer_id.to_string(), "{injected}");
    assert_eq!(injected["source"], "user", "{injected}");
    assert_eq!(events.last().unwrap()["final_text"], "STEERED");
    let second = bodies.lock().unwrap()[1].clone();
    assert!(second.contains("also mention ZEBRA"), "{second}");
    let saved = service.thread_events(&thread);
    assert_eq!(
        saved
            .iter()
            .filter(|event| event.to_string().contains("also mention ZEBRA"))
            .count(),
        1,
        "the steer is saved once: {saved:?}"
    );
    service.process.kill().await.ok();
}

/// A command the turn moved to the background keeps the child alive after
/// the turn is saved, and nothing else: the next turn runs, and with the
/// thread idle a direct `zdx exec` on it is not refused while that child
/// still runs (it closed its copy of the lease). The child exits when the
/// command ends, and its files go.
#[tokio::test]
async fn test_child_chat_turn_background_command_outlives_only_the_child() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let calls = Arc::new(AtomicUsize::new(0));
    let counter = Arc::clone(&calls);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(
            move |_req: &Request| match counter.fetch_add(1, Ordering::SeqCst) {
                0 => sse_response(&tool_use_sse(
                    "toolu_long_1",
                    "bash",
                    r#"{"command": "sleep 25; echo JOB-DONE", "description": "long job"}"#,
                )),
                1 => sse_response(&text_sse("T1")),
                _ => sse_response(&text_sse("T2")),
            },
        )
        .mount(&mock)
        .await;
    let mut service = Service::start_with("child", "bash_foreground_bound_secs = 1", &mock).await;

    let (reply, first) = service.chat_turn(None, "start the job").await;
    let thread = reply["thread_id"].as_str().unwrap().to_string();
    assert_eq!(first.last().unwrap()["final_text"], "T1", "{first:?}");
    assert!(
        child_turn_running(&thread),
        "the child drains its background job"
    );

    let (_, second) = service.chat_turn(Some(&thread), "and now?").await;
    assert_eq!(second.last().unwrap()["final_text"], "T2", "{second:?}");

    // Idle thread: the service released its lease, and the draining child
    // closed its copy, so a direct run is not refused.
    let direct = crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", service.home.path())
        .env("ANTHROPIC_API_KEY", "test-api-key")
        .env("ANTHROPIC_BASE_URL", &service.mock_uri)
        .args(["--root", service.root.path().to_str().unwrap()])
        .args([
            "--thread", &thread, "exec", "-m", MOCK_MODEL, "-p", "direct",
        ])
        .timeout(Duration::from_mins(1))
        .output()
        .unwrap();
    assert!(
        direct.status.success(),
        "{}",
        String::from_utf8_lossy(&direct.stderr)
    );
    assert!(
        child_turn_running(&thread),
        "the first child still drained its job meanwhile"
    );

    for _ in 0..40 {
        if !child_turn_running(&thread) {
            break;
        }
        tokio::time::sleep(Duration::from_secs(1)).await;
    }
    assert!(
        !child_turn_running(&thread),
        "the child exited with its job"
    );
    let turns = service.home.path().join("run").join("chat-turns");
    wait_until(|| fs::read_dir(&turns).is_ok_and(|mut dir| dir.next().is_none())).await;
    service.process.kill().await.ok();
}

/// The pid of the one `zdx engine chat-turn` process of `thread`.
fn child_turn_pid(thread: &str) -> Option<i32> {
    let out = std::process::Command::new("pgrep")
        .args(["-f", &format!("engine chat-turn --thread {thread}")])
        .output()
        .ok()?;
    String::from_utf8_lossy(&out.stdout)
        .lines()
        .next()
        .and_then(|line| line.trim().parse().ok())
}

/// The thread file as `type`/`role` pairs, for comparing shapes.
fn shape(events: &[Value]) -> Vec<String> {
    events
        .iter()
        .map(|event| {
            format!(
                "{}:{}",
                event["type"].as_str().unwrap_or_default(),
                event["role"].as_str().unwrap_or_default()
            )
        })
        .collect()
}

fn count_text(events: &[Value], needle: &str) -> usize {
    events
        .iter()
        .filter(|event| event.to_string().contains(needle))
        .count()
}

/// The engine service dies (SIGKILL) during a turn, then starts again. With
/// a child turn the child is stopped with it, the lease is free, the next
/// turn runs, and the saved thread has the same shape as when the service
/// ran the turn itself. A killed service leaves its child-turn files, and the
/// next start removes them.
#[tokio::test]
async fn test_engine_death_mid_turn_recovers_like_in_process() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mut shapes = Vec::new();
    for mode in ["in_process", "child"] {
        let mock = MockServer::start().await;
        let calls = Arc::new(AtomicUsize::new(0));
        let counter = Arc::clone(&calls);
        Mock::given(method("POST"))
            .and(path("/v1/messages"))
            .respond_with(move |_req: &Request| {
                let response = sse_response(&text_sse("RECOVERED"));
                if counter.fetch_add(1, Ordering::SeqCst) == 0 {
                    response.set_delay(Duration::from_mins(1))
                } else {
                    response
                }
            })
            .mount(&mock)
            .await;
        let mut service = Service::start(mode, &mock).await;
        let mut conn = service
            .open(&service.submit(None, "slow one", "none"))
            .await;
        let thread = conn.submitted().await["thread_id"]
            .as_str()
            .unwrap()
            .to_string();
        let requests = Arc::clone(&calls);
        wait_until(|| requests.load(Ordering::SeqCst) == 1).await;
        let child = child_turn_pid(&thread);
        assert_eq!(child.is_some(), mode == "child", "{mode}");

        service.process.kill().await.ok();
        let _ = service.process.wait().await;
        if mode == "child" {
            wait_until(|| !child_turn_running(&thread)).await;
            let turns = service.home.path().join("run").join("chat-turns");
            let left = fs::read_dir(&turns).map_or(0, Iterator::count);
            assert!(left > 0, "a killed service cannot remove its files");
        }

        let mut service = service.restart(mode).await;
        if mode == "child" {
            let turns = service.home.path().join("run").join("chat-turns");
            assert_eq!(fs::read_dir(&turns).map_or(0, Iterator::count), 0);
        }
        let (_, next) = service.chat_turn(Some(&thread), "after restart").await;
        let last = next.last().unwrap();
        assert_eq!(last["status"]["status"], "completed", "{mode}: {next:?}");
        assert_eq!(last["final_text"], "RECOVERED", "{mode}");
        let saved = service.thread_events(&thread);
        assert_eq!(count_text(&saved, "slow one"), 1, "{mode}: {saved:?}");
        assert_eq!(count_text(&saved, "after restart"), 1, "{mode}: {saved:?}");
        shapes.push(shape(&saved));
        service.process.kill().await.ok();
    }
    assert_eq!(shapes[0], shapes[1], "in process vs child");
}

/// A command turn 1's child moved to the background is read and stopped by
/// turn 2, which runs in another child: `background_output` sees it running,
/// `background_kill` stops it, and the first child, which waited for it,
/// exits then instead of at the command's end.
#[tokio::test]
#[allow(clippy::too_many_lines)] // one flow checked end to end
async fn test_background_command_is_read_and_stopped_from_the_next_turn() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&bodies);
    let bg_id: Arc<Mutex<Option<String>>> = Arc::new(Mutex::new(None));
    let found = Arc::clone(&bg_id);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            let body = String::from_utf8_lossy(&req.body).to_string();
            let mut bodies = seen.lock().unwrap();
            bodies.push(body.clone());
            let id = || {
                let start = body.find("bg-").expect("a bg_id in the history");
                body[start..start + 39].to_string()
            };
            match bodies.len() {
                1 => sse_response(&tool_use_sse(
                    "toolu_job_1",
                    "bash",
                    r#"{"command": "sleep 40; echo JOB-DONE", "description": "long job"}"#,
                )),
                2 => sse_response(&text_sse("T1")),
                3 => {
                    let id = id();
                    *found.lock().unwrap() = Some(id.clone());
                    sse_response(&tool_use_sse(
                        "toolu_out_1",
                        "background_output",
                        &json!({"bg_id": id}).to_string(),
                    ))
                }
                4 => sse_response(&tool_use_sse(
                    "toolu_kill_1",
                    "background_kill",
                    &json!({"bg_id": id()}).to_string(),
                )),
                _ => sse_response(&text_sse("T2")),
            }
        })
        .mount(&mock)
        .await;
    let mut service = Service::start_with("child", "bash_foreground_bound_secs = 1", &mock).await;

    let (reply, first) = service.chat_turn(None, "start the job").await;
    let thread = reply["thread_id"].as_str().unwrap().to_string();
    assert_eq!(first.last().unwrap()["final_text"], "T1", "{first:?}");
    let first_child = child_turn_pid(&thread).expect("turn 1's child drains the job");

    let started = std::time::Instant::now();
    let (_, second) = service.chat_turn(Some(&thread), "check the job").await;
    assert_eq!(second.last().unwrap()["final_text"], "T2", "{second:?}");
    let id = bg_id.lock().unwrap().clone().expect("bg_id");
    let bodies = bodies.lock().unwrap().clone();
    let output = &bodies[3];
    assert!(output.contains(&id), "{output}");
    assert!(output.contains("running"), "turn 2 reads the job: {output}");
    assert!(!output.contains("not found"), "{output}");
    let killed = &bodies[4];
    assert!(killed.contains("killed"), "turn 2 stops the job: {killed}");

    for _ in 0..100 {
        if !child_turn_running(&thread) {
            break;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    assert!(
        !child_turn_running(&thread),
        "turn 1's child (pid {first_child}) still runs"
    );
    assert!(
        started.elapsed() < Duration::from_secs(30),
        "the first child ended with the job, not at its 40 s: {:?}",
        started.elapsed()
    );
    let job = std::process::Command::new("pgrep")
        .args(["-f", "sleep 40; echo JOB-DONE"])
        .output()
        .unwrap();
    assert!(!job.status.success(), "the job still runs");
    service.process.kill().await.ok();
}

/// A steer that arrives during the turn's last model request (after its
/// last safe point) is not added to that turn: it runs as the next turn, is
/// saved once as an ordinary user message, and the thread looks the same as
/// when the service ran the turn.
#[tokio::test]
#[allow(clippy::too_many_lines)] // one flow checked end to end, both runners
async fn test_late_steer_runs_as_the_next_turn_like_in_process() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mut shapes = Vec::new();
    for mode in ["in_process", "child"] {
        let mock = MockServer::start().await;
        let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
        let seen = Arc::clone(&bodies);
        Mock::given(method("POST"))
            .and(path("/v1/messages"))
            .respond_with(move |req: &Request| {
                let mut bodies = seen.lock().unwrap();
                bodies.push(String::from_utf8_lossy(&req.body).to_string());
                match bodies.len() {
                    1 => sse_response(&tool_use_sse(
                        "toolu_quick_1",
                        "bash",
                        r#"{"command": "echo quick", "description": "quick"}"#,
                    )),
                    2 => sse_response(&text_sse("FIRST")).set_delay(Duration::from_secs(4)),
                    _ => sse_response(&text_sse("SECOND")),
                }
            })
            .mount(&mock)
            .await;
        let mut service = Service::start(mode, &mock).await;
        let mut conn = service
            .open(&service.submit(None, "do it", "settled"))
            .await;
        let thread = conn.submitted().await["thread_id"]
            .as_str()
            .unwrap()
            .to_string();
        let requests = Arc::clone(&bodies);
        wait_until(|| requests.lock().unwrap().len() == 2).await;
        tokio::time::sleep(Duration::from_millis(500)).await;

        let mut steer = service.submit(Some(&thread), "late note", "none");
        steer["delivery"] = json!("steer");
        let steered = service.call(steer).await;
        assert_eq!(steered["in_turn"], true, "{mode}: {steered}");

        let first = conn.agent_events().await;
        assert_eq!(first.last().unwrap()["final_text"], "FIRST", "{mode}");
        assert!(
            !first
                .iter()
                .any(|event| event["type"] == "user_message_injected"),
            "{mode}: the late steer joined the turn: {first:?}"
        );
        let second = conn.agent_events().await;
        assert_eq!(
            second.last().unwrap()["final_text"],
            "SECOND",
            "{mode}: {second:?}"
        );
        assert!(bodies.lock().unwrap()[2].contains("late note"), "{mode}");
        let saved = service.thread_events(&thread);
        assert_eq!(count_text(&saved, "late note"), 1, "{mode}: {saved:?}");
        let note = saved
            .iter()
            .find(|event| event.to_string().contains("late note"))
            .unwrap();
        assert!(
            note.get("phase").is_none(),
            "{mode}: saved as a steer: {note}"
        );
        shapes.push(shape(&saved));
        service.process.kill().await.ok();
    }
    assert_eq!(shapes[0], shapes[1], "in process vs child");
}

/// The child dies (SIGKILL) while it runs a tool, with a steer passed to it
/// but not yet read. The service fails the turn, and the steer is not lost:
/// it goes back to the queue, runs as the next turn, and is saved once.
#[tokio::test]
async fn test_child_crash_requeues_an_unread_steer() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&bodies);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            let mut bodies = seen.lock().unwrap();
            bodies.push(String::from_utf8_lossy(&req.body).to_string());
            if bodies.len() == 1 {
                sse_response(&tool_use_sse(
                    "toolu_wait_1",
                    "bash",
                    r#"{"command": "sleep 20", "description": "wait"}"#,
                ))
            } else {
                sse_response(&text_sse("AFTER-CRASH"))
            }
        })
        .mount(&mock)
        .await;
    let mut service = Service::start_with("child", "bash_foreground_bound_secs = 60", &mock).await;
    let mut conn = service
        .open(&service.submit(None, "run it", "settled"))
        .await;
    let thread = conn.submitted().await["thread_id"]
        .as_str()
        .unwrap()
        .to_string();
    let requests = Arc::clone(&bodies);
    wait_until(|| requests.lock().unwrap().len() == 1).await;
    tokio::time::sleep(Duration::from_millis(500)).await;

    let mut steer = service.submit(Some(&thread), "keep this note", "none");
    steer["delivery"] = json!("steer");
    assert_eq!(service.call(steer).await["in_turn"], true);
    tokio::time::sleep(Duration::from_millis(300)).await;
    let pid = child_turn_pid(&thread).expect("child");
    // SAFETY: test-only signal to the child process found above.
    unsafe { libc::kill(pid, libc::SIGKILL) };

    let first = conn.agent_events().await;
    let failed = first.last().unwrap();
    assert_eq!(failed["status"]["status"], "failed", "{first:?}");
    let second = conn.agent_events().await;
    assert_eq!(
        second.last().unwrap()["final_text"],
        "AFTER-CRASH",
        "{second:?}"
    );
    let last_request = bodies.lock().unwrap().last().unwrap().clone();
    assert!(last_request.contains("keep this note"), "{last_request}");
    let saved = service.thread_events(&thread);
    assert_eq!(count_text(&saved, "keep this note"), 1, "{saved:?}");
    // The child saved the message; the service adds only the failure.
    assert_eq!(
        user_texts(&saved),
        ["run it", "keep this note"],
        "{saved:?}"
    );
    assert_eq!(notices(&saved, "turn_failed"), 1, "{saved:?}");
    service.process.kill().await.ok();
}

/// After a deploy the service's program path holds a newer build, so its
/// next child is newer than the service. Simulated with a wrapper at that
/// path that adds lines and fields this build does not know: the service
/// skips the unknown lines, ignores the unknown field, and the turn runs.
#[tokio::test]
async fn test_a_newer_child_works_under_this_service() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(answer_with(None, "FROM-NEWER"))
        .mount(&mock)
        .await;
    let bin = TempDir::new().unwrap();
    let program = bin.path().join("zdx");
    fs::copy(env!("CARGO_BIN_EXE_zdx"), &program).unwrap();
    let mut service = Service::start_program("child", "", &mock, program.clone()).await;

    // As `just install` does: write the new build beside it, then rename.
    let real = env!("CARGO_BIN_EXE_zdx");
    let wrapper = format!(
        "#!/bin/sh\n\"{real}\" \"$@\" | while IFS= read -r line; do\n  \
         printf '%s\\n' '{{\"event\":{{\"type\":\"from_a_newer_build\",\"detail\":1}}}}'\n  \
         printf '%s\\n' '\"also_new\"'\n  \
         printf '%s\\n' \"$line\" | sed 's/^{{\"event\":{{\"type\":\"assistant_completed\",/{{\"event\":{{\"type\":\"assistant_completed\",\"added_later\":true,/'\n\
         done\n"
    );
    let next = bin.path().join("zdx.new");
    fs::write(&next, wrapper).unwrap();
    fs::set_permissions(&next, <fs::Permissions as PermissionsExt>::from_mode(0o755)).unwrap();
    fs::rename(&next, &program).unwrap();

    let (_, events) = service.chat_turn(None, "hello newer").await;
    let last = events.last().unwrap();
    assert_eq!(last["status"]["status"], "completed", "{events:?}");
    assert_eq!(last["final_text"], "FROM-NEWER");
    assert!(
        events
            .iter()
            .any(|event| event["type"] == "assistant_completed"),
        "a known event with an added field still arrives: {events:?}"
    );
    assert!(
        service.log().contains("Skipped an unknown chat turn line"),
        "{}",
        service.log()
    );
    service.process.kill().await.ok();
}

/// The JSON a tool returned, from the last message of a provider request.
fn last_tool_result(body: &str) -> Value {
    let body: Value = serde_json::from_str(body).unwrap();
    let last = body["messages"].as_array().unwrap().last().unwrap().clone();
    let block = last["content"]
        .as_array()
        .and_then(|blocks| blocks.iter().find(|block| block["type"] == "tool_result"))
        .unwrap_or_else(|| panic!("no tool result: {last}"))
        .clone();
    let text = match &block["content"] {
        Value::String(text) => text.clone(),
        Value::Array(parts) => parts
            .iter()
            .filter_map(|part| part["text"].as_str())
            .collect(),
        other => panic!("tool result content: {other}"),
    };
    serde_json::from_str(&text).unwrap_or_else(|_| panic!("tool result: {text}"))
}

fn process_running(pattern: &str) -> bool {
    std::process::Command::new("pgrep")
        .args(["-f", pattern])
        .output()
        .is_ok_and(|out| out.status.success())
}

/// The engine service dies (SIGKILL) after turn 1 is saved, while a command
/// turn 1 moved to the background still runs (in a child turn, while that
/// child drains it). In both runners the command stops with the service; the
/// child stops too. After the restart the next turn runs, `background_output`
/// reports the job the same way, and the thread has the same shape.
#[tokio::test]
#[allow(clippy::too_many_lines)] // one flow checked end to end, both runners
async fn test_engine_death_during_a_background_drain_recovers_like_in_process() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mut runs = Vec::new();
    for mode in ["in_process", "child"] {
        let marker = format!("DRAIN-JOB-{mode}");
        let mock = MockServer::start().await;
        let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
        let seen = Arc::clone(&bodies);
        let command =
            json!({"command": format!("sleep 45; echo {marker}"), "description": "long job"})
                .to_string();
        Mock::given(method("POST"))
            .and(path("/v1/messages"))
            .respond_with(move |req: &Request| {
                let body = String::from_utf8_lossy(&req.body).to_string();
                let mut bodies = seen.lock().unwrap();
                bodies.push(body.clone());
                match bodies.len() {
                    1 => sse_response(&tool_use_sse("toolu_job_1", "bash", &command)),
                    2 => sse_response(&text_sse("T1")),
                    3 => {
                        let start = body.find("bg-").expect("a bg_id in the history");
                        let id = &body[start..start + 39];
                        sse_response(&tool_use_sse(
                            "toolu_out_1",
                            "background_output",
                            &json!({"bg_id": id}).to_string(),
                        ))
                    }
                    _ => sse_response(&text_sse("T2")),
                }
            })
            .mount(&mock)
            .await;
        let mut service = Service::start_with(mode, "bash_foreground_bound_secs = 1", &mock).await;

        let (reply, first) = service.chat_turn(None, "start the job").await;
        let thread = reply["thread_id"].as_str().unwrap().to_string();
        assert_eq!(
            first.last().unwrap()["final_text"],
            "T1",
            "{mode}: {first:?}"
        );
        assert!(process_running(&marker), "{mode}: the job runs");
        assert_eq!(
            child_turn_running(&thread),
            mode == "child",
            "{mode}: a child drains the job"
        );

        service.process.kill().await.ok();
        let _ = service.process.wait().await;
        wait_until(|| !process_running(&marker)).await;
        wait_until(|| !child_turn_running(&thread)).await;

        let mut service = service.restart(mode).await;
        let turns = service.home.path().join("run").join("chat-turns");
        assert_eq!(fs::read_dir(&turns).map_or(0, Iterator::count), 0, "{mode}");
        let (_, next) = service.chat_turn(Some(&thread), "after restart").await;
        let last = next.last().unwrap();
        assert_eq!(last["status"]["status"], "completed", "{mode}: {next:?}");
        assert_eq!(last["final_text"], "T2", "{mode}");
        let output = last_tool_result(&bodies.lock().unwrap()[3]);
        let saved = service.thread_events(&thread);
        assert_eq!(count_text(&saved, "after restart"), 1, "{mode}: {saved:?}");
        runs.push((
            shape(&saved),
            output["data"]["status"].clone(),
            output["data"]["exit_code"].clone(),
        ));
        service.process.kill().await.ok();
    }
    assert_eq!(runs[0], runs[1], "in process vs child");
}

/// An editor (ACP) turn, run first in the service and then in a child: the
/// same agent events and the same saved thread, down to the prompt's
/// `prefix_key`, and both prompts carry the editor's instruction layer.
#[tokio::test]
async fn test_child_editor_turn_matches_the_in_process_turn() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&bodies);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            seen.lock()
                .unwrap()
                .push(String::from_utf8_lossy(&req.body).to_string());
            sse_response(&text_sse("EDITOR-ANSWER"))
        })
        .mount(&mock)
        .await;
    let editor_turn = |service: &Service| {
        let mut submit = service.submit(None, "explain this", "turn");
        submit["chat"] = json!(false);
        submit["acp"] = json!(true);
        submit
    };

    let in_process = Service::start("in_process", &mock).await;
    let mut conn = in_process.open(&editor_turn(&in_process)).await;
    let thread_a = conn.submitted().await["thread_id"]
        .as_str()
        .unwrap()
        .to_string();
    let events_a = conn.agent_events().await;
    assert!(
        !in_process.log().contains(CHILD_LOG),
        "{}",
        in_process.log()
    );
    let mut child = in_process.restart("child").await;

    let mut conn = child.open(&editor_turn(&child)).await;
    let thread_b = conn.submitted().await["thread_id"]
        .as_str()
        .unwrap()
        .to_string();
    let events_b = conn.agent_events().await;
    assert!(child.log().contains(CHILD_LOG), "{}", child.log());
    assert_eq!(
        types(&events_a),
        types(&events_b),
        "{events_a:?}\n{events_b:?}"
    );
    assert_eq!(events_b.last().unwrap()["final_text"], "EDITOR-ANSWER");
    assert_eq!(
        normalized(&child.thread_events(&thread_a)),
        normalized(&child.thread_events(&thread_b)),
    );
    let bodies = bodies.lock().unwrap().clone();
    assert_eq!(bodies.len(), 2);
    for body in &bodies {
        assert!(body.contains("through the Agent Client Protocol"), "{body}");
    }
    child.process.kill().await.ok();
}

/// The `bg-…` ids in a provider request, in order of first appearance.
fn bg_ids(body: &str) -> Vec<String> {
    let mut ids = Vec::new();
    let mut rest = body;
    while let Some(start) = rest.find("bg-") {
        let id = rest[start..].chars().take(39).collect::<String>();
        if id.len() == 39 && !ids.contains(&id) {
            ids.push(id);
        }
        rest = &rest[start + 3..];
    }
    ids
}

/// `background_output`'s answer without what differs between two runs.
fn job_view(output: &Value, mode: &str) -> Value {
    let data = &output["data"];
    let text = |key: &str| data[key].as_str().unwrap_or_default().replace(mode, "MODE");
    json!({
        "status": data["status"],
        "exit_code": data["exit_code"],
        "stdout": text("stdout"),
        "stderr": text("stderr"),
        "waited_for": data["waited_for"],
    })
}

/// Two `background: true` commands of turn 1, one ending with 0 and one with
/// 7, read with `background_output` from later turns, the same in both
/// runners: turn 2 runs while the second still runs and sees the first's
/// exit code and output; turn 3 waits for the second and sees its code and
/// stderr. A child turn's child stays while the commands run (the turns
/// after it are not blocked) and exits once they have ended.
#[tokio::test]
#[allow(clippy::too_many_lines)] // one flow checked end to end, both runners
async fn test_detached_background_commands_report_their_exits_like_in_process() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mut runs = Vec::new();
    for mode in ["in_process", "child"] {
        let ok_marker = format!("DETACHED-OK-{mode}");
        let fail_marker = format!("DETACHED-FAIL-{mode}");
        let mock = MockServer::start().await;
        let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
        let seen = Arc::clone(&bodies);
        let background = |command: String| {
            json!({"command": command, "description": "a job", "background": true}).to_string()
        };
        let ok_job = background(format!("sleep 1; echo {ok_marker}"));
        let fail_job = background(format!("sleep 15; echo {fail_marker} >&2; exit 7"));
        Mock::given(method("POST"))
            .and(path("/v1/messages"))
            .respond_with(move |req: &Request| {
                let body = String::from_utf8_lossy(&req.body).to_string();
                let mut bodies = seen.lock().unwrap();
                bodies.push(body.clone());
                let read = |index: usize, wait: Option<u64>| {
                    let mut input = json!({"bg_id": bg_ids(&body)[index]});
                    if let Some(secs) = wait {
                        input["wait_for"] = json!("exit");
                        input["wait_secs"] = json!(secs);
                    }
                    sse_response(&tool_use_sse(
                        &format!("toolu_read_{}", bodies.len()),
                        "background_output",
                        &input.to_string(),
                    ))
                };
                match bodies.len() {
                    1 => sse_response(&tool_use_sse("toolu_ok_1", "bash", &ok_job)),
                    2 => sse_response(&tool_use_sse("toolu_fail_1", "bash", &fail_job)),
                    3 => sse_response(&text_sse("T1")),
                    4 => read(0, Some(20)),
                    5 => read(1, None),
                    6 => sse_response(&text_sse("T2")),
                    7 => read(1, Some(30)),
                    _ => sse_response(&text_sse("T3")),
                }
            })
            .mount(&mock)
            .await;
        let mut service = Service::start(mode, &mock).await;

        let (reply, first) = service.chat_turn(None, "start the jobs").await;
        let thread = reply["thread_id"].as_str().unwrap().to_string();
        assert_eq!(
            first.last().unwrap()["final_text"],
            "T1",
            "{mode}: {first:?}"
        );

        let (_, second) = service.chat_turn(Some(&thread), "the first?").await;
        assert_eq!(
            second.last().unwrap()["final_text"],
            "T2",
            "{mode}: {second:?}"
        );
        assert!(
            process_running(&fail_marker),
            "{mode}: turn 2 ran meanwhile"
        );
        assert_eq!(
            child_turn_running(&thread),
            mode == "child",
            "{mode}: turn 1's child waits for its commands"
        );

        let (_, third) = service.chat_turn(Some(&thread), "the second?").await;
        assert_eq!(
            third.last().unwrap()["final_text"],
            "T3",
            "{mode}: {third:?}"
        );
        wait_until(|| !child_turn_running(&thread)).await;
        let turns = service.home.path().join("run").join("chat-turns");
        wait_until(|| fs::read_dir(&turns).map_or(true, |mut dir| dir.next().is_none())).await;

        let bodies = bodies.lock().unwrap().clone();
        let views: Vec<Value> = [4, 5, 7]
            .into_iter()
            .map(|after| job_view(&last_tool_result(&bodies[after]), mode))
            .collect();
        runs.push(views);
        service.process.kill().await.ok();
    }
    assert_eq!(runs[0], runs[1], "in process vs child");
    let views = &runs[0];
    assert_eq!(views[0]["status"], "exited", "{views:?}");
    assert_eq!(views[0]["exit_code"], 0, "{views:?}");
    assert_eq!(views[0]["stdout"], "DETACHED-OK-MODE\n", "{views:?}");
    assert_eq!(views[1]["status"], "running", "{views:?}");
    assert_eq!(views[2]["status"], "exited", "{views:?}");
    assert_eq!(views[2]["exit_code"], 7, "{views:?}");
    assert_eq!(views[2]["stderr"], "DETACHED-FAIL-MODE\n", "{views:?}");
    assert_eq!(views[2]["waited_for"], "exit", "{views:?}");
}

/// A 1x1 PNG, as the chat TUI sends an attached image.
const PIXEL_PNG: &str = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";

/// One chat turn of `submit`, followed to its end: the agent events.
async fn follow_turn(service: &Service, submit: &Value) -> (String, Vec<Value>) {
    let mut conn = service.open(submit).await;
    let thread = conn.submitted().await["thread_id"]
        .as_str()
        .unwrap()
        .to_string();
    (thread, conn.agent_events().await)
}

/// A chat turn with an image whose model request fails, a rerun of it, and
/// a next turn, run first in the service and then in a child, on one home
/// and root. The provider gets the same requests (the image once, in the
/// first request, as the service sends it), the turns end the same way
/// with the same events, and the saved threads are the same: the message
/// once, the rerun adding no message. Neither the image nor the message
/// text reaches the logs.
#[tokio::test]
#[allow(clippy::too_many_lines)] // one flow checked end to end, both runners
async fn test_child_image_turn_and_rerun_match_the_in_process_turns() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&bodies);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            let mut bodies = seen.lock().unwrap();
            bodies.push(String::from_utf8_lossy(&req.body).to_string());
            match bodies.len() % 3 {
                1 => ResponseTemplate::new(400).set_body_json(json!({
                    "type": "error",
                    "error": {"type": "invalid_request_error", "message": "MOCK-REFUSED"},
                })),
                2 => sse_response(&text_sse("RERUN-OK")),
                _ => sse_response(&text_sse("NEXT-OK")),
            }
        })
        .mount(&mock)
        .await;
    let text = "describe PICTURE-NOTE";

    let run = |service: &Service| {
        let mut image = service.submit(None, text, "turn");
        image["images"] = json!([{"mime_type": "image/png", "data": PIXEL_PNG}]);
        image
    };
    let rerun = |service: &Service, thread: &str| {
        let mut rerun = service.submit(Some(thread), "", "turn");
        rerun["rerun"] = json!(true);
        rerun
    };

    let mut service = Service::start("in_process", &mock).await;
    let mut threads = Vec::new();
    let mut turns = Vec::new();
    for mode in ["in_process", "child"] {
        if mode == "child" {
            service = service.restart("child").await;
        }
        let (thread, first) = follow_turn(&service, &run(&service)).await;
        let (_, again) = follow_turn(&service, &rerun(&service, &thread)).await;
        let (_, next) =
            follow_turn(&service, &service.submit(Some(&thread), "and next", "turn")).await;
        assert_eq!(
            first.last().unwrap()["status"]["status"],
            "failed",
            "{mode}: {first:?}"
        );
        assert_eq!(
            again.last().unwrap()["final_text"],
            "RERUN-OK",
            "{mode}: {again:?}"
        );
        assert_eq!(
            next.last().unwrap()["final_text"],
            "NEXT-OK",
            "{mode}: {next:?}"
        );
        turns.push(
            [&first, &again, &next]
                .map(|events| (types(events), events.last().unwrap()["status"].clone())),
        );
        threads.push(thread);
    }
    let log = service.log();
    assert_eq!(log.matches(CHILD_LOG).count(), 3, "{log}");
    assert!(!log.contains(PIXEL_PNG), "the image is logged: {log}");
    assert!(
        !log.contains("PICTURE-NOTE"),
        "the message is logged: {log}"
    );
    assert_eq!(turns[0], turns[1], "events: in process vs child");

    let bodies = bodies.lock().unwrap().clone();
    assert_eq!(bodies.len(), 6, "one request per turn in each runner");
    let images: Vec<usize> = bodies
        .iter()
        .map(|body| body.matches(PIXEL_PNG).count())
        .collect();
    assert_eq!(images[..3], images[3..], "image in requests: {images:?}");
    // Today's behavior in the service: the thread saves the message text,
    // not the image, so the rerun and later turns send the text only.
    assert_eq!(images[..3], [1, 0, 0], "image in requests: {images:?}");
    let notes: Vec<usize> = bodies
        .iter()
        .map(|body| body.matches("PICTURE-NOTE").count())
        .collect();
    assert_eq!(notes[..3], notes[3..], "message in requests: {notes:?}");

    let saved: Vec<Vec<Value>> = threads
        .iter()
        .map(|thread| service.thread_events(thread))
        .collect();
    assert_eq!(normalized(&saved[0]), normalized(&saved[1]));
    assert_eq!(count_text(&saved[1], "PICTURE-NOTE"), 1, "{:?}", saved[1]);
    assert_eq!(count_text(&saved[0], PIXEL_PNG), 0, "{:?}", saved[0]);
    let user_messages = saved[1]
        .iter()
        .filter(|event| event["type"] == "message" && event["role"] == "user")
        .count();
    assert_eq!(
        user_messages, 2,
        "the rerun adds no message: {:?}",
        saved[1]
    );
    let dir = service.home.path().join("run").join("chat-turns");
    wait_until(|| fs::read_dir(&dir).map_or(true, |mut entries| entries.next().is_none())).await;
    service.process.kill().await.ok();
}

/// Puts `script` at `program` as `just install` puts a new build there:
/// written beside it, then renamed over it. `{real}` names this build.
fn install_program(program: &std::path::Path, script: &str) {
    let next = program.with_extension("new");
    fs::write(&next, script.replace("{real}", env!("CARGO_BIN_EXE_zdx"))).unwrap();
    fs::set_permissions(&next, <fs::Permissions as PermissionsExt>::from_mode(0o755)).unwrap();
    fs::rename(&next, program).unwrap();
}

/// Every line `conn` gets until the service closes it.
async fn rest_of(conn: &mut Conn) -> Vec<Value> {
    tokio::time::timeout(Duration::from_secs(30), async {
        let mut rest = Vec::new();
        while let Some(line) = conn.lines.next_line().await.unwrap() {
            rest.push(serde_json::from_str(&line).unwrap());
        }
        rest
    })
    .await
    .expect("the connection closed")
}

fn notices(saved: &[Value], kind: &str) -> usize {
    saved
        .iter()
        .filter(|event| event["type"] == "notice" && event["kind"] == kind)
        .count()
}

fn user_texts(saved: &[Value]) -> Vec<String> {
    saved
        .iter()
        .filter(|event| event["type"] == "message" && event["role"] == "user")
        .filter_map(|event| event["text"].as_str().map(str::to_string))
        .collect()
}

/// The child dies after it wrote the turn's `turn_finished` (the turn is on
/// disk) but before `"persisted"`. The saved, successful turn is what the
/// subscriber gets: one `turn_finished`, completed, and no failure saved.
#[tokio::test]
async fn test_child_death_after_the_saved_turn_keeps_its_result() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(answer_with(None, "SAVED-ANSWER"))
        .mount(&mock)
        .await;
    let bin = TempDir::new().unwrap();
    let program = bin.path().join("zdx");
    fs::copy(env!("CARGO_BIN_EXE_zdx"), &program).unwrap();
    let mut service = Service::start_program("child", "", &mock, program.clone()).await;
    install_program(
        &program,
        "#!/bin/sh\n\"{real}\" \"$@\" | while IFS= read -r line; do\n  \
         [ \"$line\" = '\"persisted\"' ] && exit 0\n  printf '%s\\n' \"$line\"\ndone\n",
    );

    let mut conn = service
        .open(&service.submit(None, "answer me", "turn"))
        .await;
    let thread = conn.submitted().await["thread_id"]
        .as_str()
        .unwrap()
        .to_string();
    let events = conn.agent_events().await;
    let finished = events.last().unwrap();
    assert_eq!(finished["status"]["status"], "completed", "{events:?}");
    assert_eq!(finished["final_text"], "SAVED-ANSWER");
    let rest = rest_of(&mut conn).await;
    assert!(
        !rest
            .iter()
            .any(|line| line["event"]["event"]["type"] == "turn_finished"),
        "a second outcome: {rest:?}"
    );
    let saved = service.thread_events(&thread);
    assert_eq!(notices(&saved, "turn_failed"), 0, "{saved:?}");
    assert_eq!(count_text(&saved, "SAVED-ANSWER"), 1, "{saved:?}");
    assert_eq!(user_texts(&saved), ["answer me"]);
    service.process.kill().await.ok();
}

/// The child fails after the go but before it records the message (here: a
/// build that answers the check and then crashes). The service saves the
/// message and the failure, as a turn in the service saves a turn that could
/// not start, so a rerun (the TUI's and the bot's retry) answers this
/// message, not the one before.
#[tokio::test]
async fn test_child_failure_before_the_message_is_saved_saves_it_for_the_rerun() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&bodies);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            let mut bodies = seen.lock().unwrap();
            bodies.push(String::from_utf8_lossy(&req.body).to_string());
            sse_response(&text_sse(&format!("ANSWER-{}", bodies.len())))
        })
        .mount(&mock)
        .await;
    let bin = TempDir::new().unwrap();
    let program = bin.path().join("zdx");
    fs::copy(env!("CARGO_BIN_EXE_zdx"), &program).unwrap();
    let mut service = Service::start_program("child", "", &mock, program.clone()).await;

    let (reply, first) = service.chat_turn(None, "OLDER-MESSAGE").await;
    let thread = reply["thread_id"].as_str().unwrap().to_string();
    assert_eq!(first.last().unwrap()["final_text"], "ANSWER-1");

    install_program(
        &program,
        "#!/bin/sh\nprintf '%s\\n' '{\"hello\":{\"protocol\":2}}'\nIFS= read -r go\n\
         echo \"synthetic crash after the go\" >&2\nexit 3\n",
    );
    let mut conn = service
        .open(&service.submit(Some(&thread), "NEWER-MESSAGE", "turn"))
        .await;
    conn.submitted().await;
    let failed = conn.agent_events().await;
    assert_eq!(
        failed.last().unwrap()["status"]["status"],
        "failed",
        "{failed:?}"
    );
    let rest = rest_of(&mut conn).await;
    assert!(
        !rest
            .iter()
            .any(|line| line["event"]["event"]["type"] == "turn_finished"),
        "a second outcome: {rest:?}"
    );
    let saved = service.thread_events(&thread);
    assert_eq!(
        user_texts(&saved),
        ["OLDER-MESSAGE", "NEWER-MESSAGE"],
        "{saved:?}"
    );
    assert_eq!(notices(&saved, "turn_failed"), 1, "{saved:?}");
    assert_eq!(
        bodies.lock().unwrap().len(),
        1,
        "the failed turn sent nothing"
    );

    // A rerun that fails the same way adds its failure and no message.
    let mut rerun = service.submit(Some(&thread), "", "turn");
    rerun["rerun"] = json!(true);
    let mut conn = service.open(&rerun).await;
    conn.submitted().await;
    let failed = conn.agent_events().await;
    assert_eq!(failed.last().unwrap()["status"]["status"], "failed");
    let saved = service.thread_events(&thread);
    assert_eq!(
        user_texts(&saved),
        ["OLDER-MESSAGE", "NEWER-MESSAGE"],
        "{saved:?}"
    );
    assert_eq!(notices(&saved, "turn_failed"), 2, "{saved:?}");

    install_program(&program, "#!/bin/sh\nexec \"{real}\" \"$@\"\n");
    let mut rerun = service.submit(Some(&thread), "", "turn");
    rerun["rerun"] = json!(true);
    let mut conn = service.open(&rerun).await;
    conn.submitted().await;
    let again = conn.agent_events().await;
    assert_eq!(again.last().unwrap()["final_text"], "ANSWER-2", "{again:?}");
    let request: Value = serde_json::from_str(&bodies.lock().unwrap()[1]).unwrap();
    let last = request["messages"].as_array().unwrap().last().unwrap();
    assert!(
        last.to_string().contains("NEWER-MESSAGE"),
        "the rerun answers the newer message: {last}"
    );
    let saved = service.thread_events(&thread);
    assert_eq!(
        user_texts(&saved),
        ["OLDER-MESSAGE", "NEWER-MESSAGE"],
        "{saved:?}"
    );
    service.process.kill().await.ok();
}

/// A Telegram-routed ordinary turn (the bot's topic), run first in the
/// service and then in a child: the same agent events and saved thread, and
/// both prompts carry the Telegram layer.
#[tokio::test]
async fn test_child_telegram_turn_matches_the_in_process_turn() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&bodies);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            seen.lock()
                .unwrap()
                .push(String::from_utf8_lossy(&req.body).to_string());
            sse_response(&text_sse("TOPIC-ANSWER"))
        })
        .mount(&mock)
        .await;
    let routed = |service: &Service| {
        let mut submit = service.submit(None, "hello topic", "turn");
        submit["chat"] = json!(false);
        submit["route"] = json!({"chat": -100_123, "topic": 7});
        submit
    };

    let in_process = Service::start("in_process", &mock).await;
    let (thread_a, events_a) = follow_turn(&in_process, &routed(&in_process)).await;
    assert!(
        !in_process.log().contains(CHILD_LOG),
        "{}",
        in_process.log()
    );
    let mut child = in_process.restart("child").await;
    let (thread_b, events_b) = follow_turn(&child, &routed(&child)).await;
    assert_eq!(child.log().matches(CHILD_LOG).count(), 1, "{}", child.log());
    assert_eq!(
        types(&events_a),
        types(&events_b),
        "{events_a:?}\n{events_b:?}"
    );
    assert_eq!(events_b.last().unwrap()["final_text"], "TOPIC-ANSWER");
    assert_eq!(
        normalized(&child.thread_events(&thread_a)),
        normalized(&child.thread_events(&thread_b)),
    );
    for body in bodies.lock().unwrap().iter() {
        assert!(body.contains("You are replying in Telegram"), "{body}");
    }
    child.process.kill().await.ok();
}

/// `zdx engine send --ordinary --wait` (no client, no route), first in the
/// service and then in a child: the same printed events and saved thread,
/// and both prompts carry the non-interactive (exec) layer.
#[tokio::test]
async fn test_child_engine_send_ordinary_matches_the_in_process_turn() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&bodies);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            seen.lock()
                .unwrap()
                .push(String::from_utf8_lossy(&req.body).to_string());
            sse_response(&text_sse("SENT-ANSWER"))
        })
        .mount(&mock)
        .await;
    let send = |service: &Service, thread: &str| -> Vec<Value> {
        let output = crate::fixtures::zdx_cmd()
            .env("ZDX_HOME", service.home.path())
            .args(["--root", service.root.path().to_str().unwrap()])
            .args([
                "engine",
                "send",
                "--ordinary",
                "--thread",
                thread,
                "--model",
                MOCK_MODEL,
                "-p",
                "hello send",
                "--wait",
            ])
            .timeout(Duration::from_mins(1))
            .output()
            .unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        String::from_utf8_lossy(&output.stdout)
            .lines()
            .map(|line| serde_json::from_str(line).unwrap())
            .collect()
    };
    let agent_types = |lines: &[Value]| -> Vec<String> {
        lines
            .iter()
            .filter(|line| line["event"]["type"] == "agent")
            .map(|line| line["event"]["event"]["type"].as_str().unwrap().to_string())
            .collect()
    };

    let in_process = Service::start("in_process", &mock).await;
    let lines_a = send(&in_process, "send-a");
    assert!(
        !in_process.log().contains(CHILD_LOG),
        "{}",
        in_process.log()
    );
    let mut child = in_process.restart("child").await;
    let lines_b = send(&child, "send-b");
    assert_eq!(child_turn_logs(&child, "send-b"), 1, "{}", child.log());
    assert_eq!(agent_types(&lines_a), agent_types(&lines_b));
    assert_eq!(lines_b.last().unwrap()["event"]["type"], "settled");
    assert_eq!(
        normalized(&child.thread_events("send-a")),
        normalized(&child.thread_events("send-b")),
    );
    let bodies = bodies.lock().unwrap().clone();
    assert_eq!(bodies.len(), 2);
    for body in &bodies {
        assert!(body.contains("This run is non-interactive"), "{body}");
    }
    child.process.kill().await.ok();
}

/// A submit to the orchestrator (persistent-profile) thread `thread`.
fn orchestrator_submit(
    service: &Service,
    thread: &str,
    text: &str,
    follow: &str,
    route: Option<Value>,
) -> Value {
    let mut submit = json!({
        "op": "submit",
        "root": service.root.path(),
        "thread_id": thread,
        "model": MOCK_MODEL,
        "text": text,
        "follow": follow,
    });
    if let Some(route) = route {
        submit["route"] = route;
    }
    submit
}

fn is_orchestrator_request(body: &str) -> bool {
    body.contains("ZDX Orchestrator")
}

/// How many of `thread`'s turns ran in a child process.
fn child_turn_logs(service: &Service, thread: &str) -> usize {
    service
        .log()
        .lines()
        .filter(|line| line.contains(CHILD_LOG) && line.contains(thread))
        .count()
}

/// `value` without what differs between two runs: timings, live tool
/// activity, and each `(from, to)` text, such as a worker's id.
fn stable(value: &Value, names: &[(&str, &str)]) -> Value {
    match value {
        Value::Object(map) => Value::Object(
            map.iter()
                .filter(|(key, _)| {
                    !matches!(
                        key.as_str(),
                        "seconds_since_last_activity"
                            | "turn_elapsed_seconds"
                            | "current_tool"
                            | "current_tool_input"
                            | "context"
                            | "steers"
                    )
                })
                .map(|(key, value)| (key.clone(), stable(value, names)))
                .collect(),
        ),
        Value::Array(items) => Value::Array(items.iter().map(|item| stable(item, names)).collect()),
        Value::String(text) => Value::String(
            names
                .iter()
                .filter(|(from, _)| !from.is_empty())
                .fold(text.clone(), |text, (from, to)| text.replace(from, to)),
        ),
        other => other.clone(),
    }
}

/// Reads `conn` until the thread settles: the agent events and every
/// `turn_ended` event.
async fn until_settled(conn: &mut Conn) -> (Vec<Value>, Vec<Value>) {
    tokio::time::timeout(Duration::from_mins(1), async {
        let (mut agent, mut ended) = (Vec::new(), Vec::new());
        while let Some(line) = conn.lines.next_line().await.unwrap() {
            let value: Value = serde_json::from_str(&line).unwrap();
            match value["event"]["type"].as_str() {
                Some("agent") => agent.push(value["event"]["event"].clone()),
                Some("turn_ended") => ended.push(value["event"].clone()),
                Some("settled") => return (agent, ended),
                _ => {}
            }
        }
        panic!("the stream ended before the thread settled: {agent:?}");
    })
    .await
    .expect("the thread settled")
}

/// Orchestrator turns that use all six thread controls on one worker, run
/// first in the service and then in a child. Turn 1: `Create_Thread`,
/// `Get_Thread_Status`, `Send_Thread_Message` twice (the second waits),
/// `Remove_Thread_Prompt`, and `Cancel_Thread`, while the worker's first prompt
/// runs. Turn 2, with the worker stopped: `Update_Thread`. The model gets the
/// same tool results in both runners, the worker ends the same way, and the
/// service reports the same touched worker.
#[tokio::test]
#[allow(clippy::too_many_lines)] // one flow checked end to end, both runners
async fn test_child_orchestrator_runs_the_six_thread_controls_like_in_process() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mut runs = Vec::new();
    for mode in ["in_process", "child"] {
        let mock = MockServer::start().await;
        let orchestrator: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
        let seen = Arc::clone(&orchestrator);
        let worker_calls = Arc::new(AtomicUsize::new(0));
        let worker_seen = Arc::clone(&worker_calls);
        let worker_id: Arc<Mutex<String>> = Arc::new(Mutex::new(String::new()));
        let found = Arc::clone(&worker_id);
        let project = TempDir::new().unwrap();
        let root = project.path().canonicalize().unwrap();
        Mock::given(method("POST"))
            .and(path("/v1/messages"))
            .respond_with(move |req: &Request| {
                let body = String::from_utf8_lossy(&req.body).to_string();
                if !is_orchestrator_request(&body) {
                    // The worker's first prompt runs while turn 1 uses the
                    // controls (Cancel_Thread stops it).
                    let response = sse_response(&text_sse("WORKER-ANSWER"));
                    return if worker_seen.fetch_add(1, Ordering::SeqCst) == 0 {
                        response.set_delay(Duration::from_secs(30))
                    } else {
                        response
                    };
                }
                let mut bodies = seen.lock().unwrap();
                bodies.push(body.clone());
                let step = bodies.len();
                if step == 2 {
                    let created = last_tool_result(&body);
                    *found.lock().unwrap() =
                        created["data"]["thread_id"].as_str().unwrap().to_string();
                }
                let worker = found.lock().unwrap().clone();
                let call = |name: &str, input: Value| {
                    sse_response(&tool_use_sse(
                        &format!("toolu_{step}"),
                        name,
                        &input.to_string(),
                    ))
                };
                if body.contains("toolu_rename") {
                    return sse_response(&text_sse("RENAMED"));
                }
                let last: Value = serde_json::from_str(&body).unwrap();
                let last = last["messages"].as_array().unwrap().last().unwrap().to_string();
                if last.contains("rename it") {
                    return sse_response(&tool_use_sse(
                        "toolu_rename",
                        "Update_Thread",
                        &json!({"thread_id": worker, "title": "renamed"}).to_string(),
                    ));
                }
                match step {
                    1 => call(
                        "Create_Thread",
                        json!({"prompt": "WORKER-TASK", "root": root, "title": "first title", "model": MOCK_MODEL}),
                    ),
                    2 => call("Get_Thread_Status", json!({"thread_id": worker})),
                    3 => call(
                        "Send_Thread_Message",
                        json!({"thread_id": worker, "message": "SECOND-PROMPT"}),
                    ),
                    4 => call(
                        "Send_Thread_Message",
                        json!({"thread_id": worker, "message": "THIRD-PROMPT"}),
                    ),
                    5 => {
                        let queue = last_tool_result(&body)["data"]["worker"]["queue"].clone();
                        let id = queue.as_array().unwrap().last().unwrap()["prompt_id"].clone();
                        call(
                            "Remove_Thread_Prompt",
                            json!({"thread_id": worker, "prompt_id": id.to_string()}),
                        )
                    }
                    6 => call("Cancel_Thread", json!({"thread_id": worker})),
                    7 => sse_response(&text_sse("SIX-DONE")),
                    _ => sse_response(&text_sse("UPDATE-ACK")),
                }
            })
            .mount(&mock)
            .await;
        let mut service = Service::start(mode, &mock).await;
        let mut conn = service
            .open(&orchestrator_submit(
                &service,
                "orc-six",
                "use the controls",
                "settled",
                None,
            ))
            .await;
        conn.submitted().await;
        let (first, ended) = until_settled(&mut conn).await;
        assert!(
            first
                .iter()
                .any(|event| event["type"] == "turn_finished" && event["final_text"] == "SIX-DONE"),
            "{mode}: {first:?}"
        );
        let worker = worker_id.lock().unwrap().clone();
        assert_eq!(
            ended[0]["touched_workers"],
            json!([worker]),
            "{mode}: {ended:?}"
        );

        let mut rename = orchestrator_submit(&service, "orc-six", "rename it", "settled", None);
        rename.as_object_mut().unwrap().remove("model");
        let mut conn = service.open(&rename).await;
        conn.submitted().await;
        let (second, _) = until_settled(&mut conn).await;
        assert!(
            second
                .iter()
                .any(|event| event["type"] == "turn_finished" && event["final_text"] == "RENAMED"),
            "{mode}: {second:?}"
        );

        let bodies = orchestrator.lock().unwrap().clone();
        let root_text = project.path().canonicalize().unwrap().display().to_string();
        let names = [(worker.as_str(), "W"), (root_text.as_str(), "ROOT")];
        let mut results: Vec<Value> = bodies[1..7]
            .iter()
            .map(|body| stable(&last_tool_result(body), &names))
            .collect();
        let renamed = bodies
            .iter()
            .find(|body| body.contains("toolu_rename") && body.contains("tool_result"))
            .expect("the rename result");
        results.push(stable(&last_tool_result(renamed), &names));
        for (index, result) in results.iter().enumerate() {
            assert_eq!(result["ok"], true, "{mode}: call {}: {result}", index + 1);
        }
        let meta = &service.thread_events(&worker)[0];
        assert_eq!(meta["title"], "renamed", "{mode}: {meta}");
        assert_eq!(meta["parent_thread_id"], "orc-six", "{mode}: {meta}");
        let turns = ended.len() + 1;
        assert_eq!(
            child_turn_logs(&service, "orc-six"),
            if mode == "child" { turns } else { 0 },
            "{mode}: {}",
            service.log()
        );
        // The creation snapshot's status depends on how soon the worker
        // starts; the rest is compared whole.
        results[0]["data"]["worker"]["status"] = Value::Null;
        results[0]["data"]["worker"]["idle"] = Value::Null;
        runs.push(results);
        service.process.kill().await.ok();
    }
    assert_eq!(runs[0], runs[1], "tool results: in process vs child");
}

/// The last message of a provider request, as JSON text.
fn last_message(body: &str) -> String {
    let body: Value = serde_json::from_str(body).unwrap();
    body["messages"]
        .as_array()
        .and_then(|messages| messages.last())
        .map(Value::to_string)
        .unwrap_or_default()
}

/// A Telegram orchestrator topic, end to end, first in the service and
/// then with every turn in a child: the turn creates two workers, their
/// results come back as `[worker update]` input (joined to a running turn
/// or as turns of their own, as timing gives), and every turn that follows
/// is routed to the topic and held for the renderer (the bot) until it
/// releases it. In child mode every turn of the thread runs in a child.
#[tokio::test]
#[allow(clippy::too_many_lines)] // one flow checked end to end, both runners
async fn test_child_orchestrator_worker_updates_reach_the_topic_like_in_process() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let route = json!({"chat": -100_777, "topic": 9});
    let mut runs = Vec::new();
    for mode in ["in_process", "child"] {
        let mock = MockServer::start().await;
        let orchestrator: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
        let seen = Arc::clone(&orchestrator);
        let project = TempDir::new().unwrap();
        let root = project.path().canonicalize().unwrap();
        Mock::given(method("POST"))
            .and(path("/v1/messages"))
            .respond_with(move |req: &Request| {
                let body = String::from_utf8_lossy(&req.body).to_string();
                let last = last_message(&body);
                if !is_orchestrator_request(&body) {
                    return if last.contains("TASK-TWO") {
                        sse_response(&text_sse("TWO-DONE")).set_delay(Duration::from_secs(3))
                    } else {
                        sse_response(&text_sse("ONE-DONE"))
                    };
                }
                seen.lock().unwrap().push(body.clone());
                let create = |id: &str, task: &str| {
                    sse_response(&tool_use_sse(
                        id,
                        "Create_Thread",
                        &json!({"prompt": task, "root": root, "model": MOCK_MODEL}).to_string(),
                    ))
                };
                if last.contains("toolu_c2") {
                    sse_response(&text_sse("STARTED-TWO"))
                } else if last.contains("toolu_c1") {
                    create("toolu_c2", "TASK-TWO")
                } else if last.contains("start two workers") {
                    create("toolu_c1", "TASK-ONE")
                } else {
                    sse_response(&text_sse("UPDATE-SEEN"))
                }
            })
            .mount(&mock)
            .await;
        let mut service = Service::start(mode, &mock).await;
        let thread = "orc-topic";
        let mut renderer = service
            .open(&json!({"op": "subscribe", "renderer": true}))
            .await;
        let subscribed = renderer.next().await;
        let holder = subscribed["holder"]
            .as_str()
            .expect("a holder token")
            .to_string();
        let mut first = orchestrator_submit(
            &service,
            thread,
            "start two workers",
            "none",
            Some(route.clone()),
        );
        first["follow"] = json!("none");
        assert_eq!(service.call(first).await["reply"], "submitted");

        let mut started = Vec::new();
        let mut held = 0;
        tokio::time::timeout(Duration::from_mins(1), async {
            loop {
                let event = renderer.next().await;
                let event = &event["event"];
                if event["thread_id"] != thread {
                    continue;
                }
                match event["type"].as_str() {
                    Some("turn_started") => started.push(event.clone()),
                    Some("turn_ended") if event["held"] == true => {
                        held += 1;
                        let released = service
                            .call(json!({
                                "op": "release",
                                "thread_id": thread,
                                "turn_id": event["turn_id"],
                                "holder": holder,
                            }))
                            .await;
                        assert_ne!(released["reply"], "error", "{mode}: {released}");
                    }
                    Some("settled") => break,
                    _ => {}
                }
            }
        })
        .await
        .expect("the topic settled");

        let bodies = orchestrator.lock().unwrap().clone();
        let all = bodies.join("\n");
        assert!(
            all.contains("ONE-DONE"),
            "{mode}: the first result came back"
        );
        assert!(
            all.contains("TWO-DONE"),
            "{mode}: the second result came back"
        );
        for turn in &started {
            assert_eq!(turn["route"], route, "{mode}: {turn}");
        }
        assert_eq!(
            held,
            started.len(),
            "{mode}: every turn was held for the topic"
        );
        let workers = service
            .call(json!({"op": "workers", "owner_thread_id": thread}))
            .await;
        assert_eq!(
            workers["workers"].as_array().map(Vec::len),
            Some(2),
            "{mode}: {workers}"
        );
        assert_eq!(
            child_turn_logs(&service, thread),
            if mode == "child" { started.len() } else { 0 },
            "{mode}: {}",
            service.log()
        );
        let saved = service.thread_events(thread);
        assert_eq!(count_text(&saved, "start two workers"), 1, "{mode}");
        assert_eq!(notices(&saved, "turn_failed"), 0, "{mode}: {saved:?}");
        runs.push((
            all.contains("ONE-DONE"),
            all.contains("TWO-DONE"),
            started.iter().all(|turn| turn["route"] == route),
        ));
        service.process.kill().await.ok();
    }
    assert_eq!(runs[0], runs[1], "in process vs child");
}

/// The child dies (SIGKILL) after the service ran its `Create_Thread` call.
/// The turn fails once and is not run again: the worker exists once, the
/// message and the failure are saved once, and the worker's result later
/// runs as its own update turn.
#[tokio::test]
async fn test_child_orchestrator_crash_after_a_thread_control_is_not_replayed() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let orchestrator: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&orchestrator);
    let project = TempDir::new().unwrap();
    let root = project.path().canonicalize().unwrap();
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            let body = String::from_utf8_lossy(&req.body).to_string();
            if !is_orchestrator_request(&body) {
                return sse_response(&text_sse("WORKER-RESULT")).set_delay(Duration::from_secs(2));
            }
            seen.lock().unwrap().push(body.clone());
            let last = last_message(&body);
            if last.contains("toolu_once") {
                sse_response(&text_sse("NEVER-SEEN")).set_delay(Duration::from_secs(30))
            } else if last.contains("start one") {
                sse_response(&tool_use_sse(
                    "toolu_once",
                    "Create_Thread",
                    &json!({"prompt": "TASK", "root": root, "model": MOCK_MODEL}).to_string(),
                ))
            } else {
                sse_response(&text_sse("UPDATE-SEEN"))
            }
        })
        .mount(&mock)
        .await;
    let mut service = Service::start("child", &mock).await;
    let thread = "orc-crash";
    let mut conn = service
        .open(&orchestrator_submit(
            &service,
            thread,
            "start one",
            "settled",
            None,
        ))
        .await;
    conn.submitted().await;
    let requests = Arc::clone(&orchestrator);
    wait_until(|| requests.lock().unwrap().len() == 2).await;
    let pid = child_turn_pid(thread).expect("the child turn");
    // SAFETY: test-only signal to the child process found above.
    unsafe { libc::kill(pid, libc::SIGKILL) };

    let (events, ended) = until_settled(&mut conn).await;
    let finished: Vec<&Value> = events
        .iter()
        .filter(|event| event["type"] == "turn_finished")
        .collect();
    assert_eq!(finished[0]["status"]["status"], "failed", "{events:?}");
    assert_eq!(ended.len(), finished.len(), "{ended:?}");
    let bodies = orchestrator.lock().unwrap().clone();
    let reran = bodies
        .iter()
        .filter(|body| last_message(body).contains("start one"))
        .count();
    assert_eq!(reran, 1, "the failed turn ran again");
    assert!(
        bodies.iter().any(|body| body.contains("WORKER-RESULT")),
        "the worker's result ran as an update"
    );
    let workers = service
        .call(json!({"op": "workers", "owner_thread_id": thread}))
        .await;
    assert_eq!(
        workers["workers"].as_array().map(Vec::len),
        Some(1),
        "{workers}"
    );
    let saved = service.thread_events(thread);
    assert_eq!(count_text(&saved, "start one"), 1, "{saved:?}");
    assert_eq!(notices(&saved, "turn_failed"), 1, "{saved:?}");
    service.process.kill().await.ok();
}

/// A worker's result that arrives while its orchestrator's turn still runs
/// joins that turn at its next safe point (`update_delivery = "steer"`),
/// first in the service and then in a child: the turn reports it as
/// `user_message_injected` from `worker_update`, the next model request
/// carries it, and no update turn follows.
#[tokio::test]
#[allow(clippy::too_many_lines)] // one flow checked end to end, both runners
async fn test_child_orchestrator_takes_a_worker_update_mid_turn_like_in_process() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mut runs = Vec::new();
    for mode in ["in_process", "child"] {
        let mock = MockServer::start().await;
        let orchestrator: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
        let seen = Arc::clone(&orchestrator);
        let project = TempDir::new().unwrap();
        let root = project.path().canonicalize().unwrap();
        Mock::given(method("POST"))
            .and(path("/v1/messages"))
            .respond_with(move |req: &Request| {
                let body = String::from_utf8_lossy(&req.body).to_string();
                if !is_orchestrator_request(&body) {
                    return sse_response(&text_sse("QUICK-RESULT"));
                }
                let mut bodies = seen.lock().unwrap();
                bodies.push(body.clone());
                if body.contains("QUICK-RESULT") {
                    sse_response(&text_sse("DONE-WITH-UPDATE"))
                } else if body.contains("toolu_make") {
                    // Look again until the worker's result has joined the
                    // turn (at the safe point after each look).
                    let worker = bodies[1].clone();
                    let worker = last_tool_result(&worker)["data"]["thread_id"].clone();
                    sse_response(&tool_use_sse(
                        &format!("toolu_look_{}", bodies.len()),
                        "Get_Thread_Status",
                        &json!({"thread_id": worker}).to_string(),
                    ))
                    .set_delay(Duration::from_millis(500))
                } else {
                    sse_response(&tool_use_sse(
                        "toolu_make",
                        "Create_Thread",
                        &json!({"prompt": "QUICK-TASK", "root": root, "model": MOCK_MODEL})
                            .to_string(),
                    ))
                }
            })
            .mount(&mock)
            .await;
        let mut service = Service::start(mode, &mock).await;
        let thread = "orc-steer";
        let mut conn = service
            .open(&orchestrator_submit(
                &service, thread, "make one", "settled", None,
            ))
            .await;
        conn.submitted().await;
        let (events, ended) = until_settled(&mut conn).await;
        let injected: Vec<&Value> = events
            .iter()
            .filter(|event| event["type"] == "user_message_injected")
            .collect();
        assert_eq!(injected.len(), 1, "{mode}: {events:?}");
        assert_eq!(
            injected[0]["source"], "worker_update",
            "{mode}: {injected:?}"
        );
        assert_eq!(ended.len(), 1, "{mode}: no update turn: {ended:?}");
        let bodies = orchestrator.lock().unwrap().clone();
        let last = bodies.last().unwrap();
        assert!(last.contains("QUICK-RESULT"), "{mode}: {last}");
        let saved = service.thread_events(thread);
        assert_eq!(count_text(&saved, "QUICK-RESULT"), 1, "{mode}: {saved:?}");
        assert_eq!(
            child_turn_logs(&service, thread),
            usize::from(mode == "child"),
            "{mode}"
        );
        let looks = |names: Vec<String>| -> Vec<String> {
            names
                .into_iter()
                .filter(|name| !name.starts_with("tool_") && name != "usage_update")
                .collect()
        };
        runs.push((
            looks(types(&events)),
            saved.iter().filter(|e| e["type"] == "message").count() > 0,
        ));
        service.process.kill().await.ok();
    }
    assert_eq!(runs[0], runs[1], "in process vs child");
}

/// The shell lines of a fake child that passes the compatibility check:
/// its hello, then the service's go on stdin.
const HANDSHAKE: &str = "printf '%s\\n' '{\"hello\":{\"protocol\":2}}'\nIFS= read -r go\n";

/// Installs `script` as the child turn program of `service` (see
/// [`install_program`]); `{out}` names a file the script writes.
fn fake_child(program: &std::path::Path, script: &str, out: &std::path::Path) {
    install_program(
        program,
        &script.replace("{out}", &out.display().to_string()),
    );
}

/// The thread-control channel closes with the turn. A fake child asks for
/// `Create_Thread` once the turn is cancelled: the service refuses it as
/// `turn_ended` and runs nothing. Another fake child asks after its turn
/// is saved: its stdin is already closed. No worker is created either way.
#[tokio::test]
#[allow(clippy::too_many_lines)] // two fake children, one flow each
async fn test_thread_controls_end_with_the_child_turn() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(answer_with(None, "UNUSED"))
        .mount(&mock)
        .await;
    let bin = TempDir::new().unwrap();
    let program = bin.path().join("zdx");
    fs::copy(env!("CARGO_BIN_EXE_zdx"), &program).unwrap();
    let mut service = Service::start_program("child", "", &mock, program.clone()).await;
    let root = service.root.path().canonicalize().unwrap();
    let call = json!({"tool_call": {"id": 1, "tool": "Create_Thread", "input": {"prompt": "LATE", "root": root}}})
        .to_string();

    // After cancel.
    let out = bin.path().join("after-cancel.txt");
    fake_child(
        &program,
        &format!(
            "#!/bin/sh\n{HANDSHAKE}trap 'printf \"%s\\n\" \"$CALL\"; IFS= read -r reply; printf \"%s\\n\" \"$reply\" > \"{{out}}\"; exit 0' INT\nCALL='{call}'\nsleep 60 &\nwait\n"
        ),
        &out,
    );
    let mut conn = service
        .open(&orchestrator_submit(
            &service, "orc-late", "go", "turn", None,
        ))
        .await;
    conn.submitted().await;
    wait_until(|| child_turn_running("orc-late")).await;
    tokio::time::sleep(Duration::from_millis(300)).await;
    let cancel = service
        .call(json!({"op": "cancel", "thread_id": "orc-late"}))
        .await;
    assert_ne!(cancel["reply"], "error", "{cancel}");
    conn.agent_events().await;
    wait_until(|| out.exists()).await;
    let reply: Value = serde_json::from_str(fs::read_to_string(&out).unwrap().trim()).unwrap();
    assert_eq!(reply["id"], 1, "{reply}");
    assert_eq!(reply["output"]["ok"], false, "{reply}");
    assert_eq!(reply["output"]["error"]["code"], "turn_ended", "{reply}");

    // After the turn is saved.
    let out = bin.path().join("after-save.txt");
    let finished = json!({"event": {"type": "turn_finished", "status": {"status": "completed"}, "final_text": "FAKE", "messages": [], "prior_message_count": 0}})
        .to_string();
    fake_child(
        &program,
        &format!(
            "#!/bin/sh\n{HANDSHAKE}printf '%s\\n' '{finished}' '\"persisted\"'\nsleep 1\nprintf '%s\\n' '{call}'\nif IFS= read -r reply; then printf 'GOT %s\\n' \"$reply\" > \"{{out}}\"; else echo EOF > \"{{out}}\"; fi\n"
        ),
        &out,
    );
    let (_, events) = follow_turn(
        &service,
        &orchestrator_submit(&service, "orc-done", "go", "turn", None),
    )
    .await;
    assert_eq!(events.last().unwrap()["final_text"], "FAKE", "{events:?}");
    wait_until(|| out.exists()).await;
    assert_eq!(fs::read_to_string(&out).unwrap().trim(), "EOF");

    for owner in ["orc-late", "orc-done"] {
        let workers = service
            .call(json!({"op": "workers", "owner_thread_id": owner}))
            .await;
        assert_eq!(
            workers["workers"].as_array().map(Vec::len),
            Some(0),
            "{owner}: {workers}"
        );
    }
    service.process.kill().await.ok();
}

/// The service's log lines that say a child refused a turn.
const REFUSED_LOG: &str = "refused the turn before it ran anything";

/// A child that cannot run the turn exactly never gets the go, so it ran
/// nothing, and the service runs the turn itself: a build from before the
/// check (it rejects `--protocol`), a child that answers another protocol,
/// and one that refuses. Each turn completes once, with one saved message
/// and no failure, and a rerun answers the right message.
#[tokio::test]
#[allow(clippy::too_many_lines)] // three refusals, a rerun, and the real build again
async fn test_an_incompatible_child_never_runs_and_the_turn_runs_in_the_service() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&bodies);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            let mut bodies = seen.lock().unwrap();
            bodies.push(String::from_utf8_lossy(&req.body).to_string());
            sse_response(&text_sse(&format!("ANSWER-{}", bodies.len())))
        })
        .mount(&mock)
        .await;
    let bin = TempDir::new().unwrap();
    let program = bin.path().join("zdx");
    fs::copy(env!("CARGO_BIN_EXE_zdx"), &program).unwrap();
    let mut service = Service::start_program("child", "", &mock, program.clone()).await;
    let started = bin.path().join("started");
    let children = [
        "#!/bin/sh\necho \"error: unexpected argument '--protocol' found\" >&2\nexit 2\n"
            .to_string(),
        format!(
            "#!/bin/sh\nprintf '%s\\n' '{{\"hello\":{{\"protocol\":99}}}}'\nIFS= read -r go\n\
             [ -n \"$go\" ] && touch '{}'\nexit 0\n",
            started.display()
        ),
        "#!/bin/sh\nprintf '%s\\n' '{\"refused\":{\"reason\":\"synthetic refusal\"}}'\n"
            .to_string(),
    ];

    let mut thread: Option<String> = None;
    for (n, script) in children.iter().enumerate() {
        install_program(&program, script);
        let text = format!("MESSAGE-{n}");
        let (reply, events) = service.chat_turn(thread.as_deref(), &text).await;
        let id = reply["thread_id"].as_str().unwrap().to_string();
        let last = events.last().unwrap();
        assert_eq!(last["status"]["status"], "completed", "{events:?}");
        assert_eq!(last["final_text"], format!("ANSWER-{}", n + 1));
        assert_eq!(
            events
                .iter()
                .filter(|e| e["type"] == "turn_finished")
                .count(),
            1
        );
        let saved = service.thread_events(&id);
        assert_eq!(user_texts(&saved).last().unwrap(), &text, "{saved:?}");
        assert_eq!(notices(&saved, "turn_failed"), 0, "{saved:?}");
        thread = Some(id);
    }
    let thread = thread.unwrap();
    assert!(
        !started.exists(),
        "a child that answered another protocol got the go"
    );
    let log = service.log();
    for reason in [
        "it exited before it answered the check",
        "it speaks child protocol 99, this service 2",
        "synthetic refusal",
    ] {
        assert!(
            log.lines()
                .any(|line| line.contains(REFUSED_LOG) && line.contains(reason)),
            "{reason}: {log}"
        );
    }
    assert_eq!(
        service.log().matches(CHILD_LOG).count(),
        0,
        "{}",
        service.log()
    );

    let mut rerun = service.submit(Some(&thread), "", "turn");
    rerun["rerun"] = json!(true);
    let mut conn = service.open(&rerun).await;
    conn.submitted().await;
    let again = conn.agent_events().await;
    assert_eq!(again.last().unwrap()["final_text"], "ANSWER-4", "{again:?}");
    let request: Value = serde_json::from_str(&bodies.lock().unwrap()[3]).unwrap();
    let last_user = request["messages"]
        .as_array()
        .unwrap()
        .iter()
        .rfind(|message| message["role"] == "user")
        .unwrap();
    assert!(last_user.to_string().contains("MESSAGE-2"), "{last_user}");
    let saved = service.thread_events(&thread);
    assert_eq!(user_texts(&saved), ["MESSAGE-0", "MESSAGE-1", "MESSAGE-2"]);
    assert_eq!(
        fs::read_dir(service.home.path().join("run").join("chat-turns")).map_or(0, Iterator::count),
        0
    );

    // The real build again: the next turn runs in a child.
    install_program(&program, "#!/bin/sh\nexec \"{real}\" \"$@\"\n");
    let (_, events) = service.chat_turn(Some(&thread), "MESSAGE-3").await;
    assert_eq!(events.last().unwrap()["final_text"], "ANSWER-5");
    assert_eq!(
        service.log().matches(CHILD_LOG).count(),
        1,
        "{}",
        service.log()
    );
    service.process.kill().await.ok();
}

/// A child that sends turn lines without answering the check may have run
/// part of the turn: the service stops it and fails the turn once (the
/// message and the failure saved), and never runs the turn again itself.
#[tokio::test]
async fn test_a_child_that_skips_the_check_is_stopped_and_never_rerun() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mock = MockServer::start().await;
    let calls = Arc::new(AtomicUsize::new(0));
    let counted = Arc::clone(&calls);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |_: &Request| {
            counted.fetch_add(1, Ordering::SeqCst);
            sse_response(&text_sse("NEVER"))
        })
        .mount(&mock)
        .await;
    let bin = TempDir::new().unwrap();
    let program = bin.path().join("zdx");
    fs::copy(env!("CARGO_BIN_EXE_zdx"), &program).unwrap();
    let mut service = Service::start_program("child", "", &mock, program.clone()).await;
    install_program(
        &program,
        "#!/bin/sh\nprintf '%s\\n' '{\"event\":{\"type\":\"assistant_delta\",\"text\":\"x\"}}'\nsleep 30\n",
    );
    let mut conn = service
        .open(&service.submit(None, "UNCHECKED", "turn"))
        .await;
    let thread = conn.submitted().await["thread_id"]
        .as_str()
        .unwrap()
        .to_string();
    let events = conn.agent_events().await;
    assert_eq!(
        events.len(),
        1,
        "no event of the unchecked child: {events:?}"
    );
    assert_eq!(events[0]["status"]["status"], "failed", "{events:?}");
    let saved = service.thread_events(&thread);
    assert_eq!(user_texts(&saved), ["UNCHECKED"], "{saved:?}");
    assert_eq!(notices(&saved, "turn_failed"), 1, "{saved:?}");
    assert_eq!(
        calls.load(Ordering::SeqCst),
        0,
        "the turn ran again in the service"
    );
    wait_until(|| !child_turn_running(&thread)).await;

    install_program(&program, "#!/bin/sh\nexec \"{real}\" \"$@\"\n");
    let (_, events) = service.chat_turn(Some(&thread), "NEXT").await;
    assert_eq!(
        events.last().unwrap()["final_text"],
        "NEVER",
        "the lease is free"
    );
    service.process.kill().await.ok();
}

/// A mock that counts its requests and answers each with `answer`.
async fn counting_mock(answer: &'static str) -> (MockServer, Arc<AtomicUsize>) {
    let mock = MockServer::start().await;
    let calls = Arc::new(AtomicUsize::new(0));
    let counted = Arc::clone(&calls);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |_: &Request| {
            counted.fetch_add(1, Ordering::SeqCst);
            sse_response(&text_sse(answer))
        })
        .mount(&mock)
        .await;
    (mock, calls)
}

/// A cancel while the child has not answered the check: the turn ends
/// interrupted, the message is saved once with the interruption, and
/// nothing runs: no model request, no turn in the service. A chat turn and
/// an orchestrator turn, then the real build answers the next message.
#[tokio::test]
async fn test_a_cancel_during_the_check_runs_nothing() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let (mock, calls) = counting_mock("AFTER-CANCEL").await;
    let bin = TempDir::new().unwrap();
    let program = bin.path().join("zdx");
    fs::copy(env!("CARGO_BIN_EXE_zdx"), &program).unwrap();
    let mut service = Service::start_program("child", "", &mock, program.clone()).await;
    install_program(&program, "#!/bin/sh\nsleep 60\n");

    let chat = service.submit(Some("chat-cancel"), "CANCEL-ME", "turn");
    let mut chat = chat;
    chat["model"] = json!(MOCK_MODEL);
    for (thread, submit) in [
        ("chat-cancel", chat),
        (
            "orc-cancel",
            orchestrator_submit(&service, "orc-cancel", "CANCEL-ME", "turn", None),
        ),
    ] {
        let mut conn = service.open(&submit).await;
        conn.submitted().await;
        wait_until(|| child_turn_running(thread)).await;
        let cancel = service
            .call(json!({"op": "cancel", "thread_id": thread}))
            .await;
        assert_ne!(cancel["reply"], "error", "{cancel}");
        let events = conn.agent_events().await;
        assert_eq!(events.len(), 1, "{events:?}");
        assert_eq!(events[0]["status"]["status"], "interrupted", "{events:?}");
        let saved = service.thread_events(thread);
        assert_eq!(user_texts(&saved), ["CANCEL-ME"], "{saved:?}");
        assert_eq!(
            saved.iter().filter(|e| e["type"] == "interrupted").count(),
            1,
            "{saved:?}"
        );
        assert_eq!(notices(&saved, "turn_failed"), 0, "{saved:?}");
        wait_until(|| !child_turn_running(thread)).await;
    }
    assert_eq!(calls.load(Ordering::SeqCst), 0, "a cancelled turn ran");
    assert!(!service.log().contains(REFUSED_LOG), "{}", service.log());

    install_program(&program, "#!/bin/sh\nexec \"{real}\" \"$@\"\n");
    let (_, events) = service.chat_turn(Some("chat-cancel"), "NEXT").await;
    assert_eq!(events.last().unwrap()["final_text"], "AFTER-CANCEL");
    assert_eq!(
        child_turn_logs(&service, "chat-cancel"),
        1,
        "{}",
        service.log()
    );
    service.process.kill().await.ok();
}

/// A thread-control call before the child's hello is never run: the child
/// is stopped, the orchestrator turn fails once with its message saved, no
/// worker exists, and the model was never asked.
#[tokio::test]
async fn test_a_thread_control_before_the_check_runs_nothing() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let (mock, calls) = counting_mock("UNUSED").await;
    let bin = TempDir::new().unwrap();
    let program = bin.path().join("zdx");
    fs::copy(env!("CARGO_BIN_EXE_zdx"), &program).unwrap();
    let mut service = Service::start_program("child", "", &mock, program.clone()).await;
    let root = service.root.path().canonicalize().unwrap();
    let call = json!({"tool_call": {"id": 1, "tool": "Create_Thread", "input": {"prompt": "EARLY", "root": root}}})
        .to_string();
    install_program(
        &program,
        &format!("#!/bin/sh\nprintf '%s\\n' '{call}'\nsleep 60\n"),
    );
    let (_, events) = follow_turn(
        &service,
        &orchestrator_submit(&service, "orc-early", "EARLY-CALL", "turn", None),
    )
    .await;
    assert_eq!(
        events.last().unwrap()["status"]["status"],
        "failed",
        "{events:?}"
    );
    let saved = service.thread_events("orc-early");
    assert_eq!(user_texts(&saved), ["EARLY-CALL"], "{saved:?}");
    assert_eq!(notices(&saved, "turn_failed"), 1, "{saved:?}");
    let workers = service
        .call(json!({"op": "workers", "owner_thread_id": "orc-early"}))
        .await;
    assert_eq!(
        workers["workers"].as_array().map(Vec::len),
        Some(0),
        "{workers}"
    );
    assert_eq!(calls.load(Ordering::SeqCst), 0);
    wait_until(|| !child_turn_running("orc-early")).await;
    service.process.kill().await.ok();
}

/// A child that never answers the check is stopped after the check's
/// timeout and never got the go; the turn then runs in the service, once.
/// The orchestrator turn of a child without thread-control support (it
/// answers protocol 1) runs in the service the same way, before any model
/// request reaches the child.
#[tokio::test]
async fn test_a_silent_or_older_child_gives_the_turn_back() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let (mock, calls) = counting_mock("IN-SERVICE").await;
    let bin = TempDir::new().unwrap();
    let program = bin.path().join("zdx");
    fs::copy(env!("CARGO_BIN_EXE_zdx"), &program).unwrap();
    let mut service = Service::start_program("child", "", &mock, program.clone()).await;
    let started = bin.path().join("started");

    install_program(
        &program,
        &format!(
            "#!/bin/sh\nprintf '%s\\n' '{{\"hello\":{{\"protocol\":1}}}}'\nIFS= read -r go\n[ -n \"$go\" ] && touch '{}'\nsleep 60\n",
            started.display()
        ),
    );
    let (_, events) = follow_turn(
        &service,
        &orchestrator_submit(&service, "orc-old", "OLD-CHILD", "turn", None),
    )
    .await;
    assert_eq!(
        events.last().unwrap()["final_text"],
        "IN-SERVICE",
        "{events:?}"
    );
    let saved = service.thread_events("orc-old");
    assert_eq!(user_texts(&saved), ["OLD-CHILD"], "{saved:?}");
    assert!(!started.exists(), "a protocol 1 child got the go");
    assert_eq!(calls.load(Ordering::SeqCst), 1);

    install_program(&program, "#!/bin/sh\nsleep 60\n");
    let started_at = std::time::Instant::now();
    let (_, events) = service.chat_turn(None, "SILENT-CHILD").await;
    assert!(
        started_at.elapsed() >= Duration::from_secs(29),
        "{:?}",
        started_at.elapsed()
    );
    assert_eq!(
        events.last().unwrap()["final_text"],
        "IN-SERVICE",
        "{events:?}"
    );
    assert_eq!(calls.load(Ordering::SeqCst), 2);
    let log = service.log();
    assert!(log.contains("did not answer the check in time"), "{log}");
    assert!(
        log.contains("it speaks child protocol 1, this service 2"),
        "{log}"
    );
    assert_eq!(log.matches(CHILD_LOG).count(), 0, "{log}");
    service.process.kill().await.ok();
}

/// Runs a chat turn with a steer that joins it, then kills the child
/// during the model request that carries the steer. With `program` a
/// wrapper that drops `user_message_injected` lines, the steer's report is
/// lost on the way (the window between the child adding the steer and the
/// service reading its report). Returns the saved thread and how many model
/// requests carried the steer.
async fn steer_then_kill_child(program: Option<&str>) -> (Vec<Value>, usize) {
    let mock = MockServer::start().await;
    let bodies: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&bodies);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            let body = String::from_utf8_lossy(&req.body).to_string();
            let mut bodies = seen.lock().unwrap();
            bodies.push(body.clone());
            let carries = body.contains("STEER-NOTE");
            let first_with_steer =
                carries && bodies.iter().filter(|b| b.contains("STEER-NOTE")).count() == 1;
            if bodies.len() == 1 {
                sse_response(&tool_use_sse(
                    "toolu_wait",
                    "bash",
                    r#"{"command": "sleep 2", "description": "wait"}"#,
                ))
            } else if first_with_steer {
                sse_response(&text_sse("NEVER")).set_delay(Duration::from_mins(1))
            } else {
                sse_response(&text_sse("AFTER"))
            }
        })
        .mount(&mock)
        .await;
    let bin = TempDir::new().unwrap();
    let path_ = bin.path().join("zdx");
    fs::copy(env!("CARGO_BIN_EXE_zdx"), &path_).unwrap();
    let mut service = Service::start_program(
        "child",
        "bash_foreground_bound_secs = 60",
        &mock,
        path_.clone(),
    )
    .await;
    if let Some(script) = program {
        install_program(&path_, script);
    }
    let mut conn = service
        .open(&service.submit(None, "do it", "settled"))
        .await;
    let thread = conn.submitted().await["thread_id"]
        .as_str()
        .unwrap()
        .to_string();
    let requests = Arc::clone(&bodies);
    wait_until(|| requests.lock().unwrap().len() == 1).await;
    let mut steer = service.submit(Some(&thread), "STEER-NOTE", "none");
    steer["delivery"] = json!("steer");
    assert_eq!(service.call(steer).await["in_turn"], true);
    let requests = Arc::clone(&bodies);
    wait_until(|| {
        requests
            .lock()
            .unwrap()
            .iter()
            .any(|b| b.contains("STEER-NOTE"))
    })
    .await;
    tokio::time::sleep(Duration::from_millis(300)).await;
    std::process::Command::new("pkill")
        .args([
            "-KILL",
            "-f",
            &format!("engine chat-turn --thread {thread}"),
        ])
        .status()
        .unwrap();
    until_settled(&mut conn).await;
    let saved = service.thread_events(&thread);
    let carried = bodies
        .lock()
        .unwrap()
        .iter()
        .filter(|b| b.contains("STEER-NOTE"))
        .count();
    service.process.kill().await.ok();
    (saved, carried)
}

/// The steer-replay window of child turns, both sides of it. A child killed
/// after it reported a steer it added (the model already had it): the
/// steer is saved once and does not run again. A child killed after it
/// added a steer whose report never reached the service (simulated by a
/// wrapper that drops the report): the service gives the steer back and
/// it runs again as the next turn, so the model gets it twice and the
/// thread saves it twice.
#[tokio::test]
async fn test_child_death_around_a_steer_report() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let (saved, carried) = steer_then_kill_child(None).await;
    assert_eq!(count_text(&saved, "STEER-NOTE"), 1, "{saved:?}");
    assert_eq!(carried, 1, "the reported steer never runs again");
    assert_eq!(notices(&saved, "turn_failed"), 1, "{saved:?}");

    let (saved, carried) = steer_then_kill_child(Some(
        "#!/bin/sh\n\"{real}\" \"$@\" | grep --line-buffered -v '\"type\":\"user_message_injected\"'\n",
    ))
    .await;
    assert_eq!(carried, 2, "the unreported steer ran again");
    assert_eq!(count_text(&saved, "STEER-NOTE"), 2, "{saved:?}");
}

/// With `[workers] update_delivery = "queue"`, a worker's result never
/// joins a running child turn: it waits and runs as its own update turn,
/// first in the service and then in a child. No `user_message_injected`,
/// so no steer for a dying child to give back.
#[tokio::test]
#[allow(clippy::too_many_lines)] // one flow checked end to end, both runners
async fn test_queued_worker_updates_never_join_a_child_turn() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let mut runs = Vec::new();
    for mode in ["in_process", "child"] {
        let mock = MockServer::start().await;
        let orchestrator: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
        let seen = Arc::clone(&orchestrator);
        let project = TempDir::new().unwrap();
        let root = project.path().canonicalize().unwrap();
        Mock::given(method("POST"))
            .and(path("/v1/messages"))
            .respond_with(move |req: &Request| {
                let body = String::from_utf8_lossy(&req.body).to_string();
                if !is_orchestrator_request(&body) {
                    return sse_response(&text_sse("QUICK-RESULT"));
                }
                let mut bodies = seen.lock().unwrap();
                bodies.push(body.clone());
                let last = last_message(&body);
                if last.contains("QUICK-RESULT") {
                    sse_response(&text_sse("UPDATE-TURN"))
                } else if body.contains("toolu_make") {
                    // Look until the worker is done, so its result arrives
                    // while this turn runs.
                    let worker = last_tool_result(&bodies[1])["data"]["thread_id"].clone();
                    if body.contains("\"completed\"") {
                        sse_response(&text_sse("FIRST-TURN"))
                    } else {
                        sse_response(&tool_use_sse(
                            &format!("toolu_look_{}", bodies.len()),
                            "Get_Thread_Status",
                            &json!({"thread_id": worker}).to_string(),
                        ))
                        .set_delay(Duration::from_millis(300))
                    }
                } else {
                    sse_response(&tool_use_sse(
                        "toolu_make",
                        "Create_Thread",
                        &json!({"prompt": "QUICK-TASK", "root": root, "model": MOCK_MODEL})
                            .to_string(),
                    ))
                }
            })
            .mount(&mock)
            .await;
        let mut service =
            Service::start_with(mode, "[workers]\nupdate_delivery = \"queue\"\n", &mock).await;
        let thread = "orc-queue";
        let mut conn = service
            .open(&orchestrator_submit(
                &service, thread, "make one", "settled", None,
            ))
            .await;
        conn.submitted().await;
        let (events, ended) = until_settled(&mut conn).await;
        assert!(
            !events
                .iter()
                .any(|event| event["type"] == "user_message_injected"),
            "{mode}: {events:?}"
        );
        let finals: Vec<&str> = events
            .iter()
            .filter(|event| event["type"] == "turn_finished")
            .filter_map(|event| event["final_text"].as_str())
            .collect();
        assert_eq!(finals, ["FIRST-TURN", "UPDATE-TURN"], "{mode}: {events:?}");
        assert_eq!(ended.len(), 2, "{mode}");
        assert_eq!(
            child_turn_logs(&service, thread),
            if mode == "child" { 2 } else { 0 },
            "{mode}"
        );
        let saved = service.thread_events(thread);
        assert_eq!(count_text(&saved, "QUICK-RESULT"), 1, "{mode}: {saved:?}");
        runs.push((finals.len(), shape(&saved)));
        service.process.kill().await.ok();
    }
    assert_eq!(runs[0], runs[1], "in process vs child");
}
