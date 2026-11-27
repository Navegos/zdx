//! `zdx acp` starts the Go ACP agent in its own place (exec): it gets
//! `acp --root ROOT`, this `ZDX_HOME`, and the editor's stdin and stdout
//! unchanged, so stdout carries only what the agent writes. The first test
//! uses a fake agent script; the opt-in test at the end runs a built
//! `zdx-go` named by `ZDX_GO_TEST_BIN` against a real engine service and a
//! mock provider.

#![cfg(unix)]

use std::io::Write as _;
use std::os::unix::fs::PermissionsExt as _;
use std::path::Path;
use std::process::{Command, Stdio};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use tempfile::tempdir;
use tokio::io::{AsyncBufReadExt as _, AsyncWriteExt as _, BufReader, Lines};
use tokio::process::{ChildStdin, ChildStdout};
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, Request};

use crate::fixtures::{MOCK_MODEL, sse_response, text_sse, tool_use_sse};

#[test]
fn test_acp_execs_the_go_agent_with_the_editors_stdio() {
    let dir = tempdir().unwrap();
    let base = dir.path().canonicalize().unwrap();
    let (home, zdx_home, root) = (
        base.join("home"),
        base.join("zdx-home"),
        base.join("project"),
    );
    for path in [&home, &zdx_home, &root] {
        std::fs::create_dir_all(path).unwrap();
    }
    let agent = home.join("fake-zdx-go");
    std::fs::write(
        &agent,
        "#!/bin/sh\necho \"pid=$$ args=$* home=$ZDX_HOME\" >&2\nwhile IFS= read -r line; do printf 'echo:%s\\n' \"$line\"; done\n",
    )
    .unwrap();
    std::fs::set_permissions(&agent, std::fs::Permissions::from_mode(0o755)).unwrap();

    let mut child = Command::new(env!("CARGO_BIN_EXE_zdx"))
        .env_clear()
        .env("PATH", "/usr/bin:/bin")
        .env("HOME", &home)
        .env("ZDX_HOME", &zdx_home)
        .env("ZDX_GO", &agent)
        .args(["--root", root.to_str().unwrap(), "acp"])
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    let pid = child.id();
    let mut stdin = child.stdin.take().unwrap();
    stdin
        .write_all(b"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\"}\n")
        .unwrap();
    drop(stdin);
    let output = child.wait_with_output().unwrap();
    assert!(output.status.success(), "{output:?}");

    let stdout = String::from_utf8(output.stdout).unwrap();
    assert_eq!(
        stdout, "echo:{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\"}\n",
        "stdout must carry only the agent's lines"
    );
    let stderr = String::from_utf8(output.stderr).unwrap();
    let expected = format!(
        "pid={pid} args=acp --root {} home={}",
        root.display(),
        zdx_home.display()
    );
    assert!(stderr.contains(&expected), "{stderr}");
}

/// The editor side of a real `zdx acp`: JSON-RPC lines on its stdin and
/// stdout.
struct Editor {
    stdin: ChildStdin,
    stdout: Lines<BufReader<ChildStdout>>,
    next_id: u64,
}

impl Editor {
    async fn send(&mut self, message: &Value) {
        let mut line = message.to_string();
        line.push('\n');
        self.stdin.write_all(line.as_bytes()).await.unwrap();
    }

    async fn request(&mut self, method: &str, params: Value) -> u64 {
        self.next_id += 1;
        let id = self.next_id;
        self.send(&json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params}))
            .await;
        id
    }

    async fn read(&mut self) -> Value {
        let line = tokio::time::timeout(Duration::from_mins(1), self.stdout.next_line())
            .await
            .expect("no message from zdx acp in a minute")
            .unwrap()
            .expect("zdx acp closed stdout");
        serde_json::from_str(&line).unwrap_or_else(|_| panic!("stdout line is not JSON: {line}"))
    }

    /// The session updates before the response to `id`, and the response.
    async fn until(&mut self, id: u64) -> (Vec<Value>, Value) {
        let mut updates = Vec::new();
        loop {
            let message = self.read().await;
            assert_eq!(message["jsonrpc"], "2.0", "{message}");
            if message["method"] == "session/update" {
                updates.push(message["params"]["update"].clone());
            } else if message["id"] == id {
                return (updates, message);
            } else {
                panic!("unexpected message {message}");
            }
        }
    }
}

fn message_text(updates: &[Value]) -> String {
    updates
        .iter()
        .filter(|u| u["sessionUpdate"] == "agent_message_chunk")
        .filter_map(|u| u["content"]["text"].as_str())
        .collect()
}

/// What the mock provider saw: the model of each agent request (one with
/// tools) and of each title request (no tools).
#[derive(Default)]
struct Seen {
    agent_models: Vec<String>,
    title_models: Vec<String>,
    /// Each agent request: the marker of its last message, its system
    /// prompt, and its tool names.
    agent_requests: Vec<(String, String, Vec<String>)>,
    /// Each agent request's messages, as sent.
    agent_messages: Vec<Value>,
}

