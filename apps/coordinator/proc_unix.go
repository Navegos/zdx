//go:build unix

package coordinator

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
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

// alive reports whether a process with this id runs (one of another user
// included).
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// prepare puts the runner in its own process group, so stopping the group
// stops what it started.
func prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// interrupt asks the runner to end its turn as interrupted and save it.
func interrupt(cmd *exec.Cmd) {
	_ = cmd.Process.Signal(syscall.SIGINT)
}

// kill stops the runner's whole process group.
func kill(cmd *exec.Cmd) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// nothingWritten reports whether a failed write wrote nothing because the
// reader is gone.
func nothingWritten(n int, err error) bool {
	return n == 0 && errors.Is(err, syscall.EPIPE)
}
