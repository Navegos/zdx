//! The Go helper `zdx-go`: Rust runs one of its helper commands, writes one
//! JSON request on its stdin, and reads one JSON reply from its stdout. The
//! media helper (`zdx-go media`, [`crate::media`]) and the OAuth helper
//! (`zdx-go auth helper`, `zdx_providers::oauth`) use [`call`]; outbound
//! Telegram (`zdx-go telegram`, `zdx_engine::telegram`) uses [`program`] and
//! runs its own async call, which reads the sender's log lines on stderr.
//!
//! The program is `$ZDX_GO` (an absolute path), else the `zdx-go` next to
//! this executable (the pair a deploy or an engine generation installs
//! together), else `~/.local/bin/zdx-go`. A missing helper, or one that
//! answers in another protocol, is [`HelperError::Unavailable`] with a
//! reason, never a silent pass-through. Requests travel on stdin, so no
//! secret is ever on a command line.

use std::io::Write as _;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};

use serde_json::{Value, json};

/// Environment variable naming the `zdx-go` binary (absolute path).
pub const PROGRAM_ENV: &str = "ZDX_GO";

/// Why the helper gave no result.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum HelperError {
    /// The helper is missing, did not run, or answered in another protocol.
    Unavailable(String),
    /// The helper ran and refused the request: its `error` object.
    Refused(Value),
}

impl HelperError {
    /// The refusal's `message`, or the reason the helper is unavailable.
    #[must_use]
    pub fn message(&self) -> String {
        match self {
            Self::Unavailable(message) => message.clone(),
            Self::Refused(error) => error["message"].as_str().unwrap_or_default().to_string(),
        }
    }
}

/// The helper program; `needed_for` completes the not-found reason (`zdx-go
/// not found at PATH: <needed_for>`).
///
/// # Errors
/// [`HelperError::Unavailable`] when `$ZDX_GO` is relative or the program
/// does not exist.
pub fn program(needed_for: &str) -> Result<PathBuf, HelperError> {
    let sibling = || {
        std::env::current_exe()
            .ok()
            .and_then(|exe| Some(exe.parent()?.join("zdx-go")))
            .filter(|path| path.is_file())
    };
    let program = match std::env::var_os(PROGRAM_ENV) {
        Some(path) if !path.is_empty() => PathBuf::from(path),
        _ => sibling().unwrap_or_else(|| {
            std::env::var_os("HOME")
                .map_or_else(|| PathBuf::from("."), PathBuf::from)
                .join(".local/bin/zdx-go")
        }),
    };
    if !program.is_absolute() {
        return Err(HelperError::Unavailable(format!(
            "{PROGRAM_ENV} must be an absolute path to a zdx-go binary (got {})",
            program.display()
        )));
    }
    if !program.is_file() {
        return Err(HelperError::Unavailable(format!(
            "zdx-go not found at {}: {needed_for}. Build and install it with `just go-install`, or set {PROGRAM_ENV} to a zdx-go binary",
            program.display()
        )));
    }
    Ok(program)
}

/// Runs `program args...` with `request` (plus `"protocol"`) on stdin and
/// returns the reply object. `env` adds variables to the child.
///
/// # Errors
/// [`HelperError::Unavailable`] when the helper does not run or gives no
/// reply of `protocol`; [`HelperError::Refused`] with its `error` object.
pub fn call(
    program: &Path,
    args: &[&str],
    env: &[(&str, &std::ffi::OsStr)],
    protocol: u64,
    mut request: Value,
) -> Result<Value, HelperError> {
    request["protocol"] = json!(protocol);
    let line = serde_json::to_vec(&request)
        .map_err(|err| HelperError::Unavailable(format!("encode the helper request: {err}")))?;
    let label = format!("{} {}", program.display(), args.join(" "));
    let unavailable = |what: &str, err: &dyn std::fmt::Display| -> HelperError {
        HelperError::Unavailable(format!("{what} {label}: {err}"))
    };
    let mut child = Command::new(program)
        .args(args)
        .envs(env.iter().copied())
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|err| unavailable("start", &err))?;
    let stdin = child.stdin.take();
    // Written from a thread: the helper may answer (and fill stdout) before
    // it has read a large request to the end.
    let writer = std::thread::spawn(move || -> std::io::Result<()> {
        if let Some(mut stdin) = stdin {
            stdin.write_all(&line)?;
        }
        Ok(())
    });
    let output = child
        .wait_with_output()
        .map_err(|err| unavailable("run", &err))?;
    let written = writer.join();
    let reply: Option<Value> = serde_json::from_slice(&output.stdout).ok();
    let Some(reply) = reply.filter(|reply| reply["protocol"] == json!(protocol)) else {
        let stderr = String::from_utf8_lossy(&output.stderr);
        // The first line: an older zdx-go follows its error with its usage.
        let detail = stderr.trim().lines().next().unwrap_or_default();
        let detail = if detail.is_empty() {
            match written {
                Ok(Err(err)) => format!("writing the request failed: {err}"),
                _ => format!("{} without a protocol {protocol} reply", output.status),
            }
        } else {
            detail.to_string()
        };
        return Err(HelperError::Unavailable(format!(
            "{label} gave no usable answer (is it from another build?): {detail}"
        )));
    };
    if let Some(error) = reply.get("error") {
        return Err(HelperError::Refused(error.clone()));
    }
    Ok(reply)
}

