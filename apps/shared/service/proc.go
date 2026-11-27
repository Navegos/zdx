package service

import (
	"errors"
	"syscall"
)

// liveness of a PID.
type liveness int

const (
	// alive: running (or stopped), and not a zombie.
	alive liveness = iota
	// dead: gone, or a zombie awaiting reap by its parent.
	dead
	// unverifiable: it exists but its state cannot be inspected (another
	// user's process).
	unverifiable
)

// Alive reports whether pid is a live, non-zombie process.
//
// `kill(pid, 0)` alone is not a liveness check: it succeeds for zombies,
// whose PIDs stay in the process table until the parent reaps them, so a
// supervisor that never reaps would look like it still owns a live service.
// A process whose state cannot be inspected is reported as not alive
// (zdx_engine::proc_liveness).
func Alive(pid int) bool { return livenessOf(pid) == alive }

func livenessOf(pid int) liveness {
	if pid <= 0 {
		return dead
	}
	if err := syscall.Kill(pid, 0); err != nil {
		if errors.Is(err, syscall.EPERM) {
			return unverifiable
		}
		return dead
	}
	// Signalable, so the PID exists, but a zombie is signalable too.
	return procState(pid)
}
