//! The run lease: one writer of a thread's turns at a time, across every
//! process and surface (TUI, `zdx exec`, the bot, the engine service).
//!
//! A lease is an exclusive, non-blocking `flock` on
//! `$ZDX_HOME/run/thread-runs/<thread id>.lock`, held from before the turn's
//! user message is recorded until the turn is persisted. `flock` locks belong
//! to the open file, so a second acquisition in the same process conflicts
//! too. The lease is the ownership token: [`crate::core::agent::AgentOptions`]
//! carries it into the turn, and a turn without one for its thread takes its
//! own or is refused.
//!
//! This is separate from the per-append `ThreadFileLock`, which only keeps
//! single appends whole; other runs may still append delivery and posted
//! records while a lease is held.

use std::collections::HashSet;
use std::fs::{File, OpenOptions, TryLockError};
use std::path::PathBuf;
use std::sync::{LazyLock, Mutex};

use anyhow::{Context, Result};

use crate::config::paths;

/// Lock paths of the leases this process holds, keyed by path so tests with
/// different `ZDX_HOME`s never see each other's.
static HELD_HERE: LazyLock<Mutex<HashSet<PathBuf>>> = LazyLock::new(Mutex::default);

/// Exclusive right to run turns on one thread. Released on drop.
#[derive(Debug)]
pub struct ThreadRunLease {
    thread_id: String,
    path: PathBuf,
    file: File,
    /// Taken here ([`Self::try_acquire`]), not adopted from a parent that
    /// keeps the same open file.
    owned: bool,
}

impl Drop for ThreadRunLease {
    fn drop(&mut self) {
        // Closing alone is not enough: a child that another thread forks
        // at this moment shares the open file until it execs, and the lock
        // stays with it. An unlock releases every copy, so an adopted lease
        // only closes: its parent still holds the lock.
        if self.owned {
            let _ = self.file.unlock();
        }
        HELD_HERE
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .remove(&self.path);
    }
}

/// Another holder (any process) is running a turn on the thread.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ThreadBusy {
    pub thread_id: String,
}

impl std::fmt::Display for ThreadBusy {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "thread '{}' has a turn running elsewhere; only one run may write a thread at a time",
            self.thread_id
        )
    }
}

impl std::error::Error for ThreadBusy {}

impl ThreadRunLease {
    /// Takes the lease, or fails at once with [`ThreadBusy`] when it is held.
    ///
    /// # Errors
    /// [`ThreadBusy`] when another holder has it; an I/O error when the lock
    /// file cannot be opened or locked.
    pub fn try_acquire(thread_id: &str) -> Result<Self> {
        let path = lease_path(thread_id);
        if let Some(dir) = path.parent() {
            std::fs::create_dir_all(dir).with_context(|| format!("create {}", dir.display()))?;
        }
        let file = OpenOptions::new()
            .create(true)
            .truncate(false)
            .write(true)
            .open(&path)
            .with_context(|| format!("open {}", path.display()))?;
        match file.try_lock() {
            Ok(()) => {
                HELD_HERE
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner)
                    .insert(path.clone());
                Ok(Self {
                    thread_id: thread_id.to_string(),
                    path,
                    file,
                    owned: true,
                })
            }
            Err(TryLockError::WouldBlock) => Err(ThreadBusy {
                thread_id: thread_id.to_string(),
            }
            .into()),
            Err(TryLockError::Error(err)) => {
                Err(err).with_context(|| format!("lock {}", path.display()))
            }
        }
    }

    /// Takes over the lease a parent holds and passed down as `fd`: the
    /// parent keeps the same open file, so the lock stays held until both
    /// have closed it. `fd` must be an inherited descriptor nothing else in
    /// this process uses. It is marked close-on-exec here, so tools this run
    /// starts never keep the lock.
    ///
    /// # Errors
    /// When `fd` is not this thread's lock file, or its open file does not
    /// hold the lock ([`ThreadBusy`] if another holder has it).
    #[cfg(unix)]
    pub fn adopt_inherited(thread_id: &str, fd: std::os::fd::RawFd) -> Result<Self> {
        use std::os::fd::FromRawFd as _;
        use std::os::unix::fs::MetadataExt as _;

        anyhow::ensure!(fd > 2, "descriptor {fd} cannot carry a run lease");
        // SAFETY: the caller hands over an inherited descriptor that nothing
        // else in this process owns; on every error below it is closed again.
        let file = unsafe { File::from_raw_fd(fd) };
        // SAFETY: `fd` is open (owned by `file`); F_SETFD only sets a flag.
        let flags = unsafe { libc::fcntl(fd, libc::F_GETFD) };
        if flags < 0 || unsafe { libc::fcntl(fd, libc::F_SETFD, flags | libc::FD_CLOEXEC) } < 0 {
            return Err(std::io::Error::last_os_error())
                .with_context(|| format!("keep descriptor {fd} out of child processes"));
        }
        let path = lease_path(thread_id);
        let held = file
            .metadata()
            .with_context(|| format!("inspect descriptor {fd}"))?;
        let expected =
            std::fs::metadata(&path).with_context(|| format!("inspect {}", path.display()))?;
        anyhow::ensure!(
            held.dev() == expected.dev() && held.ino() == expected.ino(),
            "descriptor {fd} is not the run lease of thread '{thread_id}'"
        );
        // Locking the open file that already holds the lock succeeds; any
        // other open file of it is refused while the holder runs.
        match file.try_lock() {
            Ok(()) => {}
            Err(TryLockError::WouldBlock) => {
                return Err(ThreadBusy {
                    thread_id: thread_id.to_string(),
                }
                .into());
            }
            Err(TryLockError::Error(err)) => {
                return Err(err).with_context(|| format!("lock {}", path.display()));
            }
        }
        HELD_HERE
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .insert(path.clone());
        Ok(Self {
            thread_id: thread_id.to_string(),
            path,
            file,
            owned: false,
        })
    }

    /// The locked file's descriptor, to pass to a child that runs this
    /// lease's turn ([`Self::adopt_inherited`]). Keep this lease until the
    /// child is done with it: dropping it unlocks the child's copy too.
    #[cfg(unix)]
    #[must_use]
    pub fn as_raw_fd(&self) -> std::os::fd::RawFd {
        use std::os::fd::AsRawFd as _;
        self.file.as_raw_fd()
    }

    #[must_use]
    pub fn thread_id(&self) -> &str {
        &self.thread_id
    }

    /// Whether this process holds the thread's lease (its own turn runs).
    #[must_use]
    pub fn held_here(thread_id: &str) -> bool {
        HELD_HERE
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .contains(&lease_path(thread_id))
    }
}

