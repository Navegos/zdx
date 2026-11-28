package service

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

// State is a service's launchd registration plus its live process.
type State struct {
	Service   Service
	Installed bool
	PID       *int
	Uptime    *time.Duration
}

// States reads every service, in display order.
func (h *Host) States() []State {
	out := make([]State, 0, len(All))
	for _, s := range All {
		st := State{Service: s, Installed: h.Installed(s)}
		if p := h.Running(string(s)); p != nil {
			pid := p.PID
			st.PID = &pid
			if p.Started != nil {
				if up := h.now().Sub(*p.Started); up >= 0 {
					st.Uptime = &up
				}
			}
		}
		out = append(out, st)
	}
	return out
}

// StatusEntry is one service in `status --json`. Keys are in the order the
// Rust CLI printed them (sorted).
type StatusEntry struct {
	// Coordinator is set for an engine installed on the Go coordinator.
	Coordinator *CoordinatorStatus `json:"coordinator,omitempty"`
	Installed   bool               `json:"installed"`
	Label       string             `json:"label"`
	PID         *int               `json:"pid"`
	Service     Service            `json:"service"`
	Status      string             `json:"status"`
	UptimeSecs  *uint64            `json:"uptime_secs"`
}

// CoordinatorStatus is the engine service on the Go coordinator: its
// install root, the generation `current` names (the next start's), and the
// generation the running process runs from ("" when it runs none).
type CoordinatorStatus struct {
	Current     string `json:"current"`
	Generations string `json:"generations"`
	Running     string `json:"running"`
}

// coordinatorStatus is the engine's CoordinatorStatus, nil for the Rust
// engine service or when its plist cannot be read.
func (h *Host) coordinatorStatus() *CoordinatorStatus {
	l, err := h.InstalledLaunch(Engine)
	if err != nil || l == nil || l.Generations == "" {
		return nil
	}
	c := &CoordinatorStatus{Generations: l.Generations, Running: h.RunningGeneration(l.Generations)}
	c.Current, _ = currentID(l.Generations)
	return c
}

// StatusReport is `zdx service status --json`.
type StatusReport struct {
	QueuedRestart *sortedQueued `json:"queued_restart"`
	Services      []StatusEntry `json:"services"`
}

// Report is the machine-readable service status every surface reads: the
// CLI prints it, the monitor shows it.
func (h *Host) Report() StatusReport {
	states := h.States()
	r := StatusReport{QueuedRestart: h.PendingRestart().sorted(), Services: []StatusEntry{}}
	for _, st := range states {
		e := StatusEntry{Installed: st.Installed, Label: st.Service.Label(), PID: st.PID, Service: st.Service, Status: "stopped"}
		if st.PID != nil {
			e.Status = "running"
		}
		if st.Uptime != nil {
			secs := uint64(*st.Uptime / time.Second)
			e.UptimeSecs = &secs
		}
		if st.Service == Engine {
			e.Coordinator = h.coordinatorStatus()
		}
		r.Services = append(r.Services, e)
	}
	return r
}

func names(services []Service) string {
	parts := make([]string, len(services))
	for i, s := range services {
		parts[i] = string(s)
	}
	return strings.Join(parts, ", ")
}

// WriteStatus prints `zdx service status`, as JSON or text.
func (h *Host) WriteStatus(w io.Writer, asJSON bool) error {
	if asJSON {
		b, err := encodeJSON(h.Report(), true)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", b)
		return err
	}
	states := h.States()
	queued := h.PendingRestart()
	fmt.Fprintln(w, "Services")
	for _, st := range states {
		launchd := "not installed"
		if st.Installed {
			launchd = "launchd"
		}
		detail := "stopped"
		switch {
		case st.PID != nil && st.Uptime != nil:
			detail = fmt.Sprintf("running · PID %d · up %s", *st.PID, FormatUptime(*st.Uptime))
		case st.PID != nil:
			detail = fmt.Sprintf("running · PID %d", *st.PID)
		}
		fmt.Fprintf(w, "  %-9s %s  [%s]\n", st.Service, detail, launchd)
		if c := h.coordinatorStatus(); st.Service == Engine && c != nil {
			running := c.Running
			if running == "" {
				running = "none"
			}
			fmt.Fprintf(w, "            Go coordinator · current %s · running %s · %s\n", c.Current, running, c.Generations)
		}
	}
	if queued != nil {
		at := time.Time(queued.RequestedAt).Local().Format("2006-01-02 15:04:05")
		fmt.Fprintf(w, "Queued restart: %s · requested %s · waits for agent runs to finish\n", names(queued.Services), at)
	}
	return nil
}

// WriteLogs prints the last lines of each service's captured stdout (or
// stderr).
func (h *Host) WriteLogs(w io.Writer, services []Service, lines int, stderr bool) error {
	for _, s := range services {
		path := h.LogPath(s, stderr)
		fmt.Fprintf(w, "── %s ──\n", path)
		if !isFile(path) {
			fmt.Fprintln(w, "(no log yet)")
			continue
		}
		b, err := os.ReadFile(path)
		if err == nil && !utf8.Valid(b) {
			err = errors.New("stream did not contain valid UTF-8")
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		all := splitLines(string(b))
		start := max(len(all)-lines, 0)
		for _, line := range all[start:] {
			fmt.Fprintln(w, line)
		}
	}
	return nil
}

// splitLines is Rust's `str::lines`: split on `\n`, drop one `\r` before it,
// no empty line after a final newline.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	parts := strings.Split(s, "\n")
	for i, p := range parts {
		parts[i] = strings.TrimSuffix(p, "\r")
	}
	return parts
}
