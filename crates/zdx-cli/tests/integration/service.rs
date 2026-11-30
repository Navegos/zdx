//! `zdx service` starts the Go lifecycle in its own place (exec): `zdx-go
//! service --root ROOT ARGS`, with the arguments unchanged, this `ZDX_HOME`
//! and this binary as `ZDX_BIN`; its exit status is the command's. The
//! first tests use a fake program. The last is opt-in: with
//! `ZDX_GO_TEST_BIN` naming a built `zdx-go`, it runs the real lifecycle on
//! a temp home where nothing is installed, with a failing `launchctl` first
//! on PATH, so it cannot reach the real services. The lifecycle itself
//! (guards, queued restarts, installs, preflight) is tested in
//! `apps/shared/service`.

use std::path::{Path, PathBuf};

use predicates::prelude::*;
use serde_json::Value;
use tempfile::tempdir;

/// The built `zdx-go` of `ZDX_GO_TEST_BIN` (`fixtures::go_test_bin`).
fn go_bin() -> Option<PathBuf> {
    crate::fixtures::go_test_bin()
}

/// `zdx service ...` on the real Go lifecycle (`go_bin`), with a failing
/// `launchctl` first on PATH.
fn zdx_service(bin: &Path, home: &Path) -> assert_cmd::Command {
    let fake = home.join("fake-bin");
    std::fs::create_dir_all(&fake).unwrap();
    write_program(
        &fake.join("launchctl"),
        "echo 'test: launchctl must not run' >&2; exit 97",
    );
    let path = format!(
        "{}:{}",
        fake.display(),
        std::env::var("PATH").unwrap_or_default()
    );
    let mut cmd = crate::fixtures::zdx_cmd();
    cmd.env("ZDX_HOME", home)
        .env("HOME", home)
        .env("ZDX_GO", bin)
        .env("PATH", path);
    cmd
}

#[cfg(unix)]
fn write_program(path: &Path, script: &str) {
    use std::os::unix::fs::PermissionsExt as _;
    std::fs::write(path, format!("#!/bin/sh\n{script}\n")).unwrap();
    std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o755)).unwrap();
}

/// A fake `zdx-go` that records its arguments and environment, then exits
/// with `code`.
#[cfg(unix)]
fn fake_go(dir: &Path, code: i32) -> (PathBuf, PathBuf) {
    let out = dir.join("go.out");
    let program = dir.join("fake-zdx-go");
    write_program(
        &program,
        &format!(
            "{{ for a in \"$@\"; do echo \"arg=$a\"; done; echo \"home=$ZDX_HOME\"; echo \"bin=$ZDX_BIN\"; }} > '{}'\nexit {code}",
            out.display()
        ),
    );
    (program, out)
}

/// Every subcommand execs `zdx-go service --root ROOT` with its arguments
/// unchanged, and keeps the program's exit status. Nothing loads config
/// first.
#[cfg(unix)]
#[test]
fn test_service_subcommands_exec_the_go_lifecycle() {
    let dir = tempdir().unwrap();
    let base = dir.path().canonicalize().unwrap();
    let root = base.join("project");
    std::fs::create_dir_all(&root).unwrap();
    let (program, out) = fake_go(&base, 0);
    let root_s = root.to_str().unwrap();
    let cases: [&[&str]; 11] = [
        &["status"],
        &["status", "--json", "--observe"],
        &["install"],
        &["install", "bot", "--program", "/x/zdx-go"],
        &["uninstall", "engine"],
        &["stop", "scheduler", "--force"],
        // A target that looks like a flag stays a target.
        &["stop", "--", "--force"],
        &["restart", "--queue", "--thread", "t-1", "--json"],
        &["restart-peers", "--force", "--json"],
        &["logs", "bot", "--err"],
        // Help is the Go program's.
        &["restart", "--help"],
    ];
    for args in cases {
        crate::fixtures::zdx_cmd()
            .env("ZDX_HOME", base.join("zdx-home"))
            .env("HOME", &base)
            .env("ZDX_GO", &program)
            .env_remove("ZDX_BIN")
            .args(["--root", root_s, "service"])
            .args(args)
            .assert()
            .success();
        let recorded = std::fs::read_to_string(&out).unwrap();
        let got: Vec<&str> = recorded
            .lines()
            .filter_map(|line| line.strip_prefix("arg="))
            .collect();
        // Only install reads the root; the others get `/`.
        let root_arg = if args.first() == Some(&"install") {
            root_s
        } else {
            "/"
        };
        let mut want = vec!["service", "--root", root_arg];
        want.extend(args);
        assert_eq!(got, want, "{args:?}");
        assert!(
            recorded.contains(&format!("home={}\n", base.join("zdx-home").display())),
            "{recorded}"
        );
        let zdx = PathBuf::from(env!("CARGO_BIN_EXE_zdx"))
            .canonicalize()
            .unwrap();
        assert!(
            recorded.contains(&format!("bin={}\n", zdx.display())),
            "{recorded}"
        );
    }

    let (failing, _) = fake_go(&base, 3);
    crate::fixtures::zdx_cmd()
        .env("ZDX_GO", &failing)
        .args(["--root", root_s, "service", "restart"])
        .assert()
        .code(3);
}

#[test]
fn test_service_fails_closed_without_zdx_go() {
    let dir = tempdir().unwrap();
    crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", dir.path())
        .env("HOME", dir.path())
        .env_remove("ZDX_GO")
        .args(["service", "status"])
        .assert()
        .failure()
        .stderr(predicate::str::contains("zdx-go not found"))
        .stderr(predicate::str::contains("just go-install"));
}

/// On a clean ZDX home with no launchd agents installed, `zdx service status
/// --json` reports every service as stopped and not installed, without
/// touching launchd.
#[test]
fn test_service_status_json_reports_stopped_and_not_installed() {
    let Some(bin) = go_bin() else {
        return;
    };
    let dir = tempdir().unwrap();

    let output = zdx_service(&bin, dir.path())
        .args(["service", "status", "--json"])
        .assert()
        .success()
        .get_output()
        .stdout
        .clone();

    let parsed: Value = serde_json::from_slice(&output).unwrap();
    let services = parsed["services"].as_array().expect("services array");
    assert_eq!(services.len(), 3);

    let names: Vec<&str> = services
        .iter()
        .filter_map(|s| s["service"].as_str())
        .collect();
    assert_eq!(names, vec!["bot", "scheduler", "engine"]);

    for service in services {
        assert_eq!(service["status"], Value::String("stopped".to_string()));
        assert_eq!(service["installed"], Value::Bool(false));
        assert_eq!(service["pid"], Value::Null);
    }
    assert_eq!(services[0]["label"], "dev.zdx.bot");
    assert_eq!(services[1]["label"], "dev.zdx.scheduler");
    assert_eq!(services[2]["label"], "dev.zdx.engine");
}
