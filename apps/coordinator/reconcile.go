package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// ReconcileTimeout bounds one `zdx engine reconcile-turn`.
const ReconcileTimeout = 30 * time.Second

// Reconciled is what `zdx engine reconcile-turn` found (child_turn.rs
// `Reconciled`). The runner reads the thread under the lease the
// coordinator passes and saves a failure after a message whose turn has
// no outcome; it never runs a turn.
type Reconciled struct {
	Protocol     int    `json:"protocol"`
	State        string `json:"state"`
	WroteFailure bool   `json:"wrote_failure"`
	LastUser     bool   `json:"last_user"`
	Reason       string `json:"reason"`
}

// Reconciled states.
const (
	recNotRecorded = "not_recorded"
	recFailed      = "failed"
	recInterrupted = "interrupted"
	recSuperseded  = "superseded"
	recUnknown     = "unknown"
)

func threadFile(home, threadID string) string {
	return filepath.Join(home, "threads", threadID+".jsonl")
}

// countLines counts the thread file's lines as Rust's child_turn
// `line_count` does: every '\n'-ended line, and a cut last one. A missing
// file has none.
func countLines(path string) (int, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := bytes.Count(data, []byte{'\n'})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		n++
	}
	return n, nil
}

// reconcileLocked asks the runner what the thread holds for in's message,
// under lease (held by the caller). An error means it could not tell.
func reconcileLocked(ctx context.Context, t Turn, in Input, lease *os.File) (Reconciled, error) {
	if in.SinceLines == nil {
		return Reconciled{}, errors.New("no attempt started for this input")
	}
	if err := runnable(t.Runner); err != nil {
		return Reconciled{}, err
	}
	// The kept images go too: a message of images alone is found by its
	// empty text, which reconcile-turn takes only with images.
	images := in.Images
	if images == nil {
		images = []json.RawMessage{}
	}
	files, err := writeTurnFiles(t.Home, childInput{Text: in.Text, Route: in.Route, Images: images, ConfigRoot: in.Root, Client: in.Client})
	if err != nil {
		return Reconciled{}, err
	}
	defer files.remove()
	ctx, cancel := context.WithTimeout(ctx, ReconcileTimeout)
	defer cancel()
	cmd := exec.Command(t.Runner,
		"--root", in.Root, "engine", "reconcile-turn",
		"--thread", in.ThreadID,
		"--input", files.input,
		"--since-lines", strconv.Itoa(*in.SinceLines),
		"--run-lease-fd", "3",
		"--protocol", strconv.Itoa(Protocol))
	cmd.Dir = in.Root
	cmd.Env = runnerEnv(t)
	cmd.ExtraFiles = []*os.File{lease}
	var stdout bytes.Buffer
	stderr := &tail{}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	prepare(cmd)
	if err := cmd.Start(); err != nil {
		return Reconciled{}, fmt.Errorf("start the runner: %w", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err = <-waited:
	case <-ctx.Done():
		kill(cmd)
		<-waited
		kill(cmd)
		return Reconciled{}, errors.New("the runner did not reconcile in time")
	}
	if err != nil {
		return Reconciled{}, fmt.Errorf("the runner cannot reconcile: %v: %s", err, stderr.lines(3))
	}
	var line struct {
		Reconciled *Reconciled `json:"reconciled"`
	}
	if json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &line) != nil || line.Reconciled == nil {
		return Reconciled{}, errors.New("the runner's reconcile answer cannot be read")
	}
	rec := *line.Reconciled
	if rec.Protocol != Protocol {
		return Reconciled{}, fmt.Errorf("the runner reconciled with child protocol %d, this coordinator %d", rec.Protocol, Protocol)
	}
	switch rec.State {
	case recNotRecorded, recFailed, recInterrupted, recSuperseded, recUnknown:
	default:
		return Reconciled{}, fmt.Errorf("the runner reconciled to an unknown state %q", rec.State)
	}
	return rec, nil
}