/// A request's system prompt: a string, or the text of its blocks.
fn system_text(body: &Value) -> String {
    match &body["system"] {
        Value::String(text) => text.clone(),
        Value::Array(blocks) => blocks
            .iter()
            .filter_map(|b| b["text"].as_str())
            .collect::<Vec<_>>()
            .join("\n"),
        _ => String::new(),
    }
}

/// The text and tool results of the request's last message, joined.
fn last_message(body: &Value) -> String {
    let Some(last) = body["messages"].as_array().and_then(|m| m.last()) else {
        return String::new();
    };
    match &last["content"] {
        Value::String(text) => text.clone(),
        Value::Array(blocks) => blocks
            .iter()
            .map(|b| match b["type"].as_str() {
                Some("tool_result") => {
                    format!("tool_result:{}", b["tool_use_id"].as_str().unwrap_or(""))
                }
                _ => b["text"].as_str().unwrap_or("").to_string(),
            })
            .collect::<Vec<_>>()
            .join("\n"),
        _ => String::new(),
    }
}

/// The scripted provider: answers by the marker in the last message.
fn respond(body: &Value, seen: &Mutex<Seen>) -> String {
    let model = body["model"].as_str().unwrap_or("").to_string();
    let has_tools = body["tools"].as_array().is_some_and(|t| !t.is_empty());
    if !has_tools {
        seen.lock().unwrap().title_models.push(model);
        return text_sse("ACP Test Title");
    }
    let last = last_message(body);
    let tools = body["tools"]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(|t| t["name"].as_str().map(str::to_string))
        .collect();
    {
        let mut seen = seen.lock().unwrap();
        seen.agent_models.push(model);
        seen.agent_requests
            .push((last.clone(), system_text(body), tools));
        seen.agent_messages.push(body["messages"].clone());
    }
    if last.contains("tool_result:toolu_edit") {
        text_sse("Edited.")
    } else if last.contains("tool_result:toolu_todo") {
        text_sse("Planned.")
    } else if last.contains("PROMPT-TODO") {
        tool_use_sse(
            "toolu_todo",
            "todo_write",
            r#"{"todos":[{"content":" Read ","status":"completed"},{"content":"Write","status":"in_progress"},{"content":"Skip","status":"abandoned"}]}"#,
        )
    } else if last.contains("PROMPT-EDIT") {
        tool_use_sse(
            "toolu_edit",
            "edit",
            r#"{"file_path":"a.txt","old_string":"world","new_string":"zed"}"#,
        )
    } else if last.contains("PROMPT-WAIT") {
        tool_use_sse(
            "toolu_sleep",
            "bash",
            r#"{"command":"sleep 30","description":"Wait"}"#,
        )
    } else if last.contains("PROMPT-AGAIN") {
        text_sse("Back.")
    } else if last.contains("PROMPT-RECALL") {
        text_sse("Remembered.")
    } else {
        text_sse("ok")
    }
}

/// A real engine service and a real `zdx acp` in a temp home, with the
/// mock provider; `editor` has an initialized session.
struct Harness {
    _dir: tempfile::TempDir,
    _server: MockServer,
    _engine: tokio::process::Child,
    child: tokio::process::Child,
    editor: Editor,
    session: String,
    config_options: Value,
    seen: Arc<Mutex<Seen>>,
    root: std::path::PathBuf,
    zdx_home: std::path::PathBuf,
    agent_log: std::path::PathBuf,
    home: std::path::PathBuf,
    bin: std::ffi::OsString,
    server_uri: String,
}

impl Harness {
    async fn start(bin: &std::ffi::OsStr) -> Self {
        Self::start_with(bin, "").await
    }

