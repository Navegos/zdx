//! Service PID files, read for status. The services themselves (the Go
//! gateway, scheduler, and coordinator) write them.

use std::fs;
use std::path::PathBuf;

use crate::config::paths;
use crate::proc_liveness::is_alive;

/// Read a service's PID file and check if the process is alive.
pub fn status(name: &str) -> ServiceStatus {
    let path = pid_path(name);
    let Ok(content) = fs::read_to_string(&path) else {
        return ServiceStatus::Stopped;
    };
    let Ok(pid) = content.trim().parse::<u32>() else {
        return ServiceStatus::Stopped;
    };
    if is_alive(pid) {
        let mtime = fs::metadata(&path).and_then(|m| m.modified()).ok();
        ServiceStatus::Running {
            pid,
            started: mtime,
        }
    } else {
        // Stale PID file — clean up, unless this process only observes.
        if !crate::observe::active() {
            let _ = fs::remove_file(&path);
        }
        ServiceStatus::Stopped
    }
}

/// Status of a service.
pub enum ServiceStatus {
    Running {
        pid: u32,
        started: Option<std::time::SystemTime>,
    },
    Stopped,
}

fn pid_path(name: &str) -> PathBuf {
    paths::zdx_home().join("run").join(format!("{name}.pid"))
}
