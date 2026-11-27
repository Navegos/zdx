package service

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// statFields are the fields of /proc/<pid>/stat after the command, which
// may hold spaces and parentheses.
func statFields(pid int) ([]string, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil, err
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return nil, errors.New("no command in stat")
	}
	return strings.Fields(s[i+1:]), nil
}

func procState(pid int) liveness {
	f, err := statFields(pid)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return dead
	case err != nil, len(f) == 0:
		return unverifiable
	case f[0] == "Z":
		return dead
	}
	return alive
}

// Birth is the start time of pid in clock ticks since boot (stat field 22).
func Birth(pid int) (uint64, bool) {
	f, err := statFields(pid)
	if err != nil || len(f) < 20 {
		return 0, false
	}
	v, err := strconv.ParseUint(f[19], 10, 64)
	return v, err == nil
}

// birthIsWallClock: Linux start times count ticks since boot, so a legacy
// marker cannot be compared with them.
const birthIsWallClock = false
