//! Tests for what `zdx engine thread-op` takes from a Go coordinator's live
//! state: its workers for the thread views, and the service settings it
//! reads at start.

use std::io::Write as _;
use std::process::Stdio;

use tempfile::TempDir;

fn thread_op(home: &TempDir, root: &TempDir, line: &str) -> serde_json::Value {
    let mut child = std::process::Command::new(env!("CARGO_BIN_EXE_zdx"))
        .env_clear()
        .env("PATH", std::env::var_os("PATH").unwrap_or_default())
        .env("ZDX_HOME", home.path())
        .env("HOME", home.path())
        .args([
            "--root",
            root.path().to_str().unwrap(),
            "engine",
            "thread-op",
            "--protocol",
            "2",
        ])
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();
    writeln!(child.stdin.take().unwrap(), "{line}").unwrap();
    let out = child.wait_with_output().unwrap();
    assert!(out.status.success(), "{out:?}");
    serde_json::from_slice(&out.stdout).unwrap()
}

fn snapshot(worker: &str, owner: &str, status: &str, root: &TempDir) -> serde_json::Value {
    serde_json::json!({
        "thread_id": worker, "owner_thread_id": owner, "root": root.path(), "status": status,
        "queue_depth": 1, "queue": [], "latest_final_text": null, "last_error": null,
        "mirror_url": null, "current_tool": null, "current_tool_input": null,
        "seconds_since_last_activity": null, "turn_elapsed_seconds": null,
    })
}

/// The thread views take the coordinator's workers passed with the request
/// (`workers`), as the engine service takes its own manager's: the owner's
/// workers live with their status and queue, none of another owner's.
/// Without them, a view has no live workers.
#[test]
fn test_thread_views_use_the_coordinators_workers() {
    let home = TempDir::new().unwrap();
    let root = TempDir::new().unwrap();
    let workers = serde_json::json!([
        snapshot("worker-a", "orc-1", "running", &root),
        snapshot("worker-b", "orc-2", "completed", &root),
    ]);
    let line =
        serde_json::json!({"op": "thread_workers", "thread_id": "orc-1", "workers": workers});
    let reply = thread_op(&home, &root, &line.to_string());
    assert_eq!(reply["reply"], "view", "{reply}");
    let rows = reply["body"]["workers"].as_array().expect("workers");
    assert_eq!(rows.len(), 1, "{reply}");
    assert_eq!(rows[0]["thread_id"], "worker-a");
    assert_eq!(rows[0]["status"], "running");
    assert_eq!(rows[0]["live"], true);
    assert_eq!(rows[0]["queue_depth"], 1);

    let without = serde_json::json!({"op": "thread_workers", "thread_id": "orc-1"});
    let reply = thread_op(&home, &root, &without.to_string());
    assert_eq!(reply["body"]["workers"], serde_json::json!([]), "{reply}");
}

/// The settings a coordinator reads at start: `[workers] update_delivery`
/// of the root's config, `steer` unless it says `queue`.
#[test]
fn test_service_config_reads_update_delivery() {
    let home = TempDir::new().unwrap();
    let root = TempDir::new().unwrap();
    let line =
        serde_json::json!({"op": "coordinator_service_config", "root": root.path()}).to_string();
    assert_eq!(thread_op(&home, &root, &line)["update_delivery"], "steer");
    std::fs::write(
        home.path().join("config.toml"),
        "[workers]\nupdate_delivery = \"queue\"\n",
    )
    .unwrap();
    let reply = thread_op(&home, &root, &line);
    assert_eq!(
        (reply["reply"].as_str(), reply["update_delivery"].as_str()),
        (Some("service_config"), Some("queue")),
        "{reply}"
    );
}
