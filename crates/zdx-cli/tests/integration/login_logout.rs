//! `zdx login` and `zdx logout` pick the provider, then start the Go OAuth
//! program in their own place (exec): `zdx-go auth --root ROOT
//! --zdx-version VERSION <login|logout> --provider P [--account NAME]`.
//! The flag check runs in Rust; the exec test uses a fake program. The
//! other tests run the real `zdx-go` of `ZDX_GO_TEST_BIN` on a temp home
//! and never reach a provider (no browser, no stdin).

use std::fs;
use std::path::PathBuf;

use predicates::prelude::*;
use tempfile::tempdir;

/// `zdx` on `home` with the real `zdx-go`, or `None` (skipped).
fn zdx_with_go(home: &std::path::Path) -> Option<assert_cmd::Command> {
    let bin: PathBuf = crate::fixtures::go_test_bin()?;
    let mut cmd = crate::fixtures::zdx_cmd();
    cmd.env("ZDX_HOME", home)
        .env("ZDX_GO", bin)
        .env("ZDX_NO_BROWSER", "1");
    Some(cmd)
}

#[test]
fn test_logout_requires_provider_flag() {
    crate::fixtures::zdx_cmd()
        .arg("logout")
        .assert()
        .failure()
        .stderr(predicate::str::contains("Please specify a provider"));
}

#[test]
fn test_login_requires_provider_flag() {
    crate::fixtures::zdx_cmd()
        .arg("login")
        .assert()
        .failure()
        .stderr(predicate::str::contains("Please specify a provider"));
}

#[cfg(unix)]
#[test]
fn test_login_execs_go_auth_with_provider_and_account() {
    use std::os::unix::fs::PermissionsExt as _;

    let temp = tempdir().unwrap();
    let base = temp.path().canonicalize().unwrap();
    let out = base.join("args.out");
    let program = base.join("fake-zdx-go");
    fs::write(
        &program,
        format!(
            "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done > '{}'\nexit 4\n",
            out.display()
        ),
    )
    .unwrap();
    fs::set_permissions(&program, fs::Permissions::from_mode(0o755)).unwrap();

    crate::fixtures::zdx_cmd()
        .env("ZDX_GO", &program)
        .args(["--root", base.to_str().unwrap()])
        .args(["login", "--antigravity", "--account", "work"])
        .assert()
        .code(4);
    let args = fs::read_to_string(&out).unwrap();
    let want = format!(
        "auth\n--root\n{}\n--zdx-version\n{}\nlogin\n--provider\ngoogle-antigravity\n--account\nwork\n",
        base.display(),
        env!("CARGO_PKG_VERSION")
    );
    assert_eq!(args, want);
}

#[test]
fn test_logout_when_not_logged_in() {
    let temp = tempdir().unwrap();
    let Some(mut cmd) = zdx_with_go(temp.path()) else {
        return;
    };
    cmd.args(["logout", "--anthropic"])
        .assert()
        .success()
        .stdout(predicate::str::contains("Anthropic uses API keys."));
}

#[test]
fn test_logout_clears_credentials() {
    let temp = tempdir().unwrap();
    let Some(mut cmd) = zdx_with_go(temp.path()) else {
        return;
    };
    let oauth_path = temp.path().join("oauth.json");
    fs::write(
        &oauth_path,
        r#"{"claude-cli": {"type": "oauth", "refresh": "refresh-token", "access": "access-token", "expires": 9999999999999}}"#,
    )
    .unwrap();

    cmd.args(["logout", "--claude-cli"])
        .assert()
        .success()
        .stdout(predicate::str::contains("Logged out from Claude CLI"));

    let contents = fs::read_to_string(&oauth_path).unwrap();
    assert!(
        !contents.contains("access-token"),
        "Token should be removed from oauth.json"
    );
}

