//! `zdx login` and `zdx logout` pick the provider, then start the Go OAuth
//! program in their own place (exec): `zdx-go auth --root ROOT
//! --zdx-version VERSION <login|logout> --provider P [--account NAME]`.
//! The flag check runs in Rust; the exec test uses a fake program. One test
//! runs the real `zdx-go` of `ZDX_GO_TEST_BIN` on a temp home and never
//! reaches a provider (no browser, no stdin).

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

/// One real `zdx-go` run, end to end through `zdx`: a named account does not
/// see the default account's credentials and gets the OAuth instructions.
/// The OAuth program's own behavior (logout, replacing, permissions, account
/// names) is tested in `apps/shared/oauth`.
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
    assert!(stdout.contains("OAuth"), "{stdout}");
    assert!(stdout.contains("claude.ai"), "{stdout}");
}
