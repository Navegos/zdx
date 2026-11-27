//! `zdx views` and `zdx helper` (the monitor's local views and its Config
//! model picker) with a config layer whose read never returns: the layer is a
//! FIFO with no writer, as in `blocked_config.rs`. They load no caller config,
//! and a view of a root whose own config is blocked still answers, within a
//! bound, with every part that needs no config and the config parts marked
//! unavailable. `zdx views --local` also never waits on the engine socket.

#![cfg(unix)]

use std::ffi::CString;
use std::io::Write as _;
use std::os::unix::ffi::OsStrExt as _;
use std::os::unix::net::UnixListener;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Output, Stdio};
use std::time::{Duration, Instant};

use serde_json::Value;
use tempfile::{TempDir, tempdir};

/// Much longer than the 2 s config bound plus a healthy run, much shorter
/// than the stall (or the 30 s socket reply budget).
const LIMIT: Duration = Duration::from_secs(10);

struct Sandbox {
    _dir: TempDir,
    home: PathBuf,
    zdx_home: PathBuf,
    /// Its `.zdx/config.toml` is the FIFO; every command runs inside it.
    blocked: PathBuf,
    healthy: PathBuf,
}

fn sandbox() -> Sandbox {
    let dir = tempdir().unwrap();
    let base = dir.path().canonicalize().unwrap();
    let sb = Sandbox {
        home: base.join("home"),
        zdx_home: base.join("zh"),
        blocked: base.join("blocked"),
        healthy: base.join("healthy"),
        _dir: dir,
    };
    for path in [
        &sb.home,
        &sb.zdx_home,
        &sb.blocked.join(".zdx"),
        &sb.healthy,
    ] {
        std::fs::create_dir_all(path).unwrap();
    }
    let layer = CString::new(sb.blocked.join(".zdx/config.toml").as_os_str().as_bytes()).unwrap();
    // SAFETY: `layer` is a valid NUL-terminated path.
    assert_eq!(unsafe { libc::mkfifo(layer.as_ptr(), 0o600) }, 0, "mkfifo");
    sb
}

