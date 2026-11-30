//! SSE fixture helpers for integration tests.

#![allow(dead_code)]

use std::os::unix::net::UnixStream;
use std::path::Path;
use std::sync::LazyLock;

use assert_cmd::Command;
use tempfile::TempDir;
use wiremock::ResponseTemplate;

/// Throwaway `ZDX_HOME` shared by this test binary.
///
/// Without it the spawned `zdx` inherits the developer's real `ZDX_HOME` and
/// writes logs, materializes bundled skills, and can index the live thread
/// store. Tests that need their own home override it with `.env` after
/// [`zdx_cmd`].
static SANDBOX_HOME: LazyLock<TempDir> =
    LazyLock::new(|| TempDir::new().expect("create sandbox ZDX_HOME"));

pub fn sandbox_home() -> &'static Path {
    SANDBOX_HOME.path()
}

/// Throwaway `HOME` shared by this test binary, so the developer's user-level
/// skills, `AGENTS.md`, and config (`~/.claude`, `~/.agents`, `~/.codex`) do
/// not reach the spawned `zdx`: they make each run slower and its prompt
/// depend on the machine.
static SANDBOX_USER_HOME: LazyLock<TempDir> =
    LazyLock::new(|| TempDir::new().expect("create sandbox HOME"));

/// The `zdx` binary, pointed at a throwaway `ZDX_HOME` and `HOME`.
pub fn zdx_cmd() -> Command {
    let mut cmd = assert_cmd::cargo::cargo_bin_cmd!("zdx");
    cmd.env("ZDX_HOME", sandbox_home())
        .env("HOME", SANDBOX_USER_HOME.path());
    cmd
}

// Load fixture templates at compile time
/// Model id used by tests that answer requests with a mock `/v1/messages`
/// endpoint via `ANTHROPIC_BASE_URL`.
///
/// Pinning it matters: the model otherwise comes from config, and a
/// workspace-local `.zdx/config.toml` between the home directory and the test's
/// working directory outranks `$ZDX_HOME`. A developer whose checkout carries
/// its own config would otherwise route these turns to a real provider, which
/// ignores the mock and fails on missing credentials. An explicit `-m` beats
/// every config layer.
pub const MOCK_MODEL: &str = "anthropic:claude-sonnet-5";

pub const SSE_TEXT: &str = include_str!("fixtures/sse_text_response.sse");
pub const SSE_TOOL_USE: &str = include_str!("fixtures/sse_tool_use_response.sse");
pub const SSE_TEXT_WITH_TOOL_USE: &str = include_str!("fixtures/sse_text_with_tool_use.sse");

/// Create a text SSE response with the given content.
pub fn text_sse(text: &str) -> String {
    SSE_TEXT.replace("{{TEXT}}", &escape_json(text))
}

/// Create a `tool_use` SSE response.
pub fn tool_use_sse(tool_id: &str, tool_name: &str, input_json: &str) -> String {
    SSE_TOOL_USE
        .replace("{{TOOL_ID}}", tool_id)
        .replace("{{TOOL_NAME}}", tool_name)
        .replace("{{INPUT_JSON}}", &escape_json(input_json))
}

/// Create a `tool_use` SSE response with preceding text.
pub fn text_and_tool_use_sse(
    text: &str,
    tool_id: &str,
    tool_name: &str,
    input_json: &str,
) -> String {
    SSE_TEXT_WITH_TOOL_USE
        .replace("{{TEXT}}", &escape_json(text))
        .replace("{{TOOL_ID}}", tool_id)
        .replace("{{TOOL_NAME}}", tool_name)
        .replace("{{INPUT_JSON}}", &escape_json(input_json))
}

/// Wrap SSE body string in a `ResponseTemplate`.
pub fn sse_response(body: &str) -> ResponseTemplate {
    ResponseTemplate::new(200)
        .insert_header("content-type", "text/event-stream")
        .set_body_string(body.to_string())
}

/// Convenience: text SSE wrapped in `ResponseTemplate`.
pub fn text_response(text: &str) -> ResponseTemplate {
    sse_response(&text_sse(text))
}

