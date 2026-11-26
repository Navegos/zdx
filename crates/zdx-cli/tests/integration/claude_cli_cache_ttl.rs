//! Prompt-cache TTL by role: on the Claude subscription route (`claude-cli`),
//! orchestrator and worker threads ask for a one-hour cache; subagents
//! (nested ones too), jobs, ordinary threads, and the API-key route keep the
//! 5-minute default. The TTL a request asked for is recorded on its usage
//! event.

use std::fs;
use std::path::Path;
use std::process::Stdio;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use serde_json::{Value, json};
use tempfile::TempDir;
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, Request};

use crate::fixtures::{MOCK_MODEL, sse_response, text_sse};

const SUBSCRIPTION_MODEL: &str = "claude-cli:claude-sonnet-5";

fn can_bind_localhost() -> bool {
    std::net::TcpListener::bind("127.0.0.1:0").is_ok()
}

/// A home whose `claude-cli` account and base URL point at `provider`.
fn subscription_home(provider: &str) -> TempDir {
    let zdx_home = TempDir::new().unwrap();
    fs::write(
        zdx_home.path().join("config.toml"),
        format!("[providers.claude_cli]\nbase_url = \"{provider}\"\n"),
    )
    .unwrap();
    let oauth = json!({
        "claude-cli": {
            "type": "oauth",
            "refresh": "test-refresh",
            "access": "test-access",
            "expires": 4_102_444_800_000_u64,
        }
    });
    fs::write(zdx_home.path().join("oauth.json"), oauth.to_string()).unwrap();
    zdx_home
}

fn write_thread(zdx_home: &Path, id: &str, lineage: &Value) {
    let threads = zdx_home.join("threads");
    fs::create_dir_all(&threads).unwrap();
    let mut meta = json!({"type": "meta", "schema_version": 1, "ts": "2026-01-01T00:00:00Z"});
    for (key, value) in lineage.as_object().unwrap() {
        meta[key] = value.clone();
    }
    fs::write(threads.join(format!("{id}.jsonl")), format!("{meta}\n")).unwrap();
}

/// A mock Messages endpoint that records every request body it answers.
async fn capturing_provider() -> (MockServer, Arc<Mutex<Vec<Value>>>) {
    let mock_server = MockServer::start().await;
    let captured: Arc<Mutex<Vec<Value>>> = Arc::new(Mutex::new(Vec::new()));
    let captured_clone = Arc::clone(&captured);
    let body = text_sse("done");
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            captured_clone
                .lock()
                .unwrap()
                .push(req.body_json().unwrap_or(Value::Null));
            sse_response(&body)
        })
        .mount(&mock_server)
        .await;
    (mock_server, captured)
}

fn one_hour() -> Value {
    json!({"type": "ephemeral", "ttl": "1h"})
}

fn default_ttl() -> Value {
    json!({"type": "ephemeral"})
}

/// Every `cache_control` in a request.
fn cache_controls(request: &Value) -> Vec<Value> {
    let mut controls = Vec::new();
    let mut collect = |blocks: &Value| {
        for block in blocks.as_array().into_iter().flatten() {
            if let Some(control) = block.get("cache_control") {
                controls.push(control.clone());
            }
        }
    };
    collect(&request["system"]);
    for message in request["messages"].as_array().into_iter().flatten() {
        collect(&message["content"]);
    }
    controls
}

/// Asserts that every usage line in a thread file records `expected` as its
/// `cache_ttl_secs` (`Null`: the field is absent).
fn assert_recorded_ttl(zdx_home: &Path, thread: &str, expected: &Value) {
    let ttls: Vec<Value> =
        fs::read_to_string(zdx_home.join("threads").join(format!("{thread}.jsonl")))
            .unwrap()
            .lines()
            .map(|line| serde_json::from_str::<Value>(line).unwrap())
            .filter(|event| event["type"] == "usage")
            .map(|event| event["cache_ttl_secs"].clone())
            .collect();
    assert!(!ttls.is_empty(), "{thread}: no usage recorded");
    assert!(ttls.iter().all(|ttl| ttl == expected), "{thread}: {ttls:?}");
}

/// Runs one `exec` turn on `thread` with `model` and returns the request.
fn exec_request(
    zdx_home: &Path,
    root: &Path,
    provider: &str,
    captured: &Mutex<Vec<Value>>,
    thread: &str,
    model: &str,
) -> Value {
    captured.lock().unwrap().clear();
    crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", zdx_home)
        .env("ANTHROPIC_API_KEY", "test-api-key")
        .env("ANTHROPIC_BASE_URL", provider)
        .current_dir(root)
        .args(["--root", root.to_str().unwrap(), "--thread", thread])
        .args(["exec", "-m", model, "-p", "ping"])
        .assert()
        .success();
    let requests = captured.lock().unwrap();
    assert_eq!(requests.len(), 1, "{thread}: one model request");
    requests[0].clone()
}