/// `zdx --root <root> <args> --file -` with `request` on stdin, run inside
/// the blocked folder with a temp home; the output when it exits within
/// `limit`, else `None` (after killing it).
fn run(sb: &Sandbox, root: &Path, args: &[&str], request: &str, limit: Duration) -> Option<Output> {
    let mut child = Command::new(env!("CARGO_BIN_EXE_zdx"))
        .env_clear()
        .env("PATH", "/usr/bin:/bin")
        .env("HOME", &sb.home)
        .env("ZDX_HOME", &sb.zdx_home)
        .current_dir(&sb.blocked)
        .args(["--root", root.to_str().unwrap()])
        .args(args)
        .args(["--file", "-"])
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    child
        .stdin
        .take()
        .unwrap()
        .write_all(request.as_bytes())
        .unwrap();
    let deadline = Instant::now() + limit;
    loop {
        if child.try_wait().unwrap().is_some() {
            return Some(child.wait_with_output().unwrap());
        }
        if Instant::now() >= deadline {
            let _ = child.kill();
            let _ = child.wait();
            return None;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
}

fn reply(sb: &Sandbox, root: &Path, args: &[&str], request: &str) -> Value {
    let output = run(sb, root, args, request, LIMIT)
        .unwrap_or_else(|| panic!("`zdx {args:?}` {request} must answer within {LIMIT:?}"));
    assert!(
        output.status.success(),
        "{request}: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    serde_json::from_slice(&output.stdout).unwrap()
}

/// A running engine service whose socket accepts and never answers: a live
/// stand-in PID in the engine PID file and a listener that never accepts.
struct StalledEngine {
    _listener: UnixListener,
    process: Child,
}

impl Drop for StalledEngine {
    fn drop(&mut self) {
        let _ = self.process.kill();
        let _ = self.process.wait();
    }
}

fn stalled_engine(sb: &Sandbox) -> StalledEngine {
    let run = sb.zdx_home.join("run");
    std::fs::create_dir_all(&run).unwrap();
    let listener = UnixListener::bind(run.join("engine.sock")).unwrap();
    let process = Command::new("/bin/sleep").arg("120").spawn().unwrap();
    std::fs::write(run.join("engine.pid"), process.id().to_string()).unwrap();
    StalledEngine {
        _listener: listener,
        process,
    }
}

/// The views that read no config (threads, transcripts, active runs)
/// answer even when the root they name is the blocked folder itself.
#[test]
fn test_config_free_views_answer_for_a_blocked_root() {
    let sb = sandbox();
    for args in [&["views"][..], &["views", "--local"]] {
        for request in [
            r#"{"op":"threads_list","kind":"all"}"#,
            r#"{"op":"active_agents"}"#,
            r#"{"op":"thread_view","thread_id":"missing-thread"}"#,
        ] {
            let reply = reply(&sb, &sb.blocked, args, request);
            assert_eq!(reply["reply"], "view", "{args:?} {request}: {reply}");
        }
    }
}

/// A view or picker that loads config loads the named root's, not the
/// caller's: from the blocked folder, a healthy root answers in full.
#[test]
fn test_root_config_views_and_picker_ignore_the_callers_config() {
    let sb = sandbox();
    let snapshot = reply(
        &sb,
        &sb.healthy,
        &["views", "--local"],
        r#"{"op":"monitor_snapshot"}"#,
    );
    assert!(
        snapshot["body"]["config"]["model"].is_string(),
        "{snapshot}"
    );
    assert!(snapshot["body"]["config_error"].is_null(), "{snapshot}");
    let usage = reply(
        &sb,
        &sb.healthy,
        &["views", "--local"],
        r#"{"op":"usage_report","days":7}"#,
    );
    assert!(usage["body"]["config_error"].is_null(), "{usage}");
    let workspaces = reply(
        &sb,
        &sb.healthy,
        &["views", "--local"],
        r#"{"op":"workspaces"}"#,
    );
    assert!(workspaces["body"]["global"].is_object(), "{workspaces}");

    let picker = serde_json::json!({
        "op": "catalog",
        "kind": "picker",
        "root": sb.healthy,
        "scope": "general",
    })
    .to_string();
    let reply = reply(&sb, &sb.healthy, &["helper"], &picker);
    assert_eq!(reply["reply"], "catalog", "{reply}");
    assert!(reply["body"]["models"].as_array().is_some(), "{reply}");
}

/// A dashboard view of a root whose own config is blocked answers within
/// the bound: background processes and usage totals come without it, the
/// config is null with the reason (never defaults), and the workspaces view,
/// which is all config, fails naming the read that did not return.
#[test]
fn test_dashboard_views_of_a_blocked_root_answer_with_config_unavailable() {
    let sb = sandbox();
    let snapshot = reply(
        &sb,
        &sb.blocked,
        &["views", "--local"],
        r#"{"op":"monitor_snapshot"}"#,
    );
    let body = &snapshot["body"];
    assert!(body["background_processes"].is_array(), "{snapshot}");
    assert!(body["services"].is_array(), "{snapshot}");
    assert!(body["config"].is_null(), "{snapshot}");
    let error = body["config_error"].as_str().unwrap_or_default();
    assert!(
        error.contains(sb.blocked.to_str().unwrap()) && error.contains("did not return"),
        "{snapshot}"
    );

    let usage = reply(
        &sb,
        &sb.blocked,
        &["views", "--local"],
        r#"{"op":"usage_report","days":7}"#,
    );
    assert!(usage["body"]["requests"].is_u64(), "{usage}");
    assert!(
        usage["body"]["config_error"]
            .as_str()
            .is_some_and(|e| e.contains("did not return")),
        "{usage}"
    );

    let output = run(
        &sb,
        &sb.blocked,
        &["views", "--local"],
        r#"{"op":"workspaces"}"#,
        LIMIT,
    )
    .expect("`workspaces` of a blocked root must fail within the bound");
    assert!(!output.status.success());
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        stderr.contains("Workspaces unavailable") && stderr.contains("did not return"),
        "{stderr}"
    );
}

/// The local model picker of a blocked root answers within the bound with
/// the reason as its config error and no models: never a guessed model, and
/// never through the engine socket (here a stalled one).
#[test]
fn test_local_picker_of_a_blocked_root_names_the_reason() {
    let sb = sandbox();
    let _engine = stalled_engine(&sb);
    let picker = serde_json::json!({
        "op": "catalog",
        "kind": "picker",
        "root": sb.blocked,
        "scope": "general",
    })
    .to_string();
    let started = Instant::now();
    let reply = reply(&sb, &sb.blocked, &["helper", "--local"], &picker);
    assert!(
        started.elapsed() < Duration::from_secs(6),
        "{:?}",
        started.elapsed()
    );
    let body = &reply["body"];
    assert!(
        body["config_error"]
            .as_str()
            .is_some_and(|e| e.contains("did not return")),
        "{reply}"
    );
    assert!(
        body["models"].as_array().is_none_or(Vec::is_empty),
        "{reply}"
    );
}

/// `zdx views --local` never waits on the engine socket: with a service
/// whose socket accepts and never answers, it still answers at once, while
/// plain `zdx views` forwards to that service and waits.
#[test]
fn test_local_views_do_not_wait_on_a_stalled_engine_socket() {
    let sb = sandbox();
    let _engine = stalled_engine(&sb);
    let request = r#"{"op":"active_agents"}"#;

    let started = Instant::now();
    let reply = reply(&sb, &sb.blocked, &["views", "--local"], request);
    assert_eq!(reply["reply"], "view", "{reply}");
    assert!(
        started.elapsed() < Duration::from_secs(5),
        "{:?}",
        started.elapsed()
    );

    let forwarded = run(
        &sb,
        &sb.blocked,
        &["views"],
        request,
        Duration::from_secs(3),
    );
    assert!(
        forwarded.is_none(),
        "plain `zdx views` must forward to the stalled service: {forwarded:?}"
    );
}

/// Guards the fixture: a command that loads the caller's config does stall
/// on the FIFO layer, so the tests above cannot pass on a layer never read.
#[test]
fn test_blocked_layer_stalls_a_command_that_loads_the_callers_config() {
    let sb = sandbox();
    let mut cmd = Command::new(env!("CARGO_BIN_EXE_zdx"));
    cmd.env_clear()
        .env("PATH", "/usr/bin:/bin")
        .env("HOME", &sb.home)
        .env("ZDX_HOME", &sb.zdx_home)
        .current_dir(&sb.blocked)
        .args(["bg", "list", "--json"])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null());
    let mut child = cmd.spawn().unwrap();
    std::thread::sleep(Duration::from_secs(2));
    let exited = child.try_wait().unwrap();
    let _ = child.kill();
    let _ = child.wait();
    assert!(
        exited.is_none(),
        "`zdx bg list` must block on the FIFO layer: {exited:?}"
    );
}
