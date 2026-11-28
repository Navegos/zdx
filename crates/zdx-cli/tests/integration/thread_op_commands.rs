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

    // `generate` refusals happen before any model call: the same codes.
    for (refused, code) in [
        (
            json!({"op":"generate","kind":"title","root":root,"text":"  "}),
            "invalid",
        ),
        (
            json!({"op":"generate","kind":"tldr","root":root,"thread_id":"no-such-thread"}),
            "not_found",
        ),
        (
            json!({"op":"generate","kind":"handoff","root":root,"thread_id":"../escape"}),
            "invalid",
        ),
        (
            json!({"op":"generate","kind":"prompt_builder","root":root,"text":""}),
            "invalid",
        ),
        (
            json!({"op":"generate","kind":"prompt_builder","root":root,"text":"x","thread_id":"../escape"}),
            "invalid",
        ),
    ] {
        assert_eq!(same(refused.clone())["code"], code, "{refused}");
    }

    // The artifact and monitor views, as the service builds them.
    let artifacts = same(json!({"op":"artifacts_list","thread_id":source}));
    assert_eq!(artifacts["reply"], "view", "{artifacts}");
    for refused in [
        json!({"op":"artifact_resolve","thread_id":source,"path":"/etc/hosts"}),
        json!({"op":"artifact_version","thread_id":source,"path":"nope.txt"}),
        json!({"op":"artifact_canonical","thread_id":source,"path":"../x.png"}),
        json!({"op":"artifacts_list","thread_id":"../escape"}),
    ] {
        assert_eq!(same(refused.clone())["reply"], "error", "{refused}");
    }
    let usage = same(json!({"op":"usage_report","days":30}));
    assert_eq!(usage["body"]["days"], 30, "{usage}");
    assert_eq!(
        same(json!({"op":"usage_report","days":0}))["code"],
        "invalid"
    );
    same(json!({"op":"workspaces"}));
    same(json!({"op":"active_agents"}));
    let snapshot = |reply: Value| {
        let mut keys: Vec<String> = reply["body"].as_object().unwrap().keys().cloned().collect();
        keys.sort();
        (
            reply["reply"].clone(),
            keys,
            reply["body"]["config"].clone(),
        )
    };
    let line = json!({"op":"monitor_snapshot"});
    assert_eq!(
        snapshot(thread_op(home, root, &line)),
        snapshot(service_call(home, &line))
    );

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

/// `coordinator_runner_ops` lists every engine-service operation thread-op
/// answers, without a model call or a write; a Go coordinator checks it at
/// start. Each listed operation is answered (never the "answers ... only"
/// refusal), and an operation it does not answer is refused.
#[allow(clippy::too_many_lines)] // one request per listed operation
#[test]
fn test_thread_op_lists_the_operations_it_answers() {
    let home = TempDir::new().unwrap();
    let root = TempDir::new().unwrap();
    let (home, root) = (home.path(), root.path());
    let reply = thread_op(home, root, &json!({"op":"coordinator_runner_ops"}));
    assert_eq!(reply["reply"], "runner_ops", "{reply}");
    let ops: Vec<&str> = reply["ops"]
        .as_array()
        .unwrap()
        .iter()
        .map(|op| op.as_str().unwrap())
        .collect();
    for op in [
        "generate",
        "reset_thread",
        "set_chat_model",
        "topic_start",
        "btw_seed",
        "thread_root",
        "catalog",
        "update_thread",
        "threads_list",
        "thread_view",
        "thread_trajectory",
        "thread_workers",
        "thread_context",
        "resolve_thread",
        "compose_user_text",
        "reply_parts",
        "prepare_image",
        "prepare_photo",
        "transcribe_audio",
        "record_delivery",
        "artifacts_list",
        "artifact_resolve",
        "artifact_version",
        "artifact_canonical",
        "monitor_snapshot",
        "active_agents",
        "workspaces",
        "usage_report",
        "coordinator_feedback_prepare",
        "coordinator_feedback_mark",
        "coordinator_open_ordinary_thread",
        "coordinator_last_user_message",
        "coordinator_service_config",
    ] {
        assert!(ops.contains(&op), "{op} is not listed: {ops:?}");
    }
    // Requests that parse and need no model, one per listed operation.
    let path = root.join("none.png");
    let requests = [
        json!({"op":"generate","kind":"title","root":root,"text":""}),
        json!({"op":"reset_thread","thread_id":"telegram-9"}),
        json!({"op":"set_chat_model","root":root,"model":"mode:gone"}),
        json!({"op":"topic_start","root":root,"source_thread_id":"none","profile":"x"}),
        json!({"op":"btw_seed","thread_id":"none","question":"q"}),
        json!({"op":"thread_root","thread_id":"none"}),
        json!({"op":"catalog","kind":"custom_commands","root":root}),
        json!({"op":"update_thread","thread_id":"../escape"}),
        json!({"op":"threads_list"}),
        json!({"op":"thread_view","thread_id":"none"}),
        json!({"op":"thread_trajectory","thread_id":"none"}),
        json!({"op":"thread_workers","thread_id":"none"}),
        json!({"op":"thread_context","thread_id":"none"}),
        json!({"op":"resolve_thread","chat_id":-1,"topic_id":2}),
        json!({"op":"compose_user_text","text":"hi"}),
        json!({"op":"reply_parts","final_text":"hi"}),
        json!({"op":"prepare_image","path":path}),
        json!({"op":"prepare_photo","path":path}),
        json!({"op":"record_delivery","thread_id":"none","record":{"id":"r","surface":"telegram","items":[]}}),
        json!({"op":"artifacts_list","thread_id":"none"}),
        json!({"op":"artifact_resolve","thread_id":"none","path":"x.txt"}),
        json!({"op":"artifact_version","thread_id":"none","path":"x.txt"}),
        json!({"op":"artifact_canonical","thread_id":"none","path":"x.png"}),
        json!({"op":"monitor_snapshot"}),
        json!({"op":"active_agents"}),
        json!({"op":"workspaces"}),
        json!({"op":"usage_report","days":0}),
        json!({"op":"coordinator_feedback_prepare","thread_id":"telegram-7","user_id":7,
            "root":root,"submission":"{not json"}),
        json!({"op":"coordinator_feedback_mark","thread_id":"telegram-7","submission_id":"s",
            "queued":true}),
        json!({"op":"coordinator_open_ordinary_thread","thread_id":"telegram-7","root":root,
            "model":"mode:gone"}),
        json!({"op":"coordinator_last_user_message","thread_id":"telegram-7"}),
        json!({"op":"coordinator_service_config","root":root}),
    ];
    let mut answered: Vec<&str> = vec!["transcribe_audio"];
    for request in &requests {
        let reply = thread_op(home, root, request);
        let message = reply["message"].as_str().unwrap_or_default();
        assert!(
            !message.contains("thread-op answers") && !message.contains("parse the request"),
            "{request}: {reply}"
        );
        answered.push(request["op"].as_str().unwrap());
    }
    answered.sort_unstable();
    let mut listed = ops.clone();
    listed.sort_unstable();
    assert_eq!(listed, answered, "every listed operation is exercised here");
    let refused = thread_op(home, root, &json!({"op":"no_such_view","thread_id":"none"}));
    assert_eq!(refused["code"], "invalid", "{refused}");
}
