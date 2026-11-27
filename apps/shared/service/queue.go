package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Timestamp is a UTC time in the JSON form chrono writes for
// `DateTime<Utc>`: RFC 3339 with `Z` and 0, 3, 6, or 9 fraction digits.
type Timestamp time.Time

func (t Timestamp) String() string {
	u := time.Time(t).UTC()
	layout := "2006-01-02T15:04:05"
	switch ns := u.Nanosecond(); {
	case ns == 0:
	case ns%1_000_000 == 0:
		layout += ".000"
	case ns%1_000 == 0:
		layout += ".000000"
	default:
		layout += ".000000000"
	}
	return u.Format(layout + "Z")
}

func (t Timestamp) MarshalJSON() ([]byte, error) { return json.Marshal(t.String()) }

func (t *Timestamp) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return err
	}
	*t = Timestamp(v)
	return nil
}

func (s *Service) UnmarshalJSON(b []byte) error {
	var v string
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch Service(v) {
	case Bot, Scheduler, Engine:
		*s = Service(v)
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected one of `bot`, `scheduler`, `engine`", v)
}

// QueuedRestart is a restart that waits until no agent run is active,
// persisted at `$ZDX_HOME/run/restart-queue.json` so any surface (Telegram
// `/restart q`, `zdx service restart --queue`) can request one. The running
// bot service performs it, because a queued restart has to outlive the
// agent run that asked for it.
type QueuedRestart struct {
	Services    []Service `json:"services"`
	RequestedAt Timestamp `json:"requested_at"`
	// ThreadID asked last; the bot announces the restart there when it is a
	// Telegram thread.
	ThreadID *string `json:"thread_id"`
}

// sortedQueued is a QueuedRestart with its keys in the order the Rust CLI
// prints it inside another object (`serde_json::json!` sorts keys).
type sortedQueued struct {
	RequestedAt Timestamp `json:"requested_at"`
	Services    []Service `json:"services"`
	ThreadID    *string   `json:"thread_id"`
}

// Sorted is q with its keys sorted, as the Rust CLI printed it inside
// another JSON object.
func (q *QueuedRestart) Sorted() any {
	if q == nil {
		return nil
	}
	return q.sorted()
}

func (q *QueuedRestart) sorted() *sortedQueued {
	if q == nil {
		return nil
	}
	return &sortedQueued{RequestedAt: q.RequestedAt, Services: q.Services, ThreadID: q.ThreadID}
}

func (q *QueuedRestart) includes(s Service) bool { return contains(q.Services, s) }

// fulfilled: every requested service runs a process started after the
// request, so a forced or manual restart already did the work.
func (h *Host) fulfilled(q *QueuedRestart) bool {
	for _, s := range q.Services {
		p := h.Running(string(s))
		if p == nil || p.Started == nil || !p.Started.After(time.Time(q.RequestedAt)) {
			return false
		}
	}
	return true
}

func (h *Host) queuePath() string { return h.runPath("restart-queue.json") }

// ReadQueue reads the pending request; nil when there is none. A file that
// cannot be read or parsed is an error.
func (h *Host) ReadQueue() (*QueuedRestart, error) {
	path := h.queuePath()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	q := &QueuedRestart{}
	o, err := object(b)
	if err == nil {
		err = field(o, "services", &q.Services, true)
	}
	if err == nil {
		err = field(o, "requested_at", &q.RequestedAt, true)
	}
	if err == nil {
		err = field(o, "thread_id", &q.ThreadID, false)
	}
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return q, nil
}

// PendingRestart is the request still owed: none when it is unreadable
// (the bot drops it on its next check) or already fulfilled.
func (h *Host) PendingRestart() *QueuedRestart {
	q, err := h.ReadQueue()
	if err != nil || q == nil || h.fulfilled(q) {
		return nil
	}
	return q
}

// ClearQueue drops the pending request; a no-op when none is pending.
func (h *Host) ClearQueue() { _ = os.Remove(h.queuePath()) }

func (h *Host) writeQueue(q *QueuedRestart) error {
	path := h.queuePath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return fmt.Errorf("create run dir %s: %w", dir, err)
	}
	data, err := encodeJSON(q, true)
	if err != nil {
		return err
	}
	// Write-then-rename so the bot never reads a half-written request.
	tmp := filepath.Join(dir, fmt.Sprintf("restart-queue.json.%d.tmp", os.Getpid()))
	if err := os.WriteFile(tmp, data, 0o666); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// QueueOutcome is the result of Queue.
type QueueOutcome struct {
	// Request is the pending request after the call (merged with any
	// earlier one).
	Request *QueuedRestart
	// AlreadyPending: an unfulfilled request absorbed this one.
	AlreadyPending bool
}

// Queue queues a guarded restart of services for the bot service to
// perform once no agent run is active.
//
// One request is pending at a time: a new call merges its services into the
// pending one, moves `requested_at` to now so the restart picks up whatever
// was installed before this call, and takes over the announcement thread
// when it names one. It fails when the bot service is not running under a
// supervisor, because nothing would perform the restart.
func (h *Host) Queue(services []Service, threadID *string) (QueueOutcome, error) {
	if h.Running(string(Bot)) == nil || !h.Supervised(string(Bot)) {
		return QueueOutcome{}, errors.New("the bot service is not running under a supervisor, so nothing would perform a queued restart; run `zdx service restart` once agent runs finish")
	}
	pending, err := h.ReadQueue()
	if err != nil {
		return QueueOutcome{}, err
	}
	if pending != nil && h.fulfilled(pending) {
		pending = nil
	}
	var merged []Service
	if pending != nil {
		merged = append(merged, pending.Services...)
	}
	merged = append(merged, services...)
	q := &QueuedRestart{RequestedAt: Timestamp(h.now().UTC()), ThreadID: threadID}
	for _, s := range All {
		if contains(merged, s) {
			q.Services = append(q.Services, s)
		}
	}
	if q.ThreadID == nil && pending != nil {
		q.ThreadID = pending.ThreadID
	}
	if err := h.writeQueue(q); err != nil {
		return QueueOutcome{}, err
	}
	return QueueOutcome{Request: q, AlreadyPending: pending != nil}, nil
}

// Queued-restart outcomes.
const (
	// QueuedNone: no request is pending (or a newer process fulfilled it).
	QueuedNone = "none"
	// QueuedWaiting: a request is pending, but an agent run is active or
	// the engine service has work in flight. Nothing changed.
	QueuedWaiting = "waiting"
	// QueuedDropped: the request was dropped without restarting anything.
	QueuedDropped = "dropped"
	// QueuedFailed: a restart failed; the request was dropped and the bot
	// stays up.
	QueuedFailed = "failed"
	// QueuedDone: the non-bot targets restarted (if any) and the request
	// was cleared.
	QueuedDone = "done"
)

// QueuedRun is what RunQueued did.
type QueuedRun struct {
	Status string `json:"status"`
	// RestartBot: the bot must now exit with code 42 so launchd restarts it.
	RestartBot bool `json:"restart_bot"`
	// Restarted are the status lines of the services that restarted.
	Restarted []string `json:"restarted"`
	// ThreadID asked; the bot announces there when it is a Telegram thread
	// of an allowlisted chat.
	ThreadID *string `json:"thread_id"`
	// Message is the plain-text announcement; nil when there is nothing to
	// announce.
	Message *string `json:"message"`
}

func quiet(status string) QueuedRun { return QueuedRun{Status: status, Restarted: []string{}} }

// RunQueued performs the pending queued restart when nothing would be lost,
// as one step the bot service runs while its own chat queues are empty.
//
// The checks are those of a restart: no active agent run anywhere and a
// settled (or stopped) engine service. Scheduler and engine targets restart
// here; the bot target never does, it is reported as RestartBot so the bot
// exits itself. A request that needs the bot to restart is dropped when the
// bot is not supervised.
func (h *Host) RunQueued() QueuedRun {
	q, err := h.ReadQueue()
	if err != nil {
		if h.Warn != nil {
			fmt.Fprintf(h.Warn, "warning: dropping unreadable queued restart: %v\n", err)
		}
		h.ClearQueue()
		return quiet(QueuedDropped)
	}
	if q == nil {
		return quiet(QueuedNone)
	}
	if h.fulfilled(q) {
		h.ClearQueue()
		return quiet(QueuedNone)
	}
	if len(h.ActiveRuns()) > 0 {
		return quiet(QueuedWaiting)
	}
	if _, busy := h.engineInFlight(); busy {
		return quiet(QueuedWaiting)
	}
	finish := func(status string, restartBot bool, restarted []string, message string) QueuedRun {
		if restarted == nil {
			restarted = []string{}
		}
		return QueuedRun{Status: status, RestartBot: restartBot, Restarted: restarted, ThreadID: q.ThreadID, Message: &message}
	}

	if q.includes(Bot) && !h.Supervised(string(Bot)) {
		h.ClearQueue()
		return finish(QueuedDropped, false, nil, "⚠️ Queued restart dropped: the bot has no active supervisor, so it cannot exit and come back.")
	}

	var services []Service
	for _, s := range []Service{Scheduler, Engine} {
		// `all` includes the engine; skip it where it is not installed.
		if q.includes(s) && (s != Engine || h.Installed(s)) {
			services = append(services, s)
		}
	}
	var restarted []string
	if len(services) > 0 {
		lines, err := h.Restart(services, false)
		var blocked *Blocked
		switch {
		case errors.As(err, &blocked):
			// A run started after the idle check; the guard caught it.
			return quiet(QueuedWaiting)
		case err != nil:
			h.ClearQueue()
			return finish(QueuedFailed, false, nil, "⚠️ Queued restart failed, so I left the bot running.\n"+err.Error())
		}
		restarted = lines
	}

	h.ClearQueue()
	prefix := ""
	if len(restarted) > 0 {
		prefix = "🔄 " + strings.Join(restarted, ", ") + ".\n"
	}
	restartBot := q.includes(Bot)
	// The bot restarts by exiting, and launchd starts the command it
	// loaded: an outdated one needs a restart from outside the bot.
	outdatedBot := false
	if restartBot {
		if _, outdated, err := h.OutdatedRoot(Bot); err == nil && outdated {
			outdatedBot, restartBot = true, false
		}
	}
	var message string
	switch {
	case outdatedBot:
		message = prefix + "⚠️ Queued restart: the bot service definition changed, so the bot cannot restart itself onto it. Run `zdx service restart bot` to apply it."
	case restartBot:
		message = prefix + "👋 Queued restart: no agent run is active, exiting bot… launchd will restart it shortly."
	default:
		message = prefix + "✅ Queued restart done: no agent run was active."
	}
	return finish(QueuedDone, restartBot, restarted, message)
}

// EncodeJSON is serde_json's encoding: no HTML escaping, two-space indent
// when pretty, no trailing newline.
func EncodeJSON(v any, pretty bool) ([]byte, error) { return encodeJSON(v, pretty) }

func encodeJSON(v any, pretty bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if pretty {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
