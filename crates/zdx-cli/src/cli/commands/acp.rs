//! `zdx acp`: ZDX as an Agent Client Protocol agent for editors such as Zed
//! (`apps/acp`).

use std::path::Path;

use anyhow::Result;

use super::go_program::{self, GoProgram};

/// The ACP agent `zdx acp` starts: `zdx-go acp`.
pub const ACP: GoProgram = GoProgram {
    command: "acp",
    why: "`zdx acp` runs the Go ACP agent",
};

/// `zdx acp`: replaces this process with the ACP agent, as
/// `zdx-go acp --root ROOT` (see `go_program` for the environment and the
/// checks). The editor talks to it on stdin and stdout.
///
/// # Errors
/// Returns an error, before anything runs, when the program is missing, is
/// not an absolute path, or is this binary; or when the exec fails.
pub fn run(root: &Path) -> Result<()> {
    let (command, program) = ACP.command(root)?;
    go_program::exec(command, &program)
}
