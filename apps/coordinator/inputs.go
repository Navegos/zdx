package coordinator

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Input states. An input is written as StatePending before anything runs
// and removed once its turn is saved with an answer or an outcome the
// runner reported; any other end keeps it.
const (
	// StatePending: an attempt was under way. Read later, the coordinator
	// stopped mid-attempt: Reconcile finds out what the thread holds.
	StatePending = "pending"
	// StateNotStarted: the message is not in the thread and nothing of its
	// turn ran. Retry sends it as a new message.
	StateNotStarted = "not_started"
	// StateRecorded: the message is in the thread (the runner saved it),
	// and its turn ended without an answer: a failure or an interruption
	// is saved after it. Part of the turn (model requests, tools) may have
	// run, so it is never run again on its own; Retry with rerun answers
	// the saved message, without sending it again.
	StateRecorded = "recorded"
	// StateAmbiguous: the thread does not say what happened (a runner that
	// skipped the check or cannot reconcile, a cut or unreadable thread
	// line). Reconcile again with a runner that can, or Discard.
	StateAmbiguous = "ambiguous"
)

// Input is one message the coordinator took, kept until a runner saved its
// turn. The file holds the user's text, so only the user can read it.
type Input struct {
	ID       string `json:"id"`
	ThreadID string `json:"thread_id"`
	Root     string `json:"root"`
	Client   string `json:"client"`
	Route    *Route `json:"route,omitempty"`
	// Profile: a persistent-profile (orchestrator) thread's input.
	Profile bool   `json:"profile,omitempty"`
	Text    string `json:"text"`
	// Images are the message's inline images, kept so a message that never
	// ran is sent again whole.
	Images []json.RawMessage `json:"images,omitempty"`
	State  string            `json:"state"`
	Reason string            `json:"reason,omitempty"`
	Runner string            `json:"runner"`
	// SinceLines is the thread file's line count when the attempt that may
	// record the message started (taken under the run lease, before the
	// runner starts): the message, once saved, is the first user message
	// after it. Absent: no runner was started for the input yet.
	SinceLines *int `json:"since_lines,omitempty"`
	// Rerun: the last attempt answered the saved message (no new message).
	Rerun bool `json:"rerun,omitempty"`
	// Steered: the message was given to another input's running turn (its
	// steer file) and has no attempt of its own since. That runner may
	// have added it to the thread, which keeps only its text, so a pending
	// steered input without SinceLines is ambiguous, not not_started.
	Steered bool `json:"steered,omitempty"`
	// Owner is the process id of the coordinator that last kept the input
	// pending. A pending input whose owner no longer runs is one a stopped
	// coordinator left (reconciled when a server starts); 0 is a record
	// from before the field, which only `reconcile` settles.
	Owner     int    `json:"owner,omitempty"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// Retryable reports whether Input can be submitted again without
// accepting that its turn may run twice.
func (in Input) Retryable() bool { return in.State == StateNotStarted }

func inputsDir(home string) string {
	return filepath.Join(home, "state", "coordinator", "inputs")
}

func inputPath(home, id string) string {
	return filepath.Join(inputsDir(home), id+".json")
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// save writes in atomically (temp file, then rename), mode 0600.
func save(home string, in Input) error {
	dir := inputsDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".input-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), inputPath(home, in.ID))
}

// LoadInput reads one kept input.
func LoadInput(home, id string) (Input, error) {
	if !validName(id) {
		return Input{}, fmt.Errorf("invalid input id %q", id)
	}
	data, err := os.ReadFile(inputPath(home, id))
	if err != nil {
		return Input{}, err
	}
	var in Input
	if err := json.Unmarshal(data, &in); err != nil {
		return Input{}, fmt.Errorf("read input %s: %w", id, err)
	}
	return in, nil
}

// Inputs lists the kept inputs, oldest first. A damaged file is reported
// in the error and skipped.
func Inputs(home string) ([]Input, error) {
	entries, err := os.ReadDir(inputsDir(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Input
	var errs []error
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || filepath.Ext(name) != ".json" || name[0] == '.' {
			continue
		}
		in, err := LoadInput(home, name[:len(name)-len(".json")])
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, errors.Join(errs...)
}

// Discard drops a kept input. It changes no thread.
func Discard(home, id string) error {
	if !validName(id) {
		return fmt.Errorf("invalid input id %q", id)
	}
	if _, err := LoadInput(home, id); err != nil {
		return err
	}
	return remove(home, id)
}

func remove(home, id string) error {
	err := os.Remove(inputPath(home, id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
