//go:build !unix

package transcript

import "time"

var started = time.Now()

// cpuTime falls back to wall time.
func cpuTime() time.Duration { return time.Since(started) }