/// Convenience: `tool_use` SSE wrapped in `ResponseTemplate`.
pub fn tool_use_response(tool_id: &str, tool_name: &str, input_json: &str) -> ResponseTemplate {
    sse_response(&tool_use_sse(tool_id, tool_name, input_json))
}

/// Escape special characters for JSON string embedding.
fn escape_json(s: &str) -> String {
    s.replace('\\', "\\\\")
        .replace('"', "\\\"")
        .replace('\n', "\\n")
        .replace('\r', "\\r")
        .replace('\t', "\\t")
}

/// The built `zdx-go` of `ZDX_GO_TEST_BIN`, for the tests that run a Go
/// program. `None` (the test is skipped) when it is unset, unless
/// `ZDX_GO_TEST_REQUIRED` is set (`just ci`): then the test fails, so a gate
/// never passes by skipping them.
pub fn go_test_bin() -> Option<std::path::PathBuf> {
    let bin = std::env::var_os("ZDX_GO_TEST_BIN").filter(|bin| !bin.is_empty());
    if bin.is_none() {
        skip_or_fail("ZDX_GO_TEST_BIN not set");
    }
    bin.map(Into::into)
}

/// [`go_test_bin`] for tests that need the engine service (the Go
/// coordinator) and a localhost mock provider; `None` (skipped, or with
/// `ZDX_GO_TEST_REQUIRED` failed) when localhost cannot be bound either.
pub fn engine_service_bin() -> Option<std::path::PathBuf> {
    let bin = go_test_bin()?;
    if std::net::TcpListener::bind("127.0.0.1:0").is_err() {
        skip_or_fail("cannot bind localhost");
        return None;
    }
    Some(bin)
}

fn skip_or_fail(why: &str) {
    assert!(
        std::env::var_os("ZDX_GO_TEST_REQUIRED").is_none_or(|v| v.is_empty()),
        "{why} (ZDX_GO_TEST_REQUIRED is set)"
    );
    eprintln!("skipped: {why}");
}

/// Starts the engine service for `root` on `zdx_home`: the Go coordinator of
/// `go_bin` with this build's `zdx` as its runner. `env` adds the
/// environment its turns need (a mock provider). Waits until the socket
/// listens; the service log is `zdx_home/service.log`.
pub async fn start_engine_service(
    go_bin: &Path,
    zdx_home: &Path,
    root: &Path,
    env: impl FnOnce(&mut tokio::process::Command),
) -> tokio::process::Child {
    let log = zdx_home.join("service.log");
    let mut command = tokio::process::Command::new(go_bin);
    command
        .env("ZDX_HOME", zdx_home)
        // The runners' image work uses this build's media helper.
        .env("ZDX_GO", go_bin)
        .current_dir(root)
        .args(["coordinator", "--root", root.to_str().unwrap(), "serve"])
        .args(["--runner", env!("CARGO_BIN_EXE_zdx")])
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::null())
        .stderr(std::fs::File::create(&log).unwrap())
        .kill_on_drop(true);
    env(&mut command);
    let service = command.spawn().expect("spawn the engine service");
    let socket = zdx_home.join("run").join("engine.sock");
    let started = std::time::Instant::now();
    while UnixStream::connect(&socket).is_err() {
        assert!(
            started.elapsed() < std::time::Duration::from_secs(30),
            "service never listened: {}",
            std::fs::read_to_string(&log).unwrap_or_default()
        );
        tokio::time::sleep(std::time::Duration::from_millis(100)).await;
    }
    service
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_text_sse_substitution() {
        let result = text_sse("Hello, world!");
        assert!(result.contains(r#""text":"Hello, world!""#));
        assert!(result.contains("event: message_start"));
        assert!(result.contains("event: message_stop"));
    }

    #[test]
    fn test_tool_use_sse_substitution() {
        let result = tool_use_sse("toolu_123", "read", r#"{"file_path":"file.txt"}"#);
        assert!(result.contains(r#""id":"toolu_123""#));
        assert!(result.contains(r#""name":"read""#));
        assert!(result.contains(r#"\"file_path\":\"file.txt\""#));
    }
}
