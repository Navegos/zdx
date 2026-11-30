use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{LazyLock, Mutex, MutexGuard, PoisonError};

use tempfile::TempDir;

use crate::config::paths::TEST_ZDX_HOME;

/// Serializes the tests that point the process-wide `ZDX_HOME` at their home.
static ENV_LOCK: Mutex<()> = Mutex::new(());

/// What the process-wide `ZDX_HOME` names whenever no
/// [`temp_zdx_home_in_env`] test holds it, so code that reads it outside a
/// test's own thread never reaches the developer's real home.
static SANDBOX: LazyLock<TempDir> = LazyLock::new(|| {
    let sandbox = TempDir::new().unwrap();
    // SAFETY: tests share the process environment; this runs once, under
    // `ENV_LOCK`, like every other write of `ZDX_HOME` here.
    unsafe {
        std::env::set_var("ZDX_HOME", sandbox.path());
    }
    sandbox
});

/// Set once `SANDBOX` has been made under `ENV_LOCK`.
static SANDBOX_READY: AtomicBool = AtomicBool::new(false);

fn lock_env() -> MutexGuard<'static, ()> {
    let guard = ENV_LOCK.lock().unwrap_or_else(PoisonError::into_inner);
    LazyLock::force(&SANDBOX);
    SANDBOX_READY.store(true, Ordering::Release);
    guard
}

/// RAII guard providing an isolated `ZDX_HOME` for unit tests.
///
/// On `Drop`, it restores the calling thread's previous home (and the
/// process-wide `ZDX_HOME`, for [`temp_zdx_home_in_env`]) before deleting the
/// temp directory.
pub struct TestZdxHomeGuard {
    temp: TempDir,
    prev_thread_home: Option<PathBuf>,
    env_lock: Option<MutexGuard<'static, ()>>,
}

impl TestZdxHomeGuard {
    #[must_use]
    pub fn path(&self) -> &std::path::Path {
        self.temp.path()
    }
}

impl Drop for TestZdxHomeGuard {
    fn drop(&mut self) {
        TEST_ZDX_HOME.set(self.prev_thread_home.take());
        if self.env_lock.is_some() {
            // SAFETY: `ENV_LOCK` is held until this guard is dropped.
            unsafe {
                std::env::set_var("ZDX_HOME", SANDBOX.path());
            }
        }
    }
}

/// Returns an isolated home for the calling thread.
///
/// `config::paths::zdx_home()` resolves to it on this thread only, so tests
/// using it run in parallel. Code that reads `ZDX_HOME` on another thread or
/// in a child process sees a shared sandbox instead; such tests use
/// [`temp_zdx_home_in_env`].
///
/// # Panics
/// Panics if the temporary directory cannot be created.
pub fn temp_zdx_home() -> TestZdxHomeGuard {
    // Only a call before the sandbox exists takes the lock: waiting behind a
    // `temp_zdx_home_in_env` test would isolate nothing (another can start
    // right after) and stalls every parallel test while one holds it.
    if !SANDBOX_READY.load(Ordering::Acquire) {
        drop(lock_env());
    }
    guard(None)
}

/// Returns an isolated home that the process-wide `ZDX_HOME` also names.
///
/// For tests whose code reads `ZDX_HOME` outside the test's thread (spawned
/// threads, a multi-thread runtime, child processes, `${ZDX_HOME}`
/// expansion). These tests run one at a time.
///
/// # Panics
/// Panics if the temporary directory cannot be created.
pub fn temp_zdx_home_in_env() -> TestZdxHomeGuard {
    let lock = lock_env();
    let guard = guard(Some(lock));
    // SAFETY: `ENV_LOCK` is held for the guard's lifetime.
    unsafe {
        std::env::set_var("ZDX_HOME", guard.path());
    }
    guard
}

fn guard(env_lock: Option<MutexGuard<'static, ()>>) -> TestZdxHomeGuard {
    let temp = TempDir::new().unwrap();
    let prev_thread_home = TEST_ZDX_HOME.replace(Some(temp.path().to_path_buf()));
    TestZdxHomeGuard {
        temp,
        prev_thread_home,
        env_lock,
    }
}
