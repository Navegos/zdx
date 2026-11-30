//! Where the Go helper `zdx-go` lives, for the Rust code that runs one of
//! its helper commands (`zdx-go media`, `zdx-go telegram`).

use std::path::PathBuf;

/// Environment variable naming the `zdx-go` binary (absolute path).
pub const PROGRAM_ENV: &str = "ZDX_GO";

/// The helper program: `$ZDX_GO`, else the `zdx-go` next to this executable
/// (its pair: `~/.local/bin`, or an engine generation's directory), else
/// `~/.local/bin/zdx-go`. `needed_for` names the work in the error when it
/// is missing.
///
/// # Errors
/// A message saying why there is no usable program.
pub fn program(needed_for: &str) -> Result<PathBuf, String> {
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
        return Err(format!(
            "{PROGRAM_ENV} must be an absolute path to a zdx-go binary (got {})",
            program.display()
        ));
    }
    if !program.is_file() {
        return Err(format!(
            "zdx-go not found at {}: {needed_for} needs it. Build and install it with `just go-install`, or set {PROGRAM_ENV} to a zdx-go binary",
            program.display()
        ));
    }
    Ok(program)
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
    let available = std::env::var_os(PROGRAM_ENV).is_some() && program("this test").is_ok();
    if !available {
        assert!(
            std::env::var_os("ZDX_GO_TEST_REQUIRED").is_none_or(|v| v.is_empty()),
            "{PROGRAM_ENV} does not name a built zdx-go (ZDX_GO_TEST_REQUIRED is set)"
        );
        eprintln!("skipped: set {PROGRAM_ENV} to a built zdx-go to run this test");
    }
    available
}
