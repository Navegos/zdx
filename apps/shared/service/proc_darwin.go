package service

import (
	"errors"

	"golang.org/x/sys/unix"
)

// szomb is the BSD process state of a zombie (`SZOMB`, sys/proc.h).
const szomb = 5

func kinfo(pid int) (*unix.KinfoProc, error) { return unix.SysctlKinfoProc("kern.proc.pid", pid) }

// procState tells a real process from an unreaped zombie. The sysctl
// answers no process (EIO here) for a PID that exited after the kill check.
func procState(pid int) liveness {
	info, err := kinfo(pid)
	switch {
	case errors.Is(err, unix.EIO), errors.Is(err, unix.ESRCH):
		return dead
	case err != nil:
		return unverifiable
	case info.Proc.P_stat == szomb:
		return dead
	}
	return alive
}

// Birth is the OS start time of pid in microseconds since the Unix epoch,
// the identity that defeats PID reuse. It is the value
// zdx_engine::proc_liveness::current_birth reads (`proc_pidinfo`'s
// `pbi_start_tvsec`/`pbi_start_tvusec`, the same kernel field).
func Birth(pid int) (uint64, bool) {
	if pid <= 0 {
		return 0, false
	}
	info, err := kinfo(pid)
	if err != nil || info.Proc.P_stat == szomb {
		return 0, false
	}
	t := info.Proc.P_starttime
	return uint64(t.Sec)*1_000_000 + uint64(t.Usec), true
}

// birthIsWallClock: macOS start times are wall-clock microseconds, so a
// legacy marker's `started_at` can be compared with them.
const birthIsWallClock = true
