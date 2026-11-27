//! Observe-only mode for one process: reads leave `$ZDX_HOME` as they found
//! it. Derived stores (the thread index, the usage cache) are read as they
//! are and never synced, rebuilt, or recreated; usage changed since the last
//! cache sync is computed in memory; stale run markers, background tombstones,
//! and PID files are skipped instead of cleaned up. The tracing log is the one
//! file a process in this mode still appends to.
//!
//! `zdx views --local` and `zdx helper --local` (the monitor's reads while the
//! engine service does not answer), and the monitor's `service status
//! --observe` and `jobs resolve --scheduler --observe`, turn it on once, before
//! any read, for the whole process. Library code and in-process tests never turn it on: a test
//! of this mode spawns the CLI. Every other caller keeps the normal
//! maintenance (syncs, rebuilds, marker cleanup).

use std::sync::atomic::{AtomicBool, Ordering};

static OBSERVE_ONLY: AtomicBool = AtomicBool::new(false);

/// Turns observe-only mode on for the rest of this process.
pub fn enable() {
    OBSERVE_ONLY.store(true, Ordering::SeqCst);
}

/// Whether this process only observes.
#[must_use]
pub fn active() -> bool {
    OBSERVE_ONLY.load(Ordering::SeqCst)
}

/// `path` as an `SQLite` `file:` URI (without a query), so a store can be
/// opened read-only (`?mode=ro`) or `?immutable=1`.
#[must_use]
pub fn sqlite_uri(path: &std::path::Path) -> String {
    let mut uri = String::from("file:");
    for c in path.to_string_lossy().chars() {
        match c {
            '%' => uri.push_str("%25"),
            '?' => uri.push_str("%3f"),
            '#' => uri.push_str("%23"),
            _ => uri.push(c),
        }
    }
    uri
}
