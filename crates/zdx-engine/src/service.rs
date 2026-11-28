//! Read-only views of the long-lived `bot`, `scheduler`, and `engine`
//! services for Rust callers: whether each is installed and running, and how
//! an installed one starts.
//!
//! The lifecycle itself (`zdx service`: install, start, stop, restart, the
//! guard, the queued restart) is the Go program `zdx-go service`
//! (`apps/shared/service`), which writes the plists read here. Status comes
//! from [`crate::pidfile`], the source of truth for "is it running".

use std::path::PathBuf;
use std::{fmt, fs};

use anyhow::{Context, Result, bail};

use crate::config::paths;
use crate::pidfile::{self, ServiceStatus};

/// Environment variable set in the generated plists so a launchd-started
/// service knows it is supervised (see the bot's `/restart` gate).
pub const SUPERVISOR_ENV: &str = "ZDX_SERVICE_SUPERVISOR";

/// A ZDX service that can run under launchd.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Service {
    Bot,
    /// Runs scheduled jobs (`zdx jobs scheduler`).
    Scheduler,
    /// Runs every turn of persistent-profile threads and their workers, and
    /// answers views (`zdx engine serve`).
    Engine,
}

impl Service {
    /// Every managed service, in display order.
    pub const ALL: [Self; 3] = [Self::Bot, Self::Scheduler, Self::Engine];

    /// PID-file / log-file base name, also the user-facing service name.
    pub fn name(self) -> &'static str {
        match self {
            Self::Bot => "bot",
            Self::Scheduler => "scheduler",
            Self::Engine => "engine",
        }
    }

    /// `~/Library/LaunchAgents/dev.zdx.<name>.plist`
    pub fn plist_path(self) -> PathBuf {
        let home = paths::home_dir().unwrap_or_else(|| PathBuf::from("."));
        home.join("Library")
            .join("LaunchAgents")
            .join(format!("dev.zdx.{}.plist", self.name()))
    }
}

impl fmt::Display for Service {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.name())
    }
}

/// Observable state of a service: launchd registration plus live process status.
pub struct ServiceState {
    pub service: Service,
    pub installed: bool,
    pub pid: Option<u32>,
    pub uptime: Option<std::time::Duration>,
}

impl ServiceState {
    pub fn running(&self) -> bool {
        self.pid.is_some()
    }
}

/// Reads the current state of `service`.
pub fn state(service: Service) -> ServiceState {
    let (pid, uptime) = match pidfile::status(service.name()) {
        ServiceStatus::Running { pid, started } => {
            (Some(pid), started.and_then(|s| s.elapsed().ok()))
        }
        ServiceStatus::Stopped => (None, None),
    };
    ServiceState {
        service,
        installed: service.plist_path().is_file(),
        pid,
        uptime,
    }
}

/// The stable binary launchd runs: `~/.local/bin/zdx` (the `just install` target).
pub fn default_program() -> PathBuf {
    paths::home_dir()
        .unwrap_or_else(|| PathBuf::from("."))
        .join(".local")
        .join("bin")
        .join("zdx")
}

/// The stable Go binary: `~/.local/bin/zdx-go` (the `just go-install`
/// target). The bot service runs its `gateway` command; `zdx` execs it for
/// `zdx bot`, the chat TUI, `zdx monitor`, `zdx quota`, `zdx jobs`,
/// `zdx git`, and `zdx service`.
pub fn default_go_program() -> PathBuf {
    default_program().with_file_name("zdx-go")
}

/// How an installed service is configured to start, read back from its plist.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct InstalledLaunch {
    /// `--root` passed to the service.
    pub root: PathBuf,
    /// Working directory, which is where the service loads its config layers.
    pub working_directory: PathBuf,
    /// `ZDX_HOME` set for the service, if any.
    pub zdx_home: Option<PathBuf>,
}

/// Reads the installed plist of `service`. `None` when it is not installed.
///
/// This is the configuration launchd applies at the next start, not proof of
/// what a running process was started with.
pub fn installed_launch(service: Service) -> Option<Result<InstalledLaunch>> {
    let path = service.plist_path();
    if !path.is_file() {
        return None;
    }
    Some(
        fs::read_to_string(&path)
            .with_context(|| format!("read {}", path.display()))
            .and_then(|text| {
                parse_launch(&text).with_context(|| format!("parse {}", path.display()))
            }),
    )
}

