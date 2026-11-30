//! `zdx login` and `zdx logout`: the Go OAuth program (`zdx-go auth`,
//! `apps/shared/oauth`), the one implementation of provider logins and the
//! OAuth store's writes. This command only picks the provider and starts it
//! in its own place (see `go_program`), so the login's prompts and the
//! browser callback run there.

use std::path::Path;

use anyhow::Result;

use super::go_program::{self, GoProgram};

/// The Go program `zdx login` and `zdx logout` start: `zdx-go auth`.
pub const AUTH: GoProgram = GoProgram {
    command: "auth",
    why: "`zdx login` and `zdx logout` run the Go OAuth program",
};

/// Replaces this process with `zdx-go auth --root ROOT --zdx-version
/// VERSION <login|logout> --provider PROVIDER [--account NAME]`. The
/// version is this binary's, sent as the `zdx/<version>` user agent where a
/// provider expects one.
///
/// # Errors
/// Returns an error, before anything runs, when the program is missing, is
/// not an absolute path, or is this binary; or when the exec fails.
pub fn run(root: &Path, action: &str, provider: &str, account: Option<&str>) -> Result<()> {
    let (mut command, program) = AUTH.command(root)?;
    command.args([
        "--zdx-version",
        env!("CARGO_PKG_VERSION"),
        action,
        "--provider",
        provider,
    ]);
    if let Some(account) = account {
        command.args(["--account", account]);
    }
    go_program::exec(command, &program)
}
