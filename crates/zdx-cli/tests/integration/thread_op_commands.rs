//! The command operations of `zdx engine thread-op` that a Go coordinator
//! relays (`reset_thread`, `set_chat_model`, `topic_start`, `btw_seed`,
//! `thread_root`): each reply is the one the engine service gives for the
//! same request on the same files.

use std::fs;
use std::io::{BufRead as _, BufReader, Write as _};
use std::os::unix::net::UnixStream;
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use tempfile::TempDir;

/// Only PATH and a temp home: nothing of the caller's environment (a
/// provider key) reaches the child. None of these operations calls a
/// provider.
fn isolated(command: &mut Command, home: &Path) {
    command
        .env_clear()
        .env("PATH", std::env::var_os("PATH").unwrap_or_default())
        .env("ZDX_HOME", home)
        .env("HOME", home);
}

fn thread_op(home: &Path, root: &Path, line: &Value) -> Value {
    let mut command = Command::new(env!("CARGO_BIN_EXE_zdx"));
    isolated(&mut command, home);
    let mut child = command
        .current_dir(root)
        .args(["--root", root.to_str().unwrap()])
        .args(["engine", "thread-op", "--protocol", "2"])
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();
    writeln!(child.stdin.take().unwrap(), "{line}").unwrap();
    let out = child.wait_with_output().unwrap();
    assert!(out.status.success(), "{out:?}");
    serde_json::from_slice(&out.stdout).unwrap()
}

struct Service(Child);

