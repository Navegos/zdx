// Package coordinator is a first slice of a Go engine coordinator: it runs
// one ordinary turn through a pinned Rust runner (`zdx engine chat-turn`,
// child protocol 2, docs/SPEC.md §18 Chat turn runner) and owns only what a
// coordinator owns: the thread's run lease, the turn's input and steer
// files, the runner process, the compatibility check, and the outcome.
//
// The runner is the only writer of the thread file. The coordinator never
// writes a thread event, so it never needs a runner to save a failure for
// it. Instead every input is written to its own durable store before
// anything runs (Input) and removed only once the runner saved the turn.
// An input whose runner never got the go is kept as not_started (safe to
// submit again); one whose runner may have started is kept as ambiguous and
// is never submitted again on its own.
//
// Not in this slice: persistent-profile turns and their thread controls,
// steering, images, reruns, routes and delivery holds, queues, and any
// fallback that runs the turn somewhere else.
package coordinator

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Protocol is the child protocol this coordinator speaks.
const Protocol = 2

// goLine starts the turn: the first line the runner reads on its stdin.
var goLine = []byte("\"go\"\n")

// Defaults of the Rust service (child_turn.rs).
const (
	DefaultHelloTimeout = 30 * time.Second
	DefaultCancelGrace  = 15 * time.Second
)

// Outcome results.
const (
	// Saved: the runner saved the turn (Status says how it ended).
	Saved = "saved"
	// NotStarted: no runner got the go; the input is kept, retryable.
	NotStarted = StateNotStarted
	// Ambiguous: the runner may have started; the input is kept and is not
	// retried on its own.
	Ambiguous = StateAmbiguous
)

// Turn is one ordinary turn to run.
type Turn struct {
	// Home is the ZDX home the runner and the coordinator share.
	Home string
	// Root is the absolute config root (and run root of a new thread).
	Root     string
	ThreadID string
	Text     string
	// Client picks the runner's instruction layer: service (the
	// non-interactive layer), chat, or acp.
	Client string
	// Runner is the absolute path of the pinned Rust runner (a zdx
	// binary). Never looked up on PATH, never this program.
	Runner string
	// Env is the runner's environment; nil is this process's. ZDX_HOME is
	// always set to Home.
	Env          []string
	HelloTimeout time.Duration
	CancelGrace  time.Duration
	// Emit gets each agent event of the turn, in order, as the runner wrote
	// it (one `event` object).
	Emit func(json.RawMessage)
}

