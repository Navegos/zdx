//! Reads of the views root's config files that the dashboard bodies wait on
//! for at most [`READ_BOUND`]. A config file whose read never returns (an
//! unresponsive filesystem, a pending macOS permission prompt) must not hold
//! back the parts of a body that need no config, and must not be replaced by
//! defaults: the caller reports it as unavailable, with the reason.
//!
//! A blocked read cannot be cancelled, so its thread waits until the file
//! answers. At most one read per kind and root runs at a time: a request made
//! while one is still waiting reports that at once instead of starting
//! another thread.

use std::collections::HashSet;
use std::path::{Path, PathBuf};
use std::sync::mpsc::{self, Receiver, RecvTimeoutError};
use std::sync::{LazyLock, Mutex, PoisonError};
use std::time::{Duration, Instant};

/// Longest wait for one read. A healthy load takes milliseconds.
pub(crate) const READ_BOUND: Duration = Duration::from_secs(2);

/// Reads that have not returned yet, by kind and root.
static RUNNING: LazyLock<Mutex<HashSet<(&'static str, PathBuf)>>> =
    LazyLock::new(|| Mutex::new(HashSet::new()));

/// One read started on a thread of its own.
pub(crate) struct Pending<T> {
    what: String,
    started: Instant,
    reply: Result<Receiver<anyhow::Result<T>>, String>,
}

/// Starts `read` of `kind` (for example `"config"`) for `root`, unless one
/// is still waiting.
pub(crate) fn start<T: Send + 'static>(
    kind: &'static str,
    root: &Path,
    read: impl FnOnce() -> anyhow::Result<T> + Send + 'static,
) -> Pending<T> {
    let what = format!("{kind} of {}", root.display());
    let key = (kind, root.to_path_buf());
    let started = Instant::now();
    if !RUNNING
        .lock()
        .unwrap_or_else(PoisonError::into_inner)
        .insert(key.clone())
    {
        let reply = Err(format!(
            "{what} is unavailable: an earlier read of it has not returned"
        ));
        return Pending {
            what,
            started,
            reply,
        };
    }
    let (tx, rx) = mpsc::channel();
    let thread_key = key.clone();
    let spawned = std::thread::Builder::new()
        .name("zdx-view-config".to_string())
        .spawn(move || {
            let result = read();
            RUNNING
                .lock()
                .unwrap_or_else(PoisonError::into_inner)
                .remove(&thread_key);
            let _ = tx.send(result);
        });
    let reply = match spawned {
        Ok(_) => Ok(rx),
        Err(error) => {
            RUNNING
                .lock()
                .unwrap_or_else(PoisonError::into_inner)
                .remove(&key);
            Err(format!("{what} is unavailable: start the read: {error}"))
        }
    };
    Pending {
        what,
        started,
        reply,
    }
}

impl<T> Pending<T> {
    /// The read's result, waiting until [`READ_BOUND`] after it started.
    /// The error is the text a surface shows.
    pub(crate) fn wait(self) -> Result<T, String> {
        let rx = self.reply?;
        let left = READ_BOUND.saturating_sub(self.started.elapsed());
        match rx.recv_timeout(left) {
            Ok(Ok(value)) => Ok(value),
            Ok(Err(error)) => Err(format!("{} does not load: {error:#}", self.what)),
            Err(RecvTimeoutError::Timeout) => Err(format!(
                "{} is unavailable: its read did not return within {}s",
                self.what,
                READ_BOUND.as_secs()
            )),
            Err(RecvTimeoutError::Disconnected) => {
                Err(format!("{} is unavailable: its read stopped", self.what))
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn root() -> PathBuf {
        PathBuf::from(format!("/bounded-test/{}", uuid::Uuid::new_v4()))
    }

    #[test]
    fn a_read_that_does_not_return_is_reported_once_and_not_repeated() {
        let root = root();
        let (release, held) = mpsc::channel::<()>();
        let started = Instant::now();
        let first = start("config", &root, move || {
            let _ = held.recv();
            Ok(1)
        })
        .wait();
        assert!(started.elapsed() < READ_BOUND + Duration::from_secs(1));
        let err = first.unwrap_err();
        assert!(err.contains("did not return within"), "{err}");

        let again = Instant::now();
        let second = start("config", &root, || Ok(2)).wait();
        assert!(again.elapsed() < Duration::from_millis(500));
        assert!(
            second.unwrap_err().contains("an earlier read"),
            "a second read must not start while the first waits"
        );

        release.send(()).unwrap();
        let deadline = Instant::now() + Duration::from_secs(5);
        loop {
            match start("config", &root, || Ok(3)).wait() {
                Ok(value) => {
                    assert_eq!(value, 3);
                    break;
                }
                Err(_) if Instant::now() < deadline => {
                    std::thread::sleep(Duration::from_millis(10));
                }
                Err(err) => panic!("the read must run again once the first returned: {err}"),
            }
        }
    }

    #[test]
    fn a_failed_read_names_the_reason() {
        let err = start::<()>("config", &root(), || anyhow::bail!("bad toml"))
            .wait()
            .unwrap_err();
        assert!(err.contains("does not load: bad toml"), "{err}");
    }
}