    /// Like [`Self::start`], with `extra` appended to the engine's config.
    #[allow(clippy::too_many_lines)]
    async fn start_with(bin: &std::ffi::OsStr, extra: &str) -> Self {
        let dir = tempdir().unwrap();
        let base = dir.path().canonicalize().unwrap();
        let (home, zdx_home, root) = (base.join("home"), base.join("zh"), base.join("project"));
        for path in [&home, &zdx_home, &root] {
            std::fs::create_dir_all(path).unwrap();
        }
        std::fs::write(
            zdx_home.join("config.toml"),
            format!(
                "model = \"{MOCK_MODEL}\"\ntitle_model = \"{MOCK_MODEL}\"\nbash_foreground_bound_secs = 0\n{extra}"
            ),
        )
        .unwrap();
        std::fs::write(root.join("a.txt"), "hello world\n").unwrap();

        let server = MockServer::start().await;
        let seen = Arc::new(Mutex::new(Seen::default()));
        let recorder = Arc::clone(&seen);
        Mock::given(method("POST"))
            .and(path("/v1/messages"))
            .respond_with(move |req: &Request| {
                let body: Value = req.body_json().unwrap_or(Value::Null);
                sse_response(&respond(&body, &recorder))
            })
            .mount(&server)
            .await;

        let env = |cmd: &mut tokio::process::Command| {
            harness_env(cmd, &home, &zdx_home, &server.uri(), bin, &root);
        };
        let log = zdx_home.join("engine.log");
        let mut engine = tokio::process::Command::new(env!("CARGO_BIN_EXE_zdx"));
        env(&mut engine);
        let engine = engine
            .args(["--root", root.to_str().unwrap(), "engine", "serve"])
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(std::fs::File::create(&log).unwrap())
            .spawn()
            .unwrap();
        let socket = zdx_home.join("run").join("engine.sock");
        let deadline = Instant::now() + Duration::from_secs(30);
        while !socket.exists() {
            assert!(
                Instant::now() < deadline,
                "engine never listened: {}",
                std::fs::read_to_string(&log).unwrap_or_default()
            );
            tokio::time::sleep(Duration::from_millis(100)).await;
        }

        let agent_log = zdx_home.join("acp.log");
        let (child, mut editor) =
            spawn_acp(&home, &zdx_home, &server.uri(), bin, &root, &agent_log);
        let id = editor
            .request(
                "initialize",
                json!({"protocolVersion": 1, "clientCapabilities": {}}),
            )
            .await;
        let (_, init) = editor.until(id).await;
        assert_eq!(init["result"]["protocolVersion"], 1, "{init}");
        assert_eq!(
            init["result"]["agentCapabilities"]["promptCapabilities"]["embeddedContext"], true,
            "{init}"
        );
        let id = editor
            .request("session/new", json!({"cwd": root, "mcpServers": []}))
            .await;
        let (_, created) = editor.until(id).await;
        let session = created["result"]["sessionId"]
            .as_str()
            .unwrap_or_else(|| panic!("{created}"))
            .to_string();
        let server_uri = server.uri();
        Self {
            _dir: dir,
            _server: server,
            _engine: engine,
            child,
            editor,
            session,
            config_options: created["result"]["configOptions"].clone(),
            seen,
            root,
            zdx_home,
            agent_log,
            home,
            bin: bin.to_os_string(),
            server_uri,
        }
    }

    /// Ends this `zdx acp` (stdin closed, as when the editor quits) and
    /// starts a new one on the same engine, initialized, with no session.
    async fn restart_acp(&mut self) {
        let (child, editor) = spawn_acp(
            &self.home,
            &self.zdx_home,
            &self.server_uri,
            &self.bin,
            &self.root,
            &self.agent_log,
        );
        let mut old_child = std::mem::replace(&mut self.child, child);
        drop(std::mem::replace(&mut self.editor, editor));
        let status = tokio::time::timeout(Duration::from_secs(20), old_child.wait())
            .await
            .expect("zdx acp did not exit after stdin closed")
            .unwrap();
        assert!(status.success());
        let id = self
            .editor
            .request(
                "initialize",
                json!({"protocolVersion": 1, "clientCapabilities": {}}),
            )
            .await;
        let (_, init) = self.editor.until(id).await;
        assert_eq!(
            init["result"]["agentCapabilities"]["loadSession"], true,
            "{init}"
        );
    }

    fn prompt(&self, text: &str) -> Value {
        json!({"sessionId": self.session, "prompt": [{"type": "text", "text": text}]})
    }

    /// Runs one prompt to its reply; returns the updates and the reply.
    async fn run(&mut self, text: &str) -> (Vec<Value>, Value) {
        let params = self.prompt(text);
        let id = self.editor.request("session/prompt", params).await;
        self.editor.until(id).await
    }

    async fn set_option(&mut self, config_id: &str, value: &str) -> Value {
        let params = json!({"sessionId": self.session, "configId": config_id, "value": value});
        let id = self
            .editor
            .request("session/set_config_option", params)
            .await;
        let (_, reply) = self.editor.until(id).await;
        reply
    }

    async fn finish(mut self) {
        drop(self.editor);
        let status = tokio::time::timeout(Duration::from_secs(20), self.child.wait())
            .await
            .expect("zdx acp did not exit after stdin closed")
            .unwrap();
        assert!(
            status.success(),
            "{}",
            std::fs::read_to_string(&self.agent_log).unwrap_or_default()
        );
    }
}

fn harness_env(
    cmd: &mut tokio::process::Command,
    home: &Path,
    zdx_home: &Path,
    server_uri: &str,
    bin: &std::ffi::OsStr,
    root: &Path,
) {
    cmd.env_clear()
        .env("PATH", "/usr/bin:/bin")
        .env("HOME", home)
        .env("ZDX_HOME", zdx_home)
        .env("ANTHROPIC_API_KEY", "test-api-key")
        .env("ANTHROPIC_BASE_URL", server_uri)
        .env("ZDX_GO", bin)
        .current_dir(root)
        .kill_on_drop(true);
}

/// A `zdx acp` child and its editor side, not yet initialized.
fn spawn_acp(
    home: &Path,
    zdx_home: &Path,
    server_uri: &str,
    bin: &std::ffi::OsStr,
    root: &Path,
    log: &Path,
) -> (tokio::process::Child, Editor) {
    let mut acp = tokio::process::Command::new(env!("CARGO_BIN_EXE_zdx"));
    harness_env(&mut acp, home, zdx_home, server_uri, bin, root);
    let mut child = acp
        .arg("acp")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(
            std::fs::OpenOptions::new()
                .create(true)
                .append(true)
                .open(log)
                .unwrap(),
        )
        .spawn()
        .unwrap();
    let editor = Editor {
        stdin: child.stdin.take().unwrap(),
        stdout: BufReader::new(child.stdout.take().unwrap()).lines(),
        next_id: 0,
    };
    (child, editor)
}