#[tokio::test]
async fn test_subscription_cache_ttl_follows_the_thread_role() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let (mock_server, captured) = capturing_provider().await;
    let zdx_home = subscription_home(&mock_server.uri());
    let home = zdx_home.path();
    let root = TempDir::new().unwrap();
    write_thread(
        home,
        "worker-1",
        &json!({"parent_thread_id": "orchestrator-1"}),
    );
    write_thread(
        home,
        "nested-subagent",
        &json!({"origin_kind": "subagent", "parent_thread_id": "worker-1", "subagent_name": "explorer"}),
    );
    write_thread(
        home,
        "orchestrator-named-subagent",
        &json!({"origin_kind": "subagent", "parent_thread_id": "worker-1", "subagent_name": "orchestrator"}),
    );
    write_thread(
        home,
        "helper",
        &json!({"origin_kind": "helper:title", "parent_thread_id": "worker-1"}),
    );
    write_thread(home, "job-thread", &json!({}));
    write_thread(
        home,
        "api-key-worker",
        &json!({"parent_thread_id": "orchestrator-1"}),
    );

    let run = |thread: &str, model: &str| {
        exec_request(
            home,
            root.path(),
            &mock_server.uri(),
            &captured,
            thread,
            model,
        )
    };

    let worker = cache_controls(&run("worker-1", SUBSCRIPTION_MODEL));
    assert_eq!(worker.len(), 3, "{worker:?}");
    assert!(worker.iter().all(|c| *c == one_hour()), "{worker:?}");
    assert_recorded_ttl(home, "worker-1", &json!(3_600));

    for thread in [
        "nested-subagent",
        "orchestrator-named-subagent",
        "helper",
        "job-thread",
    ] {
        let controls = cache_controls(&run(thread, SUBSCRIPTION_MODEL));
        assert!(!controls.is_empty(), "{thread}");
        assert!(
            controls.iter().all(|c| *c == default_ttl()),
            "{thread}: {controls:?}"
        );
        assert_recorded_ttl(home, thread, &Value::Null);
    }

    // The API-key route keeps the default, even on a worker thread.
    let api_key = cache_controls(&run("api-key-worker", MOCK_MODEL));
    assert!(!api_key.is_empty());
    assert!(api_key.iter().all(|c| *c == default_ttl()), "{api_key:?}");
    assert_recorded_ttl(home, "api-key-worker", &Value::Null);
}

/// An orchestrator turn runs in the engine service and asks for one hour.
#[tokio::test]
async fn test_subscription_orchestrator_turn_asks_for_one_hour() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let (mock_server, captured) = capturing_provider().await;
    let zdx_home = subscription_home(&mock_server.uri());
    let root = TempDir::new().unwrap();

    let log = zdx_home.path().join("service.log");
    let mut service = tokio::process::Command::new(env!("CARGO_BIN_EXE_zdx"))
        .env("ZDX_HOME", zdx_home.path())
        .current_dir(root.path())
        .args(["--root", root.path().to_str().unwrap()])
        .args(["engine", "serve"])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(fs::File::create(&log).unwrap())
        .kill_on_drop(true)
        .spawn()
        .expect("spawn zdx engine serve");
    let socket = zdx_home.path().join("run").join("engine.sock");
    let mut waited = Duration::ZERO;
    while !socket.exists() {
        assert!(
            waited < Duration::from_secs(30),
            "service never listened: {}",
            fs::read_to_string(&log).unwrap_or_default()
        );
        tokio::time::sleep(Duration::from_millis(100)).await;
        waited += Duration::from_millis(100);
    }

    crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", zdx_home.path())
        .args(["--root", root.path().to_str().unwrap()])
        .args(["engine", "send", "--thread", "orchestrator-1"])
        .args(["--model", SUBSCRIPTION_MODEL, "-p", "triage this", "--wait"])
        .timeout(Duration::from_mins(1))
        .assert()
        .success();
    let _ = service.kill().await;

    let requests = captured.lock().unwrap().clone();
    assert!(
        !requests.is_empty(),
        "{}",
        fs::read_to_string(&log).unwrap_or_default()
    );
    for request in &requests {
        let controls = cache_controls(request);
        assert!(!controls.is_empty());
        assert!(controls.iter().all(|c| *c == one_hour()), "{controls:?}");
    }
    assert_recorded_ttl(zdx_home.path(), "orchestrator-1", &json!(3_600));
}