// Outcome is how a turn ended for the coordinator.
type Outcome struct {
	Result string `json:"result"`
	// Status of a saved turn: completed, failed, or interrupted.
	Status    string `json:"status,omitempty"`
	FinalText string `json:"final_text,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// Input is the id of the kept input (not_started, ambiguous).
	Input string `json:"input,omitempty"`
}

var threadIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func validName(s string) bool {
	return threadIDPattern.MatchString(s) && s != "." && s != ".."
}

func (t *Turn) validate() error {
	switch {
	case !validName(t.ThreadID):
		return fmt.Errorf("invalid thread id %q: use letters, digits, '-', '_', '.'", t.ThreadID)
	case !filepath.IsAbs(t.Root):
		return fmt.Errorf("root %q must be absolute", t.Root)
	case !filepath.IsAbs(t.Runner):
		return fmt.Errorf("runner %q must be an absolute path", t.Runner)
	case !filepath.IsAbs(t.Home):
		return fmt.Errorf("ZDX home %q must be absolute", t.Home)
	case t.Text == "":
		return errors.New("empty message")
	}
	switch t.Client {
	case "service", "chat", "acp":
	default:
		return fmt.Errorf("client %q: use service, chat, or acp", t.Client)
	}
	if info, err := os.Stat(t.Root); err != nil || !info.IsDir() {
		return fmt.Errorf("root %q is not a directory", t.Root)
	}
	if t.HelloTimeout <= 0 {
		t.HelloTimeout = DefaultHelloTimeout
	}
	if t.CancelGrace <= 0 {
		t.CancelGrace = DefaultCancelGrace
	}
	return nil
}

// Run takes the input and runs its turn. An error means the request was
// invalid and nothing was taken; every other end is an Outcome, and every
// end but Saved keeps the input. Cancelling ctx before the runner got the
// go runs nothing; after it, the runner is interrupted and saves the turn.
func Run(ctx context.Context, t Turn) (Outcome, error) {
	if err := t.validate(); err != nil {
		return Outcome{}, err
	}
	id, err := newID()
	if err != nil {
		return Outcome{}, err
	}
	stamp := now()
	in := Input{ID: id, ThreadID: t.ThreadID, Root: t.Root, Client: t.Client, Text: t.Text,
		State: StatePending, Runner: t.Runner, CreatedAt: stamp, UpdatedAt: stamp}
	if err := save(t.Home, in); err != nil {
		return Outcome{}, fmt.Errorf("keep the input: %w", err)
	}
	return run(ctx, t, in), nil
}

// Retry submits a kept input again, with runner (or the one it was taken
// with). An ambiguous or pending input is refused unless acceptTwice: its
// turn may already have run.
func Retry(ctx context.Context, t Turn, id string, acceptTwice bool) (Outcome, error) {
	in, err := LoadInput(t.Home, id)
	if err != nil {
		return Outcome{}, err
	}
	if !in.Retryable() && !acceptTwice {
		return Outcome{}, fmt.Errorf("input %s is %s: its turn may have run already (%s); pass --accept-ambiguous to send it again", id, in.State, in.Reason)
	}
	t.ThreadID, t.Root, t.Client, t.Text = in.ThreadID, in.Root, in.Client, in.Text
	if t.Runner == "" {
		t.Runner = in.Runner
	}
	if err := t.validate(); err != nil {
		return Outcome{}, err
	}
	in.State, in.Reason, in.Runner, in.UpdatedAt = StatePending, "", t.Runner, now()
	if err := save(t.Home, in); err != nil {
		return Outcome{}, fmt.Errorf("keep the input: %w", err)
	}
	return run(ctx, t, in), nil
}

// keep records how the input ended. A failed write leaves it pending,
// which reads as ambiguous: never retried on its own.
func keep(t Turn, in Input, state, reason string) Outcome {
	in.State, in.Reason, in.UpdatedAt = state, reason, now()
	if err := save(t.Home, in); err != nil {
		reason += fmt.Sprintf(" (the input stays %s: %v)", StatePending, err)
	}
	return Outcome{Result: state, Reason: reason, Input: in.ID}
}

// childInput is the runner's input file (protocol 2; the runner refuses a
// field it does not know, or a missing one).
type childInput struct {
	Text       string     `json:"text"`
	Route      *struct{}  `json:"route"`
	Images     []struct{} `json:"images"`
	Rerun      bool       `json:"rerun"`
	ConfigRoot string     `json:"config_root"`
	Client     string     `json:"client"`
	Profile    *struct{}  `json:"profile"`
}

// childLine is one line of the runner's stdout; exactly one field is set.
type childLine struct {
	Hello *struct {
		Protocol int `json:"protocol"`
	} `json:"hello"`
	Refused *struct {
		Reason string `json:"reason"`
	} `json:"refused"`
	Event    json.RawMessage `json:"event"`
	ToolCall *struct {
		ID uint64 `json:"id"`
	} `json:"tool_call"`
}

// parseLine reads one stdout line: persisted, a known line, or neither
// (skipped, as the Rust service skips lines it does not know).
func parseLine(raw []byte) (line childLine, persisted, known bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == `"persisted"` {
		return childLine{}, true, true
	}
	if err := json.Unmarshal([]byte(trimmed), &line); err != nil {
		return childLine{}, false, false
	}
	known = line.Hello != nil || line.Refused != nil || line.Event != nil || line.ToolCall != nil
	return line, false, known
}

type finished struct {
	Type   string `json:"type"`
	Status struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	} `json:"status"`
	FinalText string `json:"final_text"`
}

// tail keeps the last bytes a writer got.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (w *tail) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if len(w.buf) > 8<<10 {
		w.buf = w.buf[len(w.buf)-8<<10:]
	}
	return len(p), nil
}

func (w *tail) lines(n int) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	all := strings.Split(strings.TrimSpace(string(w.buf)), "\n")
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return strings.Join(all, " | ")
}

// gate is how the compatibility check ended.
type gate int

const (
	gateAccepted gate = iota
	// gateRefused: the runner never got the go, so it ran nothing.
	gateRefused
	// gateCancelled: cancelled before the go; nothing ran.
	gateCancelled
	// gateUnchecked: the runner may have started without a whole go.
	gateUnchecked
)

func run(ctx context.Context, t Turn, in Input) Outcome {
	lease, err := lockLease(t.Home, t.ThreadID)
	if errors.Is(err, errBusy) {
		return keep(t, in, StateNotStarted, "thread "+t.ThreadID+" is busy: "+err.Error())
	}
	if err != nil {
		return keep(t, in, StateNotStarted, "take the run lease: "+err.Error())
	}
	defer lease.Close()

	if info, err := os.Stat(t.Runner); err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return keep(t, in, StateNotStarted, fmt.Sprintf("runner %s is missing or not executable", t.Runner))
	}

	files, err := writeTurnFiles(t)
	if err != nil {
		return keep(t, in, StateNotStarted, "write the turn files: "+err.Error())
	}
	defer files.remove()

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return keep(t, in, StateNotStarted, err.Error())
	}
	defer stdinW.Close()
	cmd := exec.Command(t.Runner,
		"--root", t.Root, "engine", "chat-turn",
		"--thread", t.ThreadID,
		"--input", files.input,
		"--steer-file", files.steer,
		"--run-lease-fd", "3",
		"--protocol", strconv.Itoa(Protocol))
	cmd.Dir = t.Root
	env := t.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = append(append([]string(nil), env...), "ZDX_HOME="+t.Home)
	cmd.Stdin = stdinR
	cmd.ExtraFiles = []*os.File{lease} // descriptor 3
	stderr := &tail{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdinR.Close()
		return keep(t, in, StateNotStarted, err.Error())
	}
	prepare(cmd)
	if err := cmd.Start(); err != nil {
		stdinR.Close()
		return keep(t, in, StateNotStarted, "start the runner: "+err.Error())
	}
	stdinR.Close()

	lines := make(chan []byte)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer close(lines)
		r := bufio.NewReader(stdout)
		for {
			b, err := r.ReadBytes('\n')
			if len(b) > 0 {
				lines <- b
			}
			if err != nil {
				return
			}
		}
	}()
	// stop ends the runner and reaps it; the reader then sees the end.
	stop := func() {
		kill(cmd)
		for range lines {
		}
		<-readDone
		_ = cmd.Wait()
	}

	g, reason := check(ctx, t, lines, stdinW)
	switch g {
	case gateRefused:
		stop()
		return keep(t, in, StateNotStarted, "the runner refused the turn before it ran anything: "+withStderr(reason, stderr))
	case gateCancelled:
		stop()
		return keep(t, in, StateNotStarted, "cancelled before the runner started the turn")
	case gateUnchecked:
		stop()
		return keep(t, in, StateAmbiguous, "the runner may have started without the compatibility check: "+withStderr(reason, stderr))
	}

	var (
		persisted bool
		done      *finished
		cancelled <-chan struct{} = ctx.Done()
		grace     <-chan time.Time
	)
relay:
	for {
		select {
		case raw, ok := <-lines:
			if !ok {
				break relay
			}
			line, isPersisted, known := parseLine(raw)
			switch {
			case isPersisted:
				persisted = true
				break relay
			case !known || line.Hello != nil || line.Refused != nil:
			case line.ToolCall != nil:
				// Ordinary turns have no thread controls: refuse the call
				// as the Rust service refuses one it cannot run.
				reply, _ := json.Marshal(map[string]any{
					"id": line.ToolCall.ID,
					"output": map[string]any{"ok": false, "error": map[string]string{
						"code":    "orchestrator_unavailable",
						"message": "This coordinator runs no thread controls",
					}},
				})
				_, _ = stdinW.Write(append(reply, '\n'))
			case line.Event != nil:
				var f finished
				if json.Unmarshal(line.Event, &f) == nil && f.Type == "turn_finished" {
					done = &f
				}
				if t.Emit != nil {
					t.Emit(line.Event)
				}
			}
		case <-cancelled:
			cancelled = nil
			interrupt(cmd)
			grace = time.After(t.CancelGrace)
		case <-grace:
			kill(cmd)
			grace = nil
		}
	}
	stdinW.Close()
	if persisted {
		// The runner closed its copy of the lease before "persisted"; it
		// may still wait for its background commands.
		lease.Close()
		for range lines {
		}
		<-readDone
		_ = cmd.Wait()
		return saved(t, in, done)
	}
	stop()
	if done != nil {
		// Protocol 2: turn_finished comes only once the turn is on disk.
		return saved(t, in, done)
	}
	return keep(t, in, StateAmbiguous, "the runner exited after the go before it saved the turn: "+stderr.lines(5))
}

func saved(t Turn, in Input, f *finished) Outcome {
	out := Outcome{Result: Saved}
	if f != nil {
		out.Status, out.FinalText = f.Status.Status, f.FinalText
		if f.Status.Message != "" {
			out.Reason = f.Status.Message
		}
	}
	if err := remove(t.Home, in.ID); err != nil {
		out.Reason = strings.TrimSpace(out.Reason + " (the saved input could not be removed: " + err.Error() + ")")
		out.Input = in.ID
	}
	return out
}

func withStderr(reason string, stderr *tail) string {
	if s := stderr.lines(5); s != "" {
		return reason + ": " + s
	}
	return reason
}

// check waits for the runner's answer and writes the go when it speaks
// this protocol.
func check(ctx context.Context, t Turn, lines <-chan []byte, stdin io.Writer) (gate, string) {
	timeout := time.NewTimer(t.HelloTimeout)
	defer timeout.Stop()
	for {
		select {
		case <-ctx.Done():
			return gateCancelled, ""
		case <-timeout.C:
			return gateRefused, "it did not answer the check in time"
		case raw, ok := <-lines:
			if !ok {
				return gateRefused, "it exited before it answered the check"
			}
			line, isPersisted, known := parseLine(raw)
			switch {
			case isPersisted || line.Event != nil || line.ToolCall != nil:
				return gateUnchecked, "it wrote a turn line before its hello"
			case !known:
				continue
			case line.Refused != nil:
				return gateRefused, line.Refused.Reason
			case line.Hello.Protocol != Protocol:
				return gateRefused, fmt.Sprintf("it speaks child protocol %d, this coordinator %d", line.Hello.Protocol, Protocol)
			}
			if ctx.Err() != nil {
				return gateCancelled, ""
			}
			n, err := stdin.Write(goLine)
			switch {
			case err == nil && n == len(goLine):
				return gateAccepted, ""
			case nothingWritten(n, err):
				return gateRefused, "it went away before the go"
			default:
				return gateUnchecked, fmt.Sprintf("the go may not have been written (%d of %d bytes): %v", n, len(goLine), err)
			}
		}
	}
}

type turnFiles struct{ input, steer string }

func (f turnFiles) remove() {
	_ = os.Remove(f.input)
	_ = os.Remove(f.steer)
}

// writeTurnFiles writes the runner's input and an empty steer file, both
// 0600 and new, under $ZDX_HOME/run/go-turns (not the Rust service's
// run/chat-turns, which it clears when it starts).
func writeTurnFiles(t Turn) (turnFiles, error) {
	dir := filepath.Join(t.Home, "run", "go-turns")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return turnFiles{}, err
	}
	name, err := newID()
	if err != nil {
		return turnFiles{}, err
	}
	files := turnFiles{input: filepath.Join(dir, name+".input.json"), steer: filepath.Join(dir, name+".steer.jsonl")}
	data, err := json.Marshal(childInput{Text: t.Text, Images: []struct{}{}, ConfigRoot: t.Root, Client: t.Client})
	if err != nil {
		return turnFiles{}, err
	}
	for path, content := range map[string][]byte{files.input: data, files.steer: nil} {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			files.remove()
			return turnFiles{}, err
		}
		_, werr := f.Write(content)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			files.remove()
			return turnFiles{}, werr
		}
	}
	return files, nil
}