fn go_bin() -> Option<std::ffi::OsString> {
    let bin = std::env::var_os("ZDX_GO_TEST_BIN").filter(|bin| !bin.is_empty());
    if bin.is_none() {
        eprintln!("skipped: ZDX_GO_TEST_BIN not set");
    } else if std::net::TcpListener::bind("127.0.0.1:0").is_err() {
        eprintln!("skipped: cannot bind localhost");
        return None;
    }
    bin
}

/// Opt-in: with `ZDX_GO_TEST_BIN` naming a built `zdx-go`, a real `zdx acp`
/// runs chat turns in a real engine service. An edit changes the file on
/// disk and shows as a diff; `session/cancel` stops a running command and
/// answers `cancelled`; the next prompt in the same session works.
#[tokio::test]
async fn test_real_acp_agent_edits_cancels_and_continues() {
    let Some(bin) = go_bin() else { return };
    let mut h = Harness::start(&bin).await;
    edit_cancel_and_continue(&mut h).await;
    h.finish().await;
}

/// Opt-in: the same flow with `[engine] chat_turns = "child"`: each editor
/// turn runs in a child `zdx engine chat-turn` process, and the editor sees
/// the same edit, cancel, and next prompt.
#[tokio::test]
async fn test_real_acp_agent_in_child_turns_edits_cancels_and_continues() {
    let Some(bin) = go_bin() else { return };
    let mut h = Harness::start_with(&bin, "[engine]\nchat_turns = \"child\"\n").await;
    edit_cancel_and_continue(&mut h).await;
    let mut text = std::fs::read_to_string(h.zdx_home.join("engine.log")).unwrap_or_default();
    for entry in std::fs::read_dir(h.zdx_home.join("logs"))
        .into_iter()
        .flatten()
        .flatten()
    {
        text.push_str(&std::fs::read_to_string(entry.path()).unwrap_or_default());
    }
    assert_eq!(
        text.matches("Chat turn runs in a child process").count(),
        3,
        "{text}"
    );
    h.finish().await;
}

async fn edit_cancel_and_continue(h: &mut Harness) {
    // 1. An edit through the engine's own tool, on the file on disk.
    let (updates, done) = h.run("PROMPT-EDIT a.txt").await;
    assert_eq!(done["result"]["stopReason"], "end_turn", "{done}");
    assert_eq!(
        std::fs::read_to_string(h.root.join("a.txt")).unwrap(),
        "hello zed\n"
    );
    let diff = updates
        .iter()
        .find(|u| u["toolCallId"] == "toolu_edit" && u["status"] == "completed")
        .unwrap_or_else(|| panic!("no completed edit: {updates:?}"));
    assert_eq!(diff["content"][0]["type"], "diff", "{diff}");
    assert_eq!(
        diff["content"][0]["path"],
        json!(h.root.join("a.txt")),
        "{diff}"
    );
    assert_eq!(diff["content"][0]["newText"], "zed", "{diff}");
    assert!(
        updates
            .iter()
            .any(|u| u["sessionUpdate"] == "tool_call" && u["kind"] == "edit"),
        "{updates:?}"
    );
    assert_eq!(message_text(&updates), "Edited.");

    // 2. Cancel while a command runs.
    let params = h.prompt("PROMPT-WAIT");
    let id = h.editor.request("session/prompt", params).await;
    loop {
        let message = h.editor.read().await;
        let update = &message["params"]["update"];
        if update["toolCallId"] == "toolu_sleep" && update["status"] == "in_progress" {
            break;
        }
        assert_ne!(
            message["id"], id,
            "prompt ended before the command ran: {message}"
        );
    }
    let cancelled_at = Instant::now();
    let cancel =
        json!({"jsonrpc": "2.0", "method": "session/cancel", "params": {"sessionId": h.session}});
    h.editor.send(&cancel).await;
    let (_, done) = h.editor.until(id).await;
    assert_eq!(done["result"]["stopReason"], "cancelled", "{done}");
    assert!(
        cancelled_at.elapsed() < Duration::from_secs(20),
        "the command was not stopped"
    );

    // 3. The session goes on.
    let (updates, done) = h.run("PROMPT-AGAIN").await;
    assert_eq!(done["result"]["stopReason"], "end_turn", "{done}");
    assert_eq!(message_text(&updates), "Back.");
    assert_eq!(h.seen.lock().unwrap().agent_models.len(), 4);
}

fn option<'a>(options: &'a Value, id: &str) -> &'a Value {
    options
        .as_array()
        .and_then(|list| list.iter().find(|o| o["id"] == id))
        .unwrap_or_else(|| panic!("no {id} option in {options}"))
}

fn option_values(option: &Value) -> Vec<String> {
    option["options"]
        .as_array()
        .unwrap()
        .iter()
        .flat_map(|group| group["options"].as_array().unwrap().iter())
        .map(|v| v["value"].as_str().unwrap().to_string())
        .collect()
}