#[test]
fn test_login_shows_oauth_instructions() {
    let temp = tempdir().unwrap();
    let Some(mut cmd) = zdx_with_go(temp.path()) else {
        return;
    };
    // No input: the paste prompt reads nothing and fails after the
    // instructions.
    let output = cmd.args(["login", "--claude-cli"]).output().unwrap();
    let stdout = String::from_utf8_lossy(&output.stdout);
    assert!(stdout.contains("OAuth"), "{stdout}");
    assert!(stdout.contains("claude.ai"), "{stdout}");
    assert!(stdout.contains("code"), "{stdout}");
    assert!(!output.status.success());
}

#[test]
fn test_login_prompts_when_already_logged_in() {
    let temp = tempdir().unwrap();
    let Some(mut cmd) = zdx_with_go(temp.path()) else {
        return;
    };
    fs::write(
        temp.path().join("oauth.json"),
        r#"{"claude-cli": {"type": "oauth", "refresh": "refresh-token", "access": "access-token", "expires": 9999999999999}}"#,
    )
    .unwrap();

    let output = cmd.args(["login", "--claude-cli"]).output().unwrap();
    let stdout = String::from_utf8_lossy(&output.stdout);
    assert!(stdout.contains("Already logged in"), "{stdout}");
    assert!(stdout.contains("Login cancelled."), "{stdout}");
}

#[cfg(unix)]
#[test]
fn test_oauth_file_permissions_on_logout() {
    use std::os::unix::fs::PermissionsExt;

    let temp = tempdir().unwrap();
    let Some(mut cmd) = zdx_with_go(temp.path()) else {
        return;
    };
    let oauth_path = temp.path().join("oauth.json");
    fs::write(
        &oauth_path,
        r#"{"claude-cli": {"type": "oauth", "refresh": "r", "access": "a", "expires": 0}, "grok-build": {"type": "oauth", "refresh": "r", "access": "a", "expires": 0}}"#,
    )
    .unwrap();

    cmd.args(["logout", "--claude-cli"]).assert().success();

    let mode = fs::metadata(&oauth_path).unwrap().permissions().mode();
    assert_eq!(
        mode & 0o777,
        0o600,
        "oauth.json should have 0600 permissions"
    );
}

#[test]
fn test_logout_account_only_clears_that_account() {
    let temp = tempdir().unwrap();
    let Some(mut cmd) = zdx_with_go(temp.path()) else {
        return;
    };
    let oauth_path = temp.path().join("oauth.json");
    fs::write(
        &oauth_path,
        r#"{
            "claude-cli": {"type": "oauth", "refresh": "r-default", "access": "access-default", "expires": 9999999999999},
            "claude-cli@work": {"type": "oauth", "refresh": "r-work", "access": "access-work", "expires": 9999999999999}
        }"#,
    )
    .unwrap();

    cmd.args(["logout", "--claude-cli", "--account", "work"])
        .assert()
        .success()
        .stdout(predicate::str::contains(
            "Logged out from Claude CLI (account: work)",
        ));

    let contents = fs::read_to_string(&oauth_path).unwrap();
    assert!(!contents.contains("access-work"));
    assert!(contents.contains("access-default"));
}

#[test]
fn test_login_account_ignores_default_credentials() {
    let temp = tempdir().unwrap();
    let Some(mut cmd) = zdx_with_go(temp.path()) else {
        return;
    };
    fs::write(
        temp.path().join("oauth.json"),
        r#"{"claude-cli": {"type": "oauth", "refresh": "r", "access": "access-default", "expires": 9999999999999}}"#,
    )
    .unwrap();

    let output = cmd
        .args(["login", "--claude-cli", "--account", "work"])
        .output()
        .unwrap();
    let stdout = String::from_utf8_lossy(&output.stdout);
    assert!(
        !stdout.contains("Already logged in"),
        "a named account must not see the default account's credentials"
    );
    assert!(stdout.contains("claude.ai"), "{stdout}");
}

#[test]
fn test_login_rejects_invalid_account_name() {
    let temp = tempdir().unwrap();
    let Some(mut cmd) = zdx_with_go(temp.path()) else {
        return;
    };
    cmd.args(["login", "--claude-cli", "--account", "we:ird"])
        .assert()
        .failure()
        .stderr(predicate::str::contains("cannot contain"));
}