/// Parses a plist written by `zdx service install` (`RenderPlist` in
/// `apps/shared/service`).
///
/// # Errors
/// Returns an error when the plist does not have the rendered shape.
pub fn parse_launch(plist: &str) -> Result<InstalledLaunch> {
    let working_directory =
        plist_string_after_key(plist, "WorkingDirectory").context("missing WorkingDirectory")?;
    let zdx_home = plist_string_after_key(plist, "ZDX_HOME");
    let command = plist_strings(plist)
        .into_iter()
        .find(|value| value.starts_with("exec "))
        .context("missing service command")?;
    let words = shell_unquote_words(command.trim_start_matches("exec "))?;
    let root = words
        .iter()
        .position(|word| word == "--root")
        .and_then(|index| words.get(index + 1))
        .context("service command has no --root")?;
    Ok(InstalledLaunch {
        root: PathBuf::from(root),
        working_directory: PathBuf::from(working_directory),
        zdx_home: zdx_home.map(PathBuf::from),
    })
}

fn plist_strings(plist: &str) -> Vec<String> {
    let mut out = Vec::new();
    let mut rest = plist;
    while let Some(start) = rest.find("<string>") {
        let after = &rest[start + "<string>".len()..];
        let Some(end) = after.find("</string>") else {
            break;
        };
        out.push(xml_unescape(&after[..end]));
        rest = &after[end..];
    }
    out
}

fn plist_string_after_key(plist: &str, key: &str) -> Option<String> {
    let marker = format!("<key>{key}</key>");
    let after = &plist[plist.find(&marker)? + marker.len()..];
    let value = after.trim_start().strip_prefix("<string>")?;
    Some(xml_unescape(&value[..value.find("</string>")?]))
}

fn xml_unescape(value: &str) -> String {
    value
        .replace("&lt;", "<")
        .replace("&gt;", ">")
        .replace("&amp;", "&")
}

/// Splits a command of single-quoted words (`'it'\''s'`), as the plist
/// writes it for `zsh -c`.
fn shell_unquote_words(command: &str) -> Result<Vec<String>> {
    let mut words = Vec::new();
    let mut current = String::new();
    let mut in_word = false;
    let mut chars = command.chars().peekable();
    while let Some(ch) = chars.next() {
        match ch {
            '\'' => {
                in_word = true;
                loop {
                    match chars.next() {
                        Some('\'') => break,
                        Some(c) => current.push(c),
                        None => bail!("unterminated quote in service command"),
                    }
                }
            }
            '\\' if in_word => match chars.next() {
                Some(c) => current.push(c),
                None => bail!("dangling escape in service command"),
            },
            ' ' => {
                if in_word {
                    words.push(std::mem::take(&mut current));
                    in_word = false;
                }
            }
            other => {
                in_word = true;
                current.push(other);
            }
        }
    }
    if in_word {
        words.push(current);
    }
    Ok(words)
}

/// Formats a service uptime for display (the monitor and thread views).
pub fn format_uptime(d: std::time::Duration) -> String {
    let secs = d.as_secs();
    if secs < 60 {
        format!("{secs}s")
    } else if secs < 3600 {
        format!("{}m", secs / 60)
    } else if secs < 86400 {
        format!("{}h {}m", secs / 3600, (secs % 3600) / 60)
    } else {
        format!("{}d {}h", secs / 86400, (secs % 86400) / 3600)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The plists the Go lifecycle writes (its golden files).
    const SCHEDULER: &str = include_str!("../../../apps/shared/service/testdata/scheduler.plist");
    const ESCAPED: &str = include_str!("../../../apps/shared/service/testdata/escaped.plist");

    #[test]
    fn parse_launch_reads_the_written_plists() {
        let launch = parse_launch(SCHEDULER).unwrap();
        assert_eq!(launch.root, PathBuf::from("/Users/x/projects/zdx"));
        assert_eq!(launch.working_directory, launch.root);
        assert_eq!(launch.zdx_home, Some(PathBuf::from("/Users/x/.zdx")));

        let escaped = parse_launch(ESCAPED).unwrap();
        assert_eq!(escaped.root, PathBuf::from("/Users/x/it's <work> & co"));
        assert_eq!(escaped.working_directory, escaped.root);

        assert!(parse_launch("<plist></plist>").is_err());
    }
}