/// Opt-in: the model picker and the title, end to end. `session/new` shows
/// the root's models with the configured one current; a pick before the
/// first prompt is the model the provider gets for that turn; a pick later
/// applies from the next turn and is stored on the thread, not in the
/// config; the first prompt gives the thread its generated title, which
/// reaches the editor as `session_info_update` and is stored on the thread;
/// each turn ends with the context window as `usage_update`.
#[tokio::test]
#[allow(clippy::too_many_lines)]
async fn test_real_acp_agent_picks_models_and_titles_the_thread() {
    let Some(bin) = go_bin() else { return };
    let mut h = Harness::start(&bin).await;
    let model = option(&h.config_options, "model");
    assert_eq!(model["category"], "model", "{model}");
    assert_eq!(model["currentValue"], MOCK_MODEL, "{model}");
    let values = option_values(model);
    let haiku = "anthropic:claude-haiku-5-5";
    let opus = "anthropic:claude-opus-5-5";
    assert!(
        values.iter().any(|v| v == haiku) && values.iter().any(|v| v == opus),
        "{values:?}"
    );

    // A pick before the first prompt.
    let reply = h.set_option("model", haiku).await;
    let options = &reply["result"]["configOptions"];
    assert_eq!(option(options, "model")["currentValue"], haiku, "{reply}");
    let thread_file = h
        .zdx_home
        .join("threads")
        .join(format!("{}.jsonl", h.session));
    assert!(
        !thread_file.exists(),
        "a pick before the first prompt must not write the thread"
    );
    let (updates, done) = h.run("PROMPT-ONE").await;
    assert_eq!(done["result"]["stopReason"], "end_turn", "{done}");
    // The context window: the engine's latest usage against the picked
    // model's limit in the registry.
    let usage = updates
        .iter()
        .rfind(|u| u["sessionUpdate"] == "usage_update")
        .unwrap_or_else(|| panic!("no usage_update: {updates:?}"));
    assert_eq!(usage["size"], 1_000_000, "{usage}");
    assert!(usage["used"].as_u64().unwrap() > 0, "{usage}");
    assert!(usage.get("cost").is_none(), "{usage}");

    // The title, from the engine's title model, shown and stored.
    let early = updates
        .iter()
        .find(|u| u["sessionUpdate"] == "session_info_update")
        .and_then(|u| u["title"].as_str().map(str::to_string));
    let title = if let Some(title) = early {
        title
    } else {
        loop {
            let Ok(Ok(Some(line))) =
                tokio::time::timeout(Duration::from_secs(90), h.editor.stdout.next_line()).await
            else {
                panic!(
                    "no title update; agent log:\n{}",
                    std::fs::read_to_string(&h.agent_log).unwrap_or_default()
                );
            };
            let message: Value = serde_json::from_str(&line).unwrap();
            let update = &message["params"]["update"];
            if update["sessionUpdate"] == "session_info_update" {
                break update["title"].as_str().unwrap().to_string();
            }
        }
    };
    assert_eq!(title, "ACP Test Title");

    // A pick on the saved thread, with a thinking level.
    let reply = h.set_option("model", opus).await;
    let options = &reply["result"]["configOptions"];
    assert_eq!(option(options, "model")["currentValue"], opus, "{reply}");
    let thinking = option(options, "thinking");
    assert_eq!(thinking["category"], "thought_level", "{thinking}");
    let reply = h.set_option("thinking", "high").await;
    assert_eq!(
        option(&reply["result"]["configOptions"], "thinking")["currentValue"],
        "high",
        "{reply}"
    );
    let (_, done) = h.run("PROMPT-TWO").await;
    assert_eq!(done["result"]["stopReason"], "end_turn", "{done}");

    {
        let seen = h.seen.lock().unwrap();
        assert_eq!(
            seen.agent_models,
            ["claude-haiku-5-5", "claude-opus-5-5"],
            "the provider must get each turn's picked model"
        );
        assert_eq!(
            seen.title_models.len(),
            1,
            "one title, from the title model"
        );
    }

    let thread = std::fs::read_to_string(&thread_file).unwrap();
    assert!(
        thread.contains("ACP Test Title"),
        "title not stored: {thread}"
    );
    assert!(
        thread.contains("anthropic:claude-opus-5-5@high"),
        "selection not stored: {thread}"
    );
    let config = std::fs::read_to_string(h.zdx_home.join("config.toml")).unwrap();
    assert!(
        !config.contains("haiku") && !config.contains("opus"),
        "the global config must not change: {config}"
    );
    h.finish().await;
}

