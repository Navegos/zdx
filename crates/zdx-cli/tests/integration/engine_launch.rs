//! `zdx engine launch --generations ROOT` (hidden): the engine service's
//! launcher on the Go coordinator. It resolves `ROOT/current` once, refuses
//! anything but a complete generation under `ROOT/generations` before it
//! starts anything, runs that generation's `zdx-go coordinator --root R
//! serve --runner <generation>/zdx` as a child (not an exec, so the launchd
//! job stays this binary), passes SIGTERM on, and exits with the child's
//! status. Fake generations record their arguments.

#![cfg(unix)]

use std::os::unix::fs::symlink;
use std::path::Path;
use std::time::{Duration, Instant};

use tempfile::tempdir;

fn write_program(path: &Path, script: &str) {
    use std::os::unix::fs::PermissionsExt as _;
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    std::fs::write(path, format!("#!/bin/sh\n{script}\n")).unwrap();
    std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o755)).unwrap();
}

/// A generation `id` under `root` whose `zdx-go` runs `script`.
fn generation(root: &Path, id: &str, script: &str) {
    let dir = root.join("generations").join(id);
    write_program(&dir.join("zdx-go"), script);
    write_program(&dir.join("zdx"), "exit 0");
}

fn use_generation(root: &Path, id: &str) {
    let link = root.join("current");
    let _ = std::fs::remove_file(&link);
    symlink(Path::new("generations").join(id), link).unwrap();
}

#[test]
fn refuses_what_is_not_a_complete_current_generation() {
    let tmp = tempdir().unwrap();
    let root = tmp.path().join("install");
    let marker = tmp.path().join("started");
    let script = format!("echo started > '{}'", marker.display());
    let launch = |generations: &Path| {
        crate::fixtures::zdx_cmd()
            .args(["--root"])
            .arg(tmp.path())
            .args(["engine", "launch", "--generations"])
            .arg(generations)
            .assert()
            .failure()
    };
    launch(Path::new("relative/install"));
    generation(&root, "A", &script);
    launch(&root);
    // `current` outside the generations directory.
    write_program(&tmp.path().join("elsewhere/zdx-go"), &script);
    write_program(&tmp.path().join("elsewhere/zdx"), "exit 0");
    symlink(tmp.path().join("elsewhere"), root.join("current")).unwrap();
    launch(&root);
    // An incomplete generation.
    std::fs::create_dir_all(root.join("generations/B")).unwrap();
    write_program(&root.join("generations/B/zdx-go"), &script);
    use_generation(&root, "B");
    launch(&root);
    assert!(!marker.exists(), "a refused launch started a coordinator");
}

#[test]
fn runs_the_current_generation_as_a_child_with_its_own_runner() {
    let tmp = tempdir().unwrap();
    let root = tmp.path().join("install");
    let out = tmp.path().join("argv");
    generation(
        &root,
        "A",
        &format!("echo \"$*\" > '{}'; exit 7", out.display()),
    );
    use_generation(&root, "A");
    crate::fixtures::zdx_cmd()
        .arg("--root")
        .arg(tmp.path())
        .args(["engine", "launch", "--generations"])
        .arg(&root)
        .assert()
        .code(7);
    let recorded = std::fs::read_to_string(&out).unwrap();
    let argv = recorded.trim();
    let generation = std::fs::canonicalize(root.join("generations/A")).unwrap();
    assert_eq!(
        argv,
        format!(
            "coordinator --root {} serve --runner {}/zdx",
            tmp.path().display(),
            generation.display()
        )
    );
}

#[test]
fn passes_sigterm_to_the_coordinator_and_exits_with_it() {
    let tmp = tempdir().unwrap();
    let root = tmp.path().join("install");
    let ready = tmp.path().join("ready");
    let term = tmp.path().join("term");
    generation(
        &root,
        "A",
        &format!(
            "trap 'echo term > \"{}\"; exit 0' TERM\necho $$ > '{}'\nwhile :; do sleep 0.05; done",
            term.display(),
            ready.display()
        ),
    );
    use_generation(&root, "A");
    let bin = assert_cmd::cargo::cargo_bin!("zdx");
    let mut child = std::process::Command::new(bin)
        .env("ZDX_HOME", crate::fixtures::sandbox_home())
        .arg("--root")
        .arg(tmp.path())
        .args(["engine", "launch", "--generations"])
        .arg(&root)
        .spawn()
        .unwrap();
    let deadline = Instant::now() + Duration::from_secs(30);
    while !ready.exists() {
        assert!(Instant::now() < deadline, "the coordinator did not start");
        std::thread::sleep(Duration::from_millis(20));
    }
    let coordinator: i32 = std::fs::read_to_string(&ready)
        .unwrap()
        .trim()
        .parse()
        .unwrap();
    assert_ne!(
        coordinator,
        i32::try_from(child.id()).unwrap(),
        "the launcher exec'd the coordinator"
    );
    std::process::Command::new("kill")
        .args(["-TERM", &child.id().to_string()])
        .status()
        .unwrap();
    let status = child.wait().unwrap();
    assert_eq!(status.code(), Some(0));
    assert!(term.exists(), "the coordinator never got SIGTERM");
}
