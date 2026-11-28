package service

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Process is a running service process read from its PID file.
type Process struct {
	PID int
	// Started is the PID file's modification time, when readable.
	Started *time.Time
}

// parsePID is Rust's `str::trim` then `parse::<u32>()`: decimal digits with
// at most one leading `+`.
func parsePID(b []byte) (int, bool) {
	s := strings.TrimSpace(string(b))
	s = strings.TrimPrefix(s, "+")
	pid, err := strconv.ParseUint(s, 10, 32)
	return int(pid), err == nil
}

func readPIDFile(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(b) {
		return 0, false
	}
	return parsePID(b)
}

// Running reads `$ZDX_HOME/run/<name>.pid`: the process it names when that
// is alive, else nil. A PID file of a dead process is removed, unless the
// host only observes (zdx_engine::pidfile::status).
func (h *Host) Running(name string) *Process {
	path := h.runPath(name + ".pid")
	pid, ok := readPIDFile(path)
	if !ok {
		return nil
	}
	if !Alive(pid) {
		if !h.Observe {
			_ = os.Remove(path)
		}
		return nil
	}
	p := &Process{PID: pid}
	if info, err := os.Stat(path); err == nil {
		t := info.ModTime()
		p.Started = &t
	}
	return p
}

func (h *Host) runningPID(s Service) (int, bool) {
	if p := h.Running(string(s)); p != nil {
		return p.PID, true
	}
	return 0, false
}

// Supervised reports whether `run/<name>.supervised` names a live process.
// A stale or unreadable marker is removed (zdx_engine::pidfile::is_supervised).
func (h *Host) Supervised(name string) bool {
	path := h.runPath(name + ".supervised")
	b, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(b) {
		// Rust cannot read it as text either, and leaves it.
		return false
	}
	pid, ok := parsePID(b)
	if !ok || !Alive(pid) {
		_ = os.Remove(path)
		return false
	}
	return true
}

// RunMarker is the part of an active agent run marker
// (`$ZDX_HOME/run/agents/*.json`, zdx_engine::agent_activity::RunRecord)
// the guard needs.
type RunMarker struct {
	PID       int     `json:"pid"`
	BirthID   *uint64 `json:"birth_id"`
	StartedAt string  `json:"started_at"`
	ThreadID  *string `json:"thread_id"`
}

// ActiveRuns lists the active agent runs, oldest first. A corrupt marker or
// one whose process is gone is removed, unless the host only observes
// (zdx_engine::agent_activity::list_active).
func (h *Host) ActiveRuns() []RunMarker {
	dir := h.runPath("agents")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var runs []RunMarker
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		path := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(path)
		if err != nil || !utf8.Valid(b) {
			// Rust cannot read it as text and skips it.
			continue
		}
		m, ok := parseMarker(b)
		if !ok {
			if !h.Observe {
				_ = os.Remove(path)
			}
			continue
		}
		if ownerIsRunning(m) {
			runs = append(runs, m)
		} else if !h.Observe {
			_ = os.Remove(path)
		}
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].StartedAt < runs[j].StartedAt })
	return runs
}

// parseMarker reads the fields the guard needs as the Rust record requires
// them: `pid` (u32) and `started_at` (string) present, `birth_id` and
// `thread_id` absent, null, or of their type. Other fields are not checked.
func parseMarker(b []byte) (RunMarker, bool) {
	o, err := object(b)
	if err != nil {
		return RunMarker{}, false
	}
	var pid uint32
	var m RunMarker
	if field(o, "pid", &pid, true) != nil || field(o, "started_at", &m.StartedAt, true) != nil ||
		field(o, "birth_id", &m.BirthID, false) != nil || field(o, "thread_id", &m.ThreadID, false) != nil {
		return RunMarker{}, false
	}
	m.PID = int(pid)
	return m, true
}

// legacyBirthSlack covers clock steps between a process start and its first
// marker write.
const legacyBirthSlack = 60 * time.Second

// ownerIsRunning: the marker's process is alive and is the one that wrote
// it. A live PID with another start time reused the PID. A marker without
// `birth_id` counts when its process did not start after the marker (where
// start times are wall-clock); where the start time cannot be read, a live
// PID counts.
func ownerIsRunning(m RunMarker) bool {
	if !Alive(m.PID) {
		return false
	}
	current, ok := Birth(m.PID)
	if !ok {
		return true
	}
	if m.BirthID != nil {
		return *m.BirthID == current
	}
	if !birthIsWallClock {
		return true
	}
	started, err := time.Parse(time.RFC3339Nano, m.StartedAt)
	if err != nil {
		return true
	}
	return int64(current) <= started.UnixMicro()+legacyBirthSlack.Microseconds()
}