/// Whether `err` is a refused lease.
#[must_use]
pub fn is_busy(err: &anyhow::Error) -> bool {
    err.downcast_ref::<ThreadBusy>().is_some()
}

fn lease_path(thread_id: &str) -> PathBuf {
    let name: String = thread_id
        .chars()
        .map(|c| if c == '/' || c == '\0' { '_' } else { c })
        .collect();
    paths::zdx_home()
        .join("run")
        .join("thread-runs")
        .join(format!("{name}.lock"))
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A duplicate of the holder's descriptor (what a child inherits)
    /// adopts the lease; the lock stays until both copies are closed. A
    /// descriptor of another file is refused.
    #[cfg(unix)]
    #[test]
    fn an_inherited_descriptor_adopts_the_lease() {
        let _home = crate::test_support::temp_zdx_home();
        let parent = ThreadRunLease::try_acquire("thread-a").unwrap();
        // SAFETY: dup of an fd `parent` owns; the copy is handed to adopt.
        let copy = unsafe { libc::dup(parent.as_raw_fd()) };
        assert!(copy > 2);
        let adopted = ThreadRunLease::adopt_inherited("thread-a", copy).unwrap();
        // SAFETY: F_GETFD on the adopted descriptor only reads its flags.
        let flags = unsafe { libc::fcntl(copy, libc::F_GETFD) };
        assert_ne!(flags & libc::FD_CLOEXEC, 0, "close-on-exec is set");
        drop(adopted);
        let err = ThreadRunLease::try_acquire("thread-a").unwrap_err();
        assert!(is_busy(&err), "the parent still holds it: {err:#}");
        drop(parent);
        ThreadRunLease::try_acquire("thread-a").unwrap();

        let other = ThreadRunLease::try_acquire("thread-b").unwrap();
        // SAFETY: as above.
        let copy = unsafe { libc::dup(other.as_raw_fd()) };
        let err = ThreadRunLease::adopt_inherited("thread-a", copy).unwrap_err();
        assert!(format!("{err:#}").contains("not the run lease"), "{err:#}");
    }

    #[test]
    fn second_lease_is_refused_until_the_first_drops() {
        let _home = crate::test_support::temp_zdx_home();
        let first = ThreadRunLease::try_acquire("thread-a").unwrap();
        let err = ThreadRunLease::try_acquire("thread-a").unwrap_err();
        assert!(is_busy(&err), "{err:#}");
        assert!(ThreadRunLease::try_acquire("thread-b").is_ok());
        assert!(ThreadRunLease::held_here("thread-a"));
        drop(first);
        assert!(!ThreadRunLease::held_here("thread-a"));
        ThreadRunLease::try_acquire("thread-a").unwrap();
    }

    /// A child forked while the lease drops shares its open file until it
    /// execs (a tool another thread starts). Dropping the lease frees the
    /// thread anyway.
    #[cfg(unix)]
    #[test]
    fn a_dropped_lease_is_free_while_a_forked_copy_is_open() {
        let _home = crate::test_support::temp_zdx_home();
        let lease = ThreadRunLease::try_acquire("thread-a").unwrap();
        // SAFETY: dup of an fd `lease` owns; the copy is closed below.
        let copy = unsafe { libc::dup(lease.as_raw_fd()) };
        assert!(copy > 2);
        drop(lease);
        let again = ThreadRunLease::try_acquire("thread-a");
        // SAFETY: `copy` is open and owned by this test.
        unsafe { libc::close(copy) };
        again.unwrap();
    }
}
