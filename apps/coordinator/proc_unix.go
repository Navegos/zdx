//go:build unix

package coordinator

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// errBusy: another process holds the thread's run lease.
var errBusy = errors.New("another run holds this thread's run lease")

// lockLease takes the thread's run lease as Rust does
// (zdx_engine::core::thread_lease): an exclusive, non-blocking flock on
// $ZDX_HOME/run/thread-runs/<id>.lock. The runner adopts this open file as
// its descriptor 3, so the lock is held while either side has it open.
func lockLease(home, threadID string) (*os.File, error) {
	dir := filepath.Join(home, "run", "thread-runs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, threadID+".lock"), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errBusy
		}
		return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
	}
	return f, nil
}

// releaseLease unlocks the lease, then closes it. Close alone is not
// enough: a child that another goroutine forks at that moment shares the
// open file until it execs, and the lock stays with it. Every holder of
// this open file loses the lock, so call it only on the last copy this
// process uses, once no runner still holds it as its descriptor 3.
func releaseLease(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	f.Close()
}

// alive reports whether a process with this id runs (one of another user
// included).
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// prepare puts the runner in its own process group, so stopping the group
// stops what it started. A group kill can miss a child the runner forks at
// that moment, which then holds the runner's output open: WaitDelay bounds
// how long Wait waits for that output once the runner itself is gone.
func prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
}

// interrupt asks the runner to end its turn as interrupted and save it.
func interrupt(cmd *exec.Cmd) {
	_ = cmd.Process.Signal(syscall.SIGINT)
}

// kill stops the runner's whole process group. Call it again once the
// runner was reaped: the group outlives its leader while a child it forked
// during the first kill still runs.
func kill(cmd *exec.Cmd) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// nothingWritten reports whether a failed write wrote nothing because the
// reader is gone.
func nothingWritten(n int, err error) bool {
	return n == 0 && errors.Is(err, syscall.EPIPE)
}
