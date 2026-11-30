//! `zdx service`: the Go service lifecycle (`zdx-go service`,
//! `apps/shared/service`), which manages the `bot`, `scheduler`, and
//! `engine` launchd services. This command only starts it in its own place
//! (see `go_program`) with its arguments unchanged: the Go program parses
//! them and prints their help.

use std::ffi::OsString;
use std::path::Path;

use anyhow::Result;

use super::go_program::{self, GoProgram};

/// The Go lifecycle every `zdx service` subcommand runs: `zdx-go service`.
pub const SERVICE: GoProgram = GoProgram {
    command: "service",
    why: "`zdx service` runs the Go service lifecycle",
};

/// Replaces this process with `zdx-go service --root ROOT ARGS`.
///
/// # Errors
/// Returns an error, before anything runs, when the program is missing, is
/// not an absolute path, or is this binary; or when the exec fails.
pub fn delegate(root: &Path, args: &[OsString]) -> Result<()> {
    let (mut command, program) = SERVICE.command(root)?;
    command.args(args);
    go_program::exec(command, &program)
}