/// Whether tests may run the real helper: `ZDX_GO` names a built `zdx-go`
/// (`just test-go` sets it). Tests that need it return early without it,
/// so the Rust build and `cargo test` need no Go, unless
/// `ZDX_GO_TEST_REQUIRED` is set (`just test-go`, `just ci`): then a missing
/// helper fails the test, so a gate never passes by skipping it.
///
/// # Panics
/// When the helper is missing and `ZDX_GO_TEST_REQUIRED` is set.
#[must_use]
pub fn available_for_tests() -> bool {
    let available = std::env::var_os(PROGRAM_ENV).is_some() && program("tests").is_ok();
    if !available {
        assert!(
            std::env::var_os("ZDX_GO_TEST_REQUIRED").is_none_or(|v| v.is_empty()),
            "{PROGRAM_ENV} does not name a built zdx-go (ZDX_GO_TEST_REQUIRED is set)"
        );
        eprintln!("skipped: set {PROGRAM_ENV} to a built zdx-go to run helper tests");
    }
    available
}

#[cfg(all(test, unix))]
mod tests {
    use std::os::unix::fs::PermissionsExt as _;

    use super::*;

    fn script(dir: &Path, body: &str) -> PathBuf {
        let path = dir.join("fake-zdx-go");
        std::fs::write(&path, format!("#!/bin/sh\n{body}\n")).unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
        path
    }

    #[test]
    fn a_helper_without_a_protocol_reply_is_unavailable_and_says_why() {
        let dir = tempfile::tempdir().unwrap();
        let program = script(
            dir.path(),
            "cat >/dev/null; echo 'unknown command \"media\"' >&2; echo usage >&2; exit 2",
        );
        let Err(HelperError::Unavailable(message)) =
            call(&program, &["media"], &[], 1, json!({"op": "fit"}))
        else {
            panic!("expected Unavailable");
        };
        assert!(message.contains("unknown command"), "{message}");
        assert!(!message.contains("usage"), "{message}");

        let other = script(dir.path(), r#"cat >/dev/null; echo '{"protocol":2}'"#);
        assert!(matches!(
            call(&other, &["media"], &[], 1, json!({"op": "fit"})),
            Err(HelperError::Unavailable(_))
        ));
    }

    #[test]
    fn the_request_goes_on_stdin_with_the_environment() {
        let dir = tempfile::tempdir().unwrap();
        let program = script(
            dir.path(),
            r#"read -r line; printf '{"protocol":3,"seen":%s,"home":"%s","args":"%s"}' "$line" "$ZDX_HOME" "$*""#,
        );
        let reply = call(
            &program,
            &["auth", "helper"],
            &[("ZDX_HOME", std::ffi::OsStr::new("/synthetic/home"))],
            3,
            json!({"op": "refresh"}),
        )
        .unwrap();
        assert_eq!(reply["seen"], json!({"op": "refresh", "protocol": 3}));
        assert_eq!(reply["home"], "/synthetic/home");
        assert_eq!(reply["args"], "auth helper");
    }

    #[test]
    fn a_refusal_carries_the_error_object() {
        let dir = tempfile::tempdir().unwrap();
        let program = script(
            dir.path(),
            r#"cat >/dev/null; echo '{"protocol":1,"error":{"code":"failed","message":"no"}}'"#,
        );
        let err = call(&program, &[], &[], 1, json!({})).unwrap_err();
        assert_eq!(err.message(), "no");
        assert!(matches!(err, HelperError::Refused(e) if e["code"] == "failed"));
    }
}