/// Opt-in: an ACP turn reaches the provider with the ACP instruction layer
/// (saved files, no `<followups>` markup), the project's `AGENTS.md`, and
/// the ordinary tools; a terminal chat turn on the same engine keeps the
/// chat layer.
#[tokio::test]
async fn test_real_acp_turns_get_the_acp_layer_and_chat_turns_keep_theirs() {
    let Some(bin) = go_bin() else { return };
    let mut h = Harness::start(&bin).await;
    std::fs::write(
        h.root.join("AGENTS.md"),
        "# Project rules\n\nPROJECT-RULE-MARKER: run the checks.\n",
    )
    .unwrap();
    let (_, done) = h.run("PROMPT-ACP").await;
    assert_eq!(done["result"]["stopReason"], "end_turn", "{done}");

    // A terminal chat turn, as the chat TUI submits it.
    let socket = h.zdx_home.join("run").join("engine.sock");
    let stream = tokio::net::UnixStream::connect(&socket).await.unwrap();
    let (read, mut write) = stream.into_split();
    let submit = json!({
        "op": "submit", "thread_id": "chat-layer-check", "root": h.root,
        "ordinary": true, "chat": true, "text": "PROMPT-CHAT", "follow": "turn",
    });
    write
        .write_all(format!("{submit}\n").as_bytes())
        .await
        .unwrap();
    let mut lines = BufReader::new(read).lines();
    loop {
        let line = tokio::time::timeout(Duration::from_mins(1), lines.next_line())
            .await
            .expect("no chat turn reply")
            .unwrap()
            .expect("the service closed the chat submit");
        assert!(!line.contains(r#""reply":"error""#), "{line}");
        if line.contains(r#""type":"turn_ended""#) {
            break;
        }
    }

    let requests = h.seen.lock().unwrap().agent_requests.clone();
    let find = |marker: &str| {
        requests
            .iter()
            .find(|(last, _, _)| last.contains(marker))
            .unwrap_or_else(|| panic!("no request for {marker}"))
            .clone()
    };
    let (_, acp, acp_tools) = find("PROMPT-ACP");
    assert!(acp.contains("Agent Client Protocol (ACP)"), "{acp}");
    assert!(acp.contains("files saved on disk"), "{acp}");
    assert!(
        acp.contains("PROJECT-RULE-MARKER"),
        "project instructions: {acp}"
    );
    assert!(
        !acp.contains("<followups>") && !acp.contains("ZDX terminal chat"),
        "the ACP turn must not get the terminal chat layer: {acp}"
    );
    for tool in ["bash", "edit", "read", "write"] {
        assert!(
            acp_tools.iter().any(|t| t.eq_ignore_ascii_case(tool)),
            "{tool} missing: {acp_tools:?}"
        );
    }
    let (_, chat, chat_tools) = find("PROMPT-CHAT");
    assert!(chat.contains("ZDX terminal chat"), "{chat}");
    assert!(chat.contains("<followups>"), "{chat}");
    assert!(!chat.contains("Agent Client Protocol"), "{chat}");
    assert_eq!(chat_tools, acp_tools, "both surfaces get the same tools");

    // Each turn runs as its surface (`kind` of the engine's turn log line).
    let logs: String = std::fs::read_dir(h.zdx_home.join("logs"))
        .unwrap()
        .flatten()
        .map(|entry| std::fs::read_to_string(entry.path()).unwrap_or_default())
        .collect();
    let started = |kind: &str| {
        logs.lines()
            .any(|l| l.contains("Turn started") && l.contains(&format!("kind=\"{kind}\"")))
    };
    assert!(started("acp") && started("chat"), "{logs}");
    h.finish().await;
}

/// Opt-in: Zed's embedded context reaches the provider through a real
/// engine. A whole-file mention of a file on disk becomes its path only:
/// neither the editor's copy nor the file's saved text is in the request.
/// A line selection with an unsaved line, a terminal selection, and Branch
/// Diff arrive as the editor's exact text (the root is no Git repository,
/// so the diff cannot come from Git), and a `resource_link` as its path.
#[tokio::test]
async fn test_real_acp_sends_editor_context_and_whole_files_as_paths() {
    let Some(bin) = go_bin() else { return };
    let mut h = Harness::start(&bin).await;
    std::fs::write(h.root.join("My Notes #1.md"), "SAVED-NOTES-BODY\n").unwrap();
    let file = |name: &str| {
        format!("file://{}/{name}", h.root.display())
            .replace(' ', "%20")
            .replace('#', "%23")
    };
    let a_txt = file("a.txt");
    let notes = file("My Notes #1.md");
    let selection = "hello UNSAVED-SELECTION-LINE";
    let diff = "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-DIFF-REMOVED-LINE\n+DIFF-ADDED-LINE\n";
    let params = json!({"sessionId": h.session, "prompt": [
        {"type": "text", "text": "PROMPT-CONTEXT "},
        {"type": "resource", "resource": {"uri": a_txt, "text": "EDITOR-BUFFER-COPY of a.txt"}},
        {"type": "text", "text": " "},
        {"type": "resource", "resource": {"uri": notes, "text": "EDITOR-OUTLINE-COPY"}},
        {"type": "resource", "resource": {"uri": format!("{a_txt}#L1:1"), "text": selection}},
        {"type": "resource", "resource": {"uri": "zed:///agent/terminal-selection?lines=1", "text": "TERMINAL-SELECTION-LINE"}},
        {"type": "resource", "resource": {"uri": "zed:///agent/git-diff?base=main", "text": diff}},
        {"type": "resource_link", "name": "a.txt", "uri": a_txt},
    ]});
    let id = h.editor.request("session/prompt", params).await;
    let (_, done) = h.editor.until(id).await;
    assert_eq!(done["result"]["stopReason"], "end_turn", "{done}");

    let messages = h.seen.lock().unwrap().agent_messages.clone();
    let sent = messages
        .iter()
        .map(messages_text)
        .find(|text| text.contains("PROMPT-CONTEXT"))
        .expect("no request carried the prompt");
    let root = h.root.display();
    for want in [
        format!("PROMPT-CONTEXT `{root}/a.txt` `{root}/My Notes #1.md`"),
        format!("<context ref=\"{root}/a.txt:1\">\n{selection}\n</context>"),
        "<context ref=\"zed:///agent/terminal-selection?lines=1\">\nTERMINAL-SELECTION-LINE\n</context>".to_string(),
        format!("<context ref=\"zed:///agent/git-diff?base=main\">\n{diff}\n</context>\n`{root}/a.txt`"),
    ] {
        assert!(sent.contains(&want), "missing {want:?} in {sent:?}");
    }
    for absent in [
        "EDITOR-BUFFER-COPY",
        "EDITOR-OUTLINE-COPY",
        "SAVED-NOTES-BODY",
        "hello world",
    ] {
        assert!(
            !sent.contains(absent),
            "{absent} reached the provider: {sent:?}"
        );
    }
    h.finish().await;
}

/// The text blocks of an Anthropic message list, joined.
fn messages_text(messages: &Value) -> String {
    messages
        .as_array()
        .into_iter()
        .flatten()
        .flat_map(|m| match &m["content"] {
            Value::String(text) => vec![text.clone()],
            Value::Array(blocks) => blocks
                .iter()
                .filter_map(|b| b["text"].as_str().map(str::to_string))
                .collect(),
            _ => Vec::new(),
        })
        .collect::<Vec<_>>()
        .join("\n")
}

/// Opt-in: a thread opened in one `zdx acp` is reopened with `session/load`
/// in a new `zdx acp` on the same engine. Its history is replayed once and
/// runs nothing, the title, model, and thinking level come back, the next
/// prompt continues the same thread with the earlier turn in the request,
/// and the stored root is unchanged. A wrong directory, a missing thread,
/// and a thread of another root are refused.
#[tokio::test]
#[allow(clippy::too_many_lines)]
async fn test_real_acp_agent_reopens_a_thread_after_a_restart() {
    let Some(bin) = go_bin() else { return };
    let mut h = Harness::start(&bin).await;
    let opus = "anthropic:claude-opus-5-5";
    h.set_option("model", opus).await;
    h.set_option("thinking", "high").await;
    let (_, done) = h.run("PROMPT-EDIT a.txt").await;
    assert_eq!(done["result"]["stopReason"], "end_turn", "{done}");
    assert_eq!(
        std::fs::read_to_string(h.root.join("a.txt")).unwrap(),
        "hello zed\n"
    );
    let thread_file = h
        .zdx_home
        .join("threads")
        .join(format!("{}.jsonl", h.session));
    let deadline = Instant::now() + Duration::from_mins(1);
    while !std::fs::read_to_string(&thread_file)
        .unwrap()
        .contains("ACP Test Title")
    {
        assert!(Instant::now() < deadline, "no title stored");
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    // Another project's thread on the same engine, as the chat TUI makes it.
    let elsewhere = h.root.parent().unwrap().join("elsewhere");
    std::fs::create_dir_all(&elsewhere).unwrap();
    let stream = tokio::net::UnixStream::connect(h.zdx_home.join("run").join("engine.sock"))
        .await
        .unwrap();
    let (read, mut write) = stream.into_split();
    let submit = json!({
        "op": "submit", "thread_id": "other-root-thread", "root": elsewhere,
        "ordinary": true, "chat": true, "text": "PROMPT-OTHER", "follow": "turn",
    });
    write
        .write_all(format!("{submit}\n").as_bytes())
        .await
        .unwrap();
    let mut lines = BufReader::new(read).lines();
    while let Some(line) = lines.next_line().await.unwrap() {
        if line.contains(r#""type":"turn_ended""#) {
            break;
        }
    }

    let threads_dir = h.zdx_home.join("threads");
    let thread_files = || {
        std::fs::read_dir(&threads_dir)
            .unwrap()
            .flatten()
            .filter(|e| e.path().extension().is_some_and(|x| x == "jsonl"))
            .count()
    };
    let files_before = thread_files();
    h.restart_acp().await;
    let requests_before = h.seen.lock().unwrap().agent_models.len();
    let meta_before = std::fs::read_to_string(&thread_file)
        .unwrap()
        .lines()
        .next()
        .unwrap()
        .to_string();

    // Refusals, before any history is shown.
    let session = h.session.clone();
    for (params, code) in [
        (
            json!({"sessionId": session, "cwd": elsewhere, "mcpServers": []}),
            -32602,
        ),
        (
            json!({"sessionId": "no-such-thread", "cwd": h.root, "mcpServers": []}),
            -32002,
        ),
        (
            json!({"sessionId": "other-root-thread", "cwd": h.root, "mcpServers": []}),
            -32602,
        ),
    ] {
        let id = h.editor.request("session/load", params.clone()).await;
        let (updates, reply) = h.editor.until(id).await;
        assert!(updates.is_empty(), "{params}: {updates:?}");
        assert_eq!(reply["error"]["code"], code, "{params}: {reply}");
    }

    let id = h
        .editor
        .request(
            "session/load",
            json!({"sessionId": session, "cwd": h.root, "mcpServers": []}),
        )
        .await;
    let (updates, loaded) = h.editor.until(id).await;
    let options = &loaded["result"]["configOptions"];
    assert_eq!(option(options, "model")["currentValue"], opus, "{loaded}");
    assert_eq!(
        option(options, "thinking")["currentValue"],
        "high",
        "{loaded}"
    );
    let kinds: Vec<&str> = updates
        .iter()
        .filter_map(|u| u["sessionUpdate"].as_str())
        .collect();
    assert_eq!(
        kinds.iter().filter(|k| **k == "user_message_chunk").count(),
        1,
        "history once: {kinds:?}"
    );
    let user: String = updates
        .iter()
        .filter(|u| u["sessionUpdate"] == "user_message_chunk")
        .filter_map(|u| u["content"]["text"].as_str())
        .collect();
    assert_eq!(user, "PROMPT-EDIT a.txt");
    let edit = updates
        .iter()
        .find(|u| u["sessionUpdate"] == "tool_call" && u["toolCallId"] == "toolu_edit")
        .unwrap_or_else(|| panic!("no edit in the replay: {updates:?}"));
    assert_eq!(edit["status"], "completed", "{edit}");
    assert_eq!(edit["content"][0]["type"], "diff", "{edit}");
    assert_eq!(message_text(&updates), "Edited.");
    assert!(
        updates
            .iter()
            .any(|u| u["sessionUpdate"] == "session_info_update" && u["title"] == "ACP Test Title"),
        "{updates:?}"
    );
    assert_eq!(
        h.seen.lock().unwrap().agent_models.len(),
        requests_before,
        "loading must not call the model"
    );
    assert_eq!(
        std::fs::read_to_string(h.root.join("a.txt")).unwrap(),
        "hello zed\n",
        "the replay must not run the edit again"
    );

    let (_, done) = h.run("PROMPT-RECALL").await;
    assert_eq!(done["result"]["stopReason"], "end_turn", "{done}");
    {
        let seen = h.seen.lock().unwrap();
        assert_eq!(seen.agent_models.last().unwrap(), "claude-opus-5-5");
        let sent = messages_text(seen.agent_messages.last().unwrap());
        assert!(
            sent.contains("PROMPT-EDIT a.txt")
                && sent.contains("Edited.")
                && sent.contains("PROMPT-RECALL"),
            "the next turn must carry the earlier one: {sent}"
        );
    }
    let thread = std::fs::read_to_string(&thread_file).unwrap();
    assert_eq!(
        thread.lines().next().unwrap(),
        meta_before,
        "meta unchanged"
    );
    assert!(thread.contains("Remembered."));
    assert_eq!(
        thread_files(),
        files_before,
        "reopening and continuing writes no other thread"
    );
    h.finish().await;
}

/// Opt-in: a real `todo_write` call reaches the editor as the ACP plan,
/// with the tool's validated list (labels trimmed, statuses mapped) and no
/// tool card; reopening the thread restores that plan once.
#[tokio::test]
async fn test_real_acp_agent_shows_todos_as_the_plan() {
    let Some(bin) = go_bin() else { return };
    let mut h = Harness::start(&bin).await;
    let (updates, done) = h.run("PROMPT-TODO").await;
    assert_eq!(done["result"]["stopReason"], "end_turn", "{done}");
    let expected = json!([
        {"content": "Read", "priority": "medium", "status": "completed"},
        {"content": "Write", "priority": "medium", "status": "in_progress"},
        {"content": "~~Skip~~ (abandoned)", "priority": "medium", "status": "completed"},
    ]);
    let plans: Vec<&Value> = updates
        .iter()
        .filter(|u| u["sessionUpdate"] == "plan")
        .collect();
    assert_eq!(plans.len(), 1, "{updates:?}");
    assert_eq!(plans[0]["entries"], expected);
    assert!(
        !updates.iter().any(|u| u["toolCallId"] == "toolu_todo"),
        "a successful todo_write shows no card: {updates:?}"
    );
    assert_eq!(message_text(&updates), "Planned.");

    h.restart_acp().await;
    let session = h.session.clone();
    let id = h
        .editor
        .request(
            "session/load",
            json!({"sessionId": session, "cwd": h.root, "mcpServers": []}),
        )
        .await;
    let (updates, loaded) = h.editor.until(id).await;
    assert!(loaded.get("result").is_some(), "{loaded}");
    let plans: Vec<&Value> = updates
        .iter()
        .filter(|u| u["sessionUpdate"] == "plan")
        .collect();
    assert_eq!(plans.len(), 1, "{updates:?}");
    assert_eq!(plans[0]["entries"], expected);
    h.finish().await;
}