impl Drop for Service {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

fn start_service(home: &Path, root: &Path) -> Service {
    let mut command = Command::new(env!("CARGO_BIN_EXE_zdx"));
    isolated(&mut command, home);
    let child = command
        .current_dir(root)
        .args(["--root", root.to_str().unwrap()])
        .args(["engine", "serve"])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(fs::File::create(home.join("service.log")).unwrap())
        .spawn()
        .unwrap();
    let service = Service(child);
    let started = Instant::now();
    while UnixStream::connect(socket(home)).is_err() {
        assert!(
            started.elapsed() < Duration::from_secs(30),
            "service never listened: {}",
            fs::read_to_string(home.join("service.log")).unwrap_or_default()
        );
        std::thread::sleep(Duration::from_millis(50));
    }
    service
}

fn socket(home: &Path) -> std::path::PathBuf {
    home.join("run").join("engine.sock")
}

fn service_call(home: &Path, line: &Value) -> Value {
    let mut stream = UnixStream::connect(socket(home)).unwrap();
    writeln!(stream, "{line}").unwrap();
    let mut reply = String::new();
    BufReader::new(stream).read_line(&mut reply).unwrap();
    serde_json::from_str(&reply).unwrap()
}

fn write_thread(home: &Path, id: &str, meta: &Value) {
    let dir = home.join("threads");
    fs::create_dir_all(&dir).unwrap();
    let mut meta = meta.clone();
    meta["type"] = json!("meta");
    meta["schema_version"] = json!(1);
    meta["ts"] = json!("2026-01-01T00:00:00Z");
    let message = json!({"type":"message","role":"user","text":"synthetic question","ts":"2026-01-01T00:00:01Z"});
    fs::write(
        dir.join(format!("{id}.jsonl")),
        format!("{meta}\n{message}\n"),
    )
    .unwrap();
}

/// The same request lines to the engine service and to `thread-op`, on the
/// same home: identical replies for the read-only operations and refusals,
/// the same writes for `set_chat_model` and `reset_thread`.
#[allow(clippy::too_many_lines)] // one parity table checked end to end
#[test]
fn test_thread_op_answers_the_command_ops_as_the_service() {
    let home = TempDir::new().unwrap();
    let root = TempDir::new().unwrap();
    let home = home.path();
    let root = root.path();
    fs::write(
        home.join("config.toml"),
        "model = \"anthropic:claude-sonnet-5\"\n[[model_modes]]\nname = \"swift\"\n\
         description = \"synthetic fast tier\"\nprimary = \"anthropic:claude-haiku-5-5@low\"\n",
    )
    .unwrap();
    let source = "telegram--100-topic-31";
    write_thread(
        home,
        source,
        &json!({"root_path": root, "model_override": "mode:swift"}),
    );
    write_thread(home, "gone-mode", &json!({"model_override": "mode:gone"}));
    let _service = start_service(home, root);

    let same = |line: Value| {
        let from_service = service_call(home, &line);
        let from_runner = thread_op(home, root, &line);
        assert_eq!(from_runner, from_service, "{line}");
        from_service
    };

    let seed = same(json!({"op":"btw_seed","thread_id":source,"question":"why?"}));
    assert_eq!(seed["reply"], "text", "{seed}");
    let bad = same(json!({"op":"btw_seed","thread_id":"../escape","question":"why?"}));
    assert_eq!(bad["code"], "invalid", "{bad}");

    let start = same(json!({"op":"topic_start","root":root,"source_thread_id":source}));
    assert_eq!(start["reply"], "topic_start", "{start}");
    assert_eq!(start["selection"], "mode:swift", "{start}");
    let orchestrator = same(json!({"op":"topic_start","root":root,
        "source_thread_id":source,"profile":"orchestrator"}));
    assert_eq!(orchestrator["reply"], "topic_start", "{orchestrator}");
    let picked = same(json!({"op":"topic_start","root":root,
        "source_thread_id":"gone-mode","pick":"anthropic:claude-sonnet-5"}));
    assert_eq!(picked["reply"], "topic_start", "{picked}");
    for refused in [
        json!({"op":"topic_start","root":root,"source_thread_id":"gone-mode"}),
        json!({"op":"topic_start","root":root,"source_thread_id":source,"profile":"explorer"}),
        json!({"op":"topic_start","root":root,"source_thread_id":source,"pick":"mode:gone"}),
    ] {
        assert_eq!(same(refused.clone())["code"], "invalid", "{refused}");
    }

    let found = same(json!({"op":"thread_root","thread_id":source}));
    assert_eq!(found["reply"], "view", "{found}");
    assert_eq!(found["body"]["effective_id"], source, "{found}");
    assert!(found["body"]["root_path"].is_string(), "{found}");
    let active = same(json!({"op":"thread_root"}));
    assert_eq!(active["body"]["thread_id"], source, "{active}");
    let missing = same(json!({"op":"thread_root","thread_id":"no-such-thread"}));
    assert!(missing["body"]["root_path"].is_null(), "{missing}");
    let invalid = same(json!({"op":"thread_root","thread_id":"../escape"}));
    assert_eq!(invalid["code"], "invalid", "{invalid}");

    let undefined = same(json!({"op":"set_chat_model","root":root,"model":"mode:gone"}));
    assert_eq!(undefined["code"], "invalid", "{undefined}");
    assert!(!root.join(".zdx").exists());

    // Writes: each side on its own copy, then the results compared. The
    // `.zdx` directory makes the root a project, so the default goes to its
    // workspace config.
    fs::create_dir_all(root.join(".zdx")).unwrap();
    let config = root.join(".zdx").join("config.toml");
    let set = json!({"op":"set_chat_model","root":root,"model":"anthropic:claude-opus-5-5@high"});
    let from_runner = thread_op(home, root, &set);
    let written = fs::read_to_string(&config).unwrap();
    fs::remove_file(&config).unwrap();
    let from_service = service_call(home, &set);
    assert_eq!(from_runner, from_service);
    assert_eq!(from_runner["reply"], "chat_model", "{from_runner}");
    assert_eq!(fs::read_to_string(&config).unwrap(), written);
    assert!(written.contains("claude-opus-5-5"), "{written}");

    write_thread(home, "telegram-7", &json!({}));
    write_thread(home, "telegram-8", &json!({}));
    let from_runner = thread_op(
        home,
        root,
        &json!({"op":"reset_thread","thread_id":"telegram-7"}),
    );
    let from_service = service_call(home, &json!({"op":"reset_thread","thread_id":"telegram-8"}));
    assert_eq!(from_runner, from_service);
    assert_eq!(from_runner["reply"], "ok", "{from_runner}");
    for id in ["telegram-7", "telegram-8"] {
        assert!(
            !home.join("threads").join(format!("{id}.jsonl")).exists(),
            "{id}"
        );
    }
    assert!(
        home.join("threads")
            .join(format!("{source}.jsonl"))
            .exists()
    );
    same(json!({"op":"reset_thread","thread_id":"telegram-7"}));
    let invalid = same(json!({"op":"reset_thread","thread_id":"../escape"}));
    assert_eq!(invalid["code"], "invalid", "{invalid}");
}
