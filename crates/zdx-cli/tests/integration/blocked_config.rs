//! A workspace config layer whose read never returns must not block
//! `zdx monitor`, `zdx service` (which execs the Go lifecycle before any
//! config loads), or the job listing and history behind its Jobs tab,
//! started from inside that workspace with no engine service. The layer is a FIFO with no writer:
//! opening it for reading blocks, as a stalled filesystem read does.

#![cfg(unix)]

use std::ffi::CString;
use std::os::unix::ffi::OsStrExt as _;
use std::os::unix::fs::PermissionsExt as _;
use std::path::{Path, PathBuf};
use std::process::{Command, Output, Stdio};
use std::time::{Duration, Instant};

use serde_json::Value;
use tempfile::{TempDir, tempdir};

/// Much longer than a healthy run of either command, much shorter than the
/// stall.
const LIMIT: Duration = Duration::from_secs(10);

struct Sandbox {
    _dir: TempDir,
    base: PathBuf,
    home: PathBuf,
    zdx_home: PathBuf,
    project: PathBuf,
}

fn sandbox() -> Sandbox {
    let dir = tempdir().unwrap();
    let base = dir.path().canonicalize().unwrap();
    let home = base.join("home");
    let zdx_home = base.join("zdx-home");
    let project = base.join("project");
    for path in [&home, &zdx_home, &project.join(".zdx")] {
        std::fs::create_dir_all(path).unwrap();
    }
    let layer = CString::new(project.join(".zdx/config.toml").as_os_str().as_bytes()).unwrap();
    // SAFETY: `layer` is a valid NUL-terminated path.
    assert_eq!(unsafe { libc::mkfifo(layer.as_ptr(), 0o600) }, 0, "mkfifo");
    Sandbox {
        _dir: dir,
        base,
        home,
        zdx_home,
        project,
    }
}

/// `zdx --root <project> <args>` run inside the project, with a temp home,
/// no engine service, and a minimal PATH.
fn zdx(sb: &Sandbox, args: &[&str]) -> Command {
    let mut cmd = Command::new(env!("CARGO_BIN_EXE_zdx"));
    cmd.env_clear()
        .env("PATH", "/usr/bin:/bin")
        .env("HOME", &sb.home)
        .env("ZDX_HOME", &sb.zdx_home)
        .current_dir(&sb.project)
        .args(["--root", sb.project.to_str().unwrap()])
        .args(args)
        .stdin(Stdio::null());
    cmd
}

/// The output when the command exits within `limit`; `None` (after killing
/// it) when it does not.
fn run_within(mut cmd: Command, limit: Duration) -> Option<Output> {
    let mut child = cmd
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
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

fn script(path: &Path, body: &str) {
    std::fs::write(path, format!("#!/bin/sh\n{body}\n")).unwrap();
    std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o755)).unwrap();
}

/// Guards the fixture: a command that loads the merged config does stall
/// on the FIFO layer. Without this, the tests below could pass on a layer
/// that is never read.
#[test]
fn test_blocked_layer_stalls_a_command_that_loads_config() {
    let sb = sandbox();
    let output = run_within(zdx(&sb, &["bg", "list", "--json"]), Duration::from_secs(2));
    assert!(
        output.is_none(),
        "`zdx bg list` must block on the FIFO config layer: {output:?}"
    );
}

