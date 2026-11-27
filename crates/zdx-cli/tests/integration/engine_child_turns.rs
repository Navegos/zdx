//! `[engine] chat_turns = "child"`: text-only chat TUI turns run in a child
//! `zdx engine chat-turn` process behind the engine service, and behave as
//! the same turn run in the service.

use std::fs;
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
    process: tokio::process::Child,
}

impl Service {
    async fn start(chat_turns: &str, mock: &MockServer) -> Self {
        Self::start_with(chat_turns, "", mock).await
    }

    /// Like [`Self::start`], with `extra` top-level config lines.
    async fn start_with(chat_turns: &str, extra: &str, mock: &MockServer) -> Self {
        let home = TempDir::new().unwrap();
        fs::write(home.path().join("extra.toml"), extra).unwrap();
        Self::spawn_on(home, TempDir::new().unwrap(), chat_turns, mock.uri()).await
    }

    /// Stops this service and starts one with `chat_turns` on the same home
    /// and root.
    async fn restart(self, chat_turns: &str) -> Self {
        let Self {
            home,
            root,
            mock_uri,
            mut process,
        } = self;
        process.kill().await.ok();
        let _ = process.wait().await;
        Self::spawn_on(home, root, chat_turns, mock_uri).await
    }

    async fn spawn_on(home: TempDir, root: TempDir, chat_turns: &str, mock_uri: String) -> Self {
        let extra = fs::read_to_string(home.path().join("extra.toml")).unwrap_or_default();
        fs::write(
            home.path().join("config.toml"),
            format!("{extra}\n[engine]\nchat_turns = \"{chat_turns}\"\n"),
        )
        .unwrap();
        let socket = home.path().join("run").join("engine.sock");
        let _ = fs::remove_file(&socket);
        let process = tokio::process::Command::new(env!("CARGO_BIN_EXE_zdx"))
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
            process,
        };
        let mut waited = Duration::ZERO;
        while !socket.exists() {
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
