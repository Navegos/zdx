//go:build !darwin && !linux

package service

func procState(int) liveness { return alive }

// Birth is unknown on this system.
func Birth(int) (uint64, bool) { return 0, false }

const birthIsWallClock = false

func executableOf(int) (string, bool) { return "", false }

func processExecutables() (map[int]string, error) { return map[int]string{}, nil }