// settle records what reconciliation found. messageSaved: an earlier
// attempt saved the message, so it cannot be missing now.
func settle(t Turn, in Input, rec Reconciled, err error, messageSaved bool) Outcome {
	if err != nil {
		return keep(t, in, StateAmbiguous, "could not reconcile the turn: "+err.Error())
	}
	switch rec.State {
	case recNotRecorded:
		if messageSaved {
			return keep(t, in, StateAmbiguous, "the saved message is no longer where it was in the thread")
		}
		return keep(t, in, StateNotStarted, "the runner stopped before it saved the message; nothing of the turn ran")
	case recFailed, recInterrupted, recSuperseded:
		reason := "the message is saved and its turn ended " + rec.State + " without an answer; part of it may have run"
		if rec.WroteFailure {
			reason = "the message is saved; the runner stopped before the turn's outcome, so its failure was saved; part of the turn may have run"
		}
		if !rec.LastUser {
			reason += "; a later message follows it, so a rerun would answer that one"
		}
		return keep(t, in, StateRecorded, reason)
	}
	return keep(t, in, StateAmbiguous, "the thread does not say what happened: "+rec.Reason)
}

// settleUnstarted settles an input without SinceLines: no attempt of its
// own started (the runner starts only after SinceLines is saved). A
// steered one was given to another turn's runner, which may have added it
// to the thread; so may one kept before inputs had an owner (steers were
// not marked then): those stay ambiguous.
func settleUnstarted(t Turn, in Input) Outcome {
	switch {
	case in.Steered:
		return keep(t, in, StateAmbiguous, "it was sent into a running turn that stopped without saying whether it was added; check the thread")
	case in.Owner == 0:
		return keep(t, in, StateAmbiguous, "it was kept by a coordinator that did not mark steers, so it may have been sent into a running turn; check the thread")
	}
	return keep(t, in, StateNotStarted, "no runner was started for it")
}

// active reports whether a live coordinator process other than this one
// keeps in pending: its attempt may still run, so it is not settled here.
func active(in Input) bool {
	return in.State == StatePending && in.Owner != 0 && in.Owner != os.Getpid() && alive(in.Owner)
}

// settleLocked settles in under its thread's lease (held by the caller),
// as Reconcile does, from the record as it is on disk now. It settles only
// the record read before: false when the input changed or went meanwhile,
// a live coordinator keeps it now, or ctx ended during the runner's check
// (what it found is unknown); the input is then left as it is.
func settleLocked(ctx context.Context, t Turn, in Input, lease *os.File) (Outcome, bool) {
	now, err := LoadInput(t.Home, in.ID)
	if err != nil || now.State != in.State || now.UpdatedAt != in.UpdatedAt || active(now) || ctx.Err() != nil {
		return Outcome{}, false
	}
	in = now
	if in.SinceLines == nil {
		return settleUnstarted(t, in), true
	}
	rec, err := reconcileLocked(ctx, t, in, lease)
	if ctx.Err() != nil {
		return Outcome{}, false
	}
	return settle(t, in, rec, err, in.State == StateRecorded || in.Rerun), true
}

// Reconcile finds out what happened to a kept input whose attempt ended
// without a saved outcome (pending or ambiguous), with runner (or the one
// it was taken with), under the thread's run lease. It never runs a turn;
// it may save the turn's failure after its saved message. Calling it
// again changes nothing more. The thread alone never shows a turn
// answered (a completed turn writes no end line), so a turn whose last line
// is an answer stays ambiguous: check the thread, then Discard. An input a
// live coordinator keeps pending is refused: it may still run.
func Reconcile(ctx context.Context, t Turn, id string) (Outcome, error) {
	in, err := LoadInput(t.Home, id)
	if err != nil {
		return Outcome{}, err
	}
	if in.State == StateNotStarted {
		return Outcome{Result: NotStarted, Reason: in.Reason, Input: in.ID}, nil
	}
	if active(in) {
		return Outcome{}, fmt.Errorf("input %s is still active: coordinator process %d keeps it pending", id, in.Owner)
	}
	if t.Runner == "" {
		t.Runner = in.Runner
	}
	lease, err := lockLease(t.Home, in.ThreadID)
	if err != nil {
		return Outcome{}, fmt.Errorf("thread %s: %w", in.ThreadID, err)
	}
	defer releaseLease(lease)
	out, ok := settleLocked(ctx, t, in, lease)
	if !ok {
		return Outcome{}, fmt.Errorf("input %s changed while it was reconciled, or the reconcile stopped; look at it again", id)
	}
	return out, nil
}