#[test]
fn test_monitor_starts_with_a_blocked_workspace_config_and_no_engine() {
    let sb = sandbox();
    let monitor = sb.home.join("fake-monitor");
    let out = sb.base.join("monitor.out");
    script(
        &monitor,
        &format!(
            r#"{{ for a in "$@"; do echo "arg=$a"; done; echo END; }} > '{}'"#,
            out.display()
        ),
    );

    let mut cmd = zdx(&sb, &["monitor"]);
    cmd.env("ZDX_GO", &monitor);
    let output = run_within(cmd, LIMIT)
        .expect("`zdx monitor` must start the monitor without reading the blocked layer");
    assert!(
        output.status.success(),
        "stderr: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    let text = std::fs::read_to_string(&out).unwrap();
    let args: Vec<&str> = text
        .lines()
        .filter_map(|line| line.strip_prefix("arg="))
        .collect();
    assert_eq!(
        args,
        ["monitor", "--root", sb.project.to_str().unwrap()],
        "{text}"
    );
    assert!(!sb.zdx_home.join("run/engine.sock").exists());
}

/// `zdx service status --json` on the `zdx-go` of `ZDX_GO_TEST_BIN`, else
/// on a fake one that prints every service stopped: what is checked is that
/// `zdx` starts it without reading the blocked layer.
fn service_status(sb: &Sandbox, mut cmd: Command) -> Command {
    let program = if let Some(bin) =
        std::env::var_os("ZDX_GO_TEST_BIN").filter(|bin| !bin.is_empty())
    {
        PathBuf::from(bin)
    } else {
        let fake = sb.home.join("fake-zdx-go");
        script(
            &fake,
            r#"[ "$1 $4 $5" = "service status --json" ] || exit 3
echo '{"services":[{"service":"bot","status":"stopped","installed":false},{"service":"scheduler","status":"stopped","installed":false},{"service":"engine","status":"stopped","installed":false}]}'"#,
        );
        fake
    };
    cmd.env("ZDX_GO", program);
    cmd
}

#[test]
fn test_service_status_answers_with_a_blocked_workspace_config() {
    let sb = sandbox();
    assert_service_status_answers(service_status(
        &sb,
        zdx(&sb, &["service", "status", "--json"]),
    ));
}

/// Under the home directory every ancestor's layer is read, so a child
/// folder of the blocked workspace reaches the same FIFO.
#[test]
fn test_monitor_and_service_status_answer_from_a_child_folder_under_home() {
    let sb = sandbox();
    let child = sb.project.join("child");
    std::fs::create_dir_all(&child).unwrap();
    let in_child = |args: &[&str]| {
        let mut cmd = zdx(&sb, args);
        cmd.env("HOME", &sb.base).current_dir(&child);
        cmd
    };
    assert!(
        run_within(in_child(&["bg", "list", "--json"]), Duration::from_secs(2)).is_none(),
        "the child folder must reach the blocked layer"
    );

    assert_service_status_answers(service_status(
        &sb,
        in_child(&["service", "status", "--json"]),
    ));

    let monitor = sb.home.join("fake-monitor");
    script(&monitor, "exit 0");
    let mut cmd = in_child(&["monitor"]);
    cmd.env("ZDX_GO", &monitor);
    let output = run_within(cmd, LIMIT).expect("`zdx monitor` must start from the child folder");
    assert!(
        output.status.success(),
        "stderr: {}",
        String::from_utf8_lossy(&output.stderr)
    );
}

fn assert_service_status_answers(cmd: Command) {
    let output = run_within(cmd, LIMIT)
        .expect("`zdx service status --json` must not read the blocked layer");
    assert!(
        output.status.success(),
        "stderr: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    let parsed: Value = serde_json::from_slice(&output.stdout).unwrap();
    let services = parsed["services"].as_array().expect("services array");
    let names: Vec<&str> = services
        .iter()
        .filter_map(|s| s["service"].as_str())
        .collect();
    assert_eq!(names, ["bot", "scheduler", "engine"]);
    for service in services {
        assert_eq!(service["status"], "stopped", "{service}");
        assert_eq!(service["installed"], false, "{service}");
    }
}

/// A scheduler that reports its context: a live stand-in process whose PID
/// is in the scheduler PID file and context record. Killed on drop.
struct FakeScheduler(std::process::Child);

impl Drop for FakeScheduler {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

fn fake_scheduler(sb: &Sandbox, root: &Path, config_dir: &Path) -> FakeScheduler {
    let child = Command::new("/bin/sleep").arg("120").spawn().unwrap();
    let run = sb.zdx_home.join("run");
    std::fs::create_dir_all(&run).unwrap();
    std::fs::write(run.join("scheduler.pid"), child.id().to_string()).unwrap();
    let record = serde_json::json!({
        "pid": child.id(),
        "root": root,
        "config_dir": config_dir,
        "started_at": "2026-01-01T00:00:00Z",
    });
    std::fs::write(run.join("scheduler.context.json"), record.to_string()).unwrap();
    FakeScheduler(child)
}

/// A healthy folder with its own config layer, and one daily job.
fn healthy_scheduler_root(sb: &Sandbox) -> PathBuf {
    let healthy = sb.base.join("scheduler-root");
    std::fs::create_dir_all(healthy.join(".zdx")).unwrap();
    std::fs::write(healthy.join(".zdx/config.toml"), "").unwrap();
    let jobs = sb.zdx_home.join("jobs");
    std::fs::create_dir_all(&jobs).unwrap();
    std::fs::write(
        jobs.join("daily.md"),
        format!(
            "---\nschedule: \"0 8 * * *\"\nmodel: \"{}\"\n---\nReport.\n",
            crate::fixtures::MOCK_MODEL
        ),
    )
    .unwrap();
    healthy
}

const DAILY: &str =
    r#"{"jobs":[{"job":"daily","model":"anthropic:claude-sonnet-5","subagent":null,"root":null}]}"#;

/// `zdx jobs resolve --scheduler` (what `zdx jobs list --scheduler` runs)
/// with the jobs on stdin, from `dir`.
fn resolve_scheduler_from(sb: &Sandbox, dir: &Path) -> Command {
    let mut cmd = zdx(sb, &["jobs", "resolve", "--scheduler"]);
    cmd.current_dir(dir);
    cmd
}

fn run_with_stdin(mut cmd: Command, stdin: &str, limit: Duration) -> Option<Output> {
    use std::io::Write as _;
    let mut child = cmd
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    child
        .stdin
        .take()
        .unwrap()
        .write_all(stdin.as_bytes())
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

/// From a blocked working directory, the scheduler's settings resolve
/// against the scheduler's own healthy root, exactly as from a healthy one.
#[test]
fn test_scheduler_resolve_ignores_a_blocked_caller_config() {
    let sb = sandbox();
    let healthy = healthy_scheduler_root(&sb);
    let _scheduler = fake_scheduler(&sb, &healthy, &healthy);

    let from = |dir: &Path| {
        let output = run_with_stdin(resolve_scheduler_from(&sb, dir), DAILY, LIMIT)
            .unwrap_or_else(|| panic!("resolve from {} must answer", dir.display()));
        assert!(
            output.status.success(),
            "stderr: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        serde_json::from_slice::<Value>(&output.stdout).unwrap()
    };
    let blocked = from(&sb.project);
    let reference = from(&healthy);
    assert_eq!(
        blocked, reference,
        "a blocked caller must not change the answer"
    );
    assert_eq!(blocked["scheduler"]["status"], "available", "{blocked}");
    assert_eq!(
        blocked["scheduler"]["context"]["source"], "running",
        "{blocked}"
    );
    assert_eq!(
        blocked["results"][0]["settings"]["root"]["path"],
        healthy.to_str().unwrap(),
        "{blocked}"
    );

    let history = run_within(zdx(&sb, &["jobs", "history", "daily", "--json"]), LIMIT)
        .expect("`zdx jobs history` must not read the blocked layer");
    assert!(history.status.success(), "{history:?}");
}

/// The scheduler's own root is blocked: its settings cannot resolve, and
/// the Rust resolver still waits on that read. The jobs program bounds it
/// (`apps/shared/jobs/cli`); this pins what it is bounding.
#[test]
fn test_scheduler_resolve_blocks_on_a_blocked_scheduler_root() {
    let sb = sandbox();
    let healthy = healthy_scheduler_root(&sb);
    let _scheduler = fake_scheduler(&sb, &healthy, &sb.project);
    assert!(
        run_with_stdin(
            resolve_scheduler_from(&sb, &healthy),
            DAILY,
            Duration::from_secs(2)
        )
        .is_none(),
        "the scheduler's blocked config layer must stall the Rust resolver"
    );
}

/// `zdx jobs list --scheduler --json` reaches the jobs program from a
/// blocked working directory.
#[test]
fn test_jobs_list_starts_the_jobs_program_from_a_blocked_folder() {
    let sb = sandbox();
    let program = sb.home.join("fake-jobs");
    let out = sb.base.join("jobs.out");
    script(&program, &format!(r#"echo "$@" > '{}'"#, out.display()));
    let mut cmd = zdx(&sb, &["jobs", "list", "--scheduler", "--json", "--observe"]);
    cmd.env("ZDX_GO", &program);
    let output = run_within(cmd, LIMIT).expect("`zdx jobs list` must start the jobs program");
    assert!(output.status.success(), "{output:?}");
    let args = std::fs::read_to_string(&out).unwrap();
    assert_eq!(
        args.trim(),
        format!(
            "jobs --root {} list --json --scheduler --observe",
            sb.project.display()
        )
    );
}

/// The scheduler lookup with `--observe` reports a stale scheduler PID file
/// as not running and leaves it; without it, the same answer, and the file
/// is cleaned up as before. `--observe` needs `--scheduler`.
#[test]
fn test_scheduler_resolve_observe_leaves_a_stale_pid_file() {
    let sb = sandbox();
    let dead = Command::new("/usr/bin/true").spawn().unwrap();
    let stale = dead.id().to_string();
    let mut dead = dead;
    dead.wait().unwrap();
    let pid_file = sb.zdx_home.join("run/scheduler.pid");
    std::fs::create_dir_all(pid_file.parent().unwrap()).unwrap();
    std::fs::write(&pid_file, &stale).unwrap();
    let home = sb.base.clone();
    let resolve = |extra: &[&str]| {
        let mut args = vec!["jobs", "resolve", "--scheduler"];
        args.extend_from_slice(extra);
        let mut cmd = zdx(&sb, &args);
        cmd.current_dir(&home);
        let output = run_with_stdin(cmd, r#"{"jobs":[]}"#, LIMIT).expect("resolve must answer");
        assert!(output.status.success(), "{output:?}");
        serde_json::from_slice::<Value>(&output.stdout).unwrap()
    };

    let observed = resolve(&["--observe"]);
    assert_eq!(
        std::fs::read_to_string(&pid_file).unwrap(),
        stale,
        "--observe must leave the stale PID file"
    );
    assert_eq!(observed["scheduler"]["status"], "unavailable", "{observed}");
    assert_eq!(
        observed["scheduler"]["reason"],
        "scheduler is not running and no scheduler service is installed",
        "{observed}"
    );

    let ordinary = resolve(&[]);
    assert_eq!(ordinary, observed);
    assert!(!pid_file.exists(), "the ordinary lookup still cleans up");

    for args in [
        &["jobs", "resolve", "--observe"][..],
        &["jobs", "resolve", "--scheduler", "--prepare", "--observe"],
        &["jobs", "list", "--observe"],
    ] {
        let output = run_within(zdx(&sb, args), LIMIT).unwrap();
        assert_eq!(output.status.code(), Some(2), "{args:?}: {output:?}");
    }
}

/// Opt-in, with `ZDX_GO_TEST_BIN` naming a built `zdx-go`: the full
/// `zdx jobs list --scheduler --json` the monitor runs, from a blocked
/// folder. With a healthy scheduler root the answer equals the one from a
/// healthy folder; with a blocked scheduler root the job list still comes
/// from the job files, the scheduler is unavailable, and nothing resolves.
#[test]
fn test_real_jobs_list_with_blocked_config() {
    let Some(bin) = std::env::var_os("ZDX_GO_TEST_BIN").filter(|bin| !bin.is_empty()) else {
        eprintln!("skipped: ZDX_GO_TEST_BIN not set");
        return;
    };
    let sb = sandbox();
    let healthy = healthy_scheduler_root(&sb);
    let list_from = |dir: &Path, limit: Duration| {
        let mut cmd = zdx(&sb, &["jobs", "list", "--scheduler", "--json"]);
        cmd.env("ZDX_GO", &bin).current_dir(dir);
        let output = run_within(cmd, limit)
            .unwrap_or_else(|| panic!("list from {} must answer", dir.display()));
        assert!(output.status.success(), "{output:?}");
        serde_json::from_slice::<Value>(&output.stdout).unwrap()
    };

    {
        let _scheduler = fake_scheduler(&sb, &healthy, &healthy);
        let blocked = list_from(&sb.project, LIMIT);
        let reference = list_from(&healthy, LIMIT);
        let strip = |mut v: Value| {
            v["jobs"][0]["next_run_at"] = Value::Null;
            v
        };
        assert_eq!(strip(blocked.clone()), strip(reference));
        assert_eq!(blocked["scheduler"]["status"], "available", "{blocked}");
        assert!(blocked["jobs"][0]["settings"].is_object(), "{blocked}");
        assert_no_leftovers(&sb);
    }

    let _scheduler = fake_scheduler(&sb, &healthy, &sb.project);
    // Three refreshes in a row: each answers in bounded time and leaves no
    // lookup child behind, so none piles up.
    for _ in 0..3 {
        let start = Instant::now();
        let stalled = list_from(&sb.project, Duration::from_secs(15));
        assert!(
            start.elapsed() < Duration::from_secs(9),
            "{:?}",
            start.elapsed()
        );
        assert_eq!(stalled["scheduler"]["status"], "unavailable", "{stalled}");
        assert!(
            stalled["scheduler"]["reason"]
                .as_str()
                .unwrap()
                .contains("did not answer within"),
            "{stalled}"
        );
        let job = &stalled["jobs"][0];
        assert_eq!(job["name"], "daily", "{stalled}");
        assert_eq!(job["status"], "scheduled", "{stalled}");
        assert!(job["next_run_at"].is_string(), "{stalled}");
        assert!(job["settings"].is_null(), "{stalled}");
        assert_no_leftovers(&sb);
    }

    // Quit while a list waits: the monitor kills the group it started the
    // list in; the lookup child is in that group and dies with it.
    let mut listing = list_in_own_group(&sb, &bin);
    wait_for_lookup(&sb);
    // SAFETY: the group id is the PID of the live child spawned above.
    unsafe { libc::kill(-(listing.id() as i32), libc::SIGKILL) };
    let _ = listing.wait();
    assert_no_leftovers(&sb);

    // SIGTERM to the jobs program alone: it stops its lookup child, then
    // exits as interrupted.
    let mut listing = list_in_own_group(&sb, &bin);
    wait_for_lookup(&sb);
    // SAFETY: the PID is the live child spawned above.
    unsafe { libc::kill(listing.id() as i32, libc::SIGTERM) };
    let start = Instant::now();
    let status = listing.wait().unwrap();
    assert!(
        start.elapsed() < Duration::from_secs(4),
        "{:?}",
        start.elapsed()
    );
    assert_eq!(status.code(), Some(130), "{status:?}");
    assert_no_leftovers(&sb);
}

/// `zdx jobs list --scheduler --json` from the blocked folder, as the
/// monitor starts it: in a process group of its own.
fn list_in_own_group(sb: &Sandbox, bin: &std::ffi::OsStr) -> std::process::Child {
    use std::os::unix::process::CommandExt as _;
    let mut cmd = zdx(sb, &["jobs", "list", "--scheduler", "--json"]);
    cmd.env("ZDX_GO", bin)
        .process_group(0)
        .stdout(Stdio::null())
        .stderr(Stdio::null());
    cmd.spawn().unwrap()
}

/// Processes whose command line names this sandbox, other than `zdx jobs
/// list` itself: the lookup children.
fn lookups(sb: &Sandbox) -> Vec<String> {
    let out = Command::new("/bin/ps")
        .args(["-axo", "pid=,stat=,command="])
        .output()
        .unwrap();
    String::from_utf8_lossy(&out.stdout)
        .lines()
        .filter(|line| line.contains(sb.base.to_str().unwrap()))
        .filter(|line| line.contains("jobs resolve"))
        .filter(|line| {
            let stat = line.split_whitespace().nth(1).unwrap_or("");
            !stat.starts_with('Z')
        })
        .map(str::to_string)
        .collect()
}

fn wait_for_lookup(sb: &Sandbox) {
    let deadline = Instant::now() + Duration::from_secs(5);
    while lookups(sb).is_empty() {
        assert!(Instant::now() < deadline, "the lookup child never started");
        std::thread::sleep(Duration::from_millis(20));
    }
}

/// Every lookup child is gone within a short grace (an orphan is reaped by
/// the system, not by us).
fn assert_no_leftovers(sb: &Sandbox) {
    let deadline = Instant::now() + Duration::from_secs(3);
    loop {
        let left = lookups(sb);
        if left.is_empty() {
            return;
        }
        assert!(Instant::now() < deadline, "lookup children left: {left:#?}");
        std::thread::sleep(Duration::from_millis(50));
    }
}
