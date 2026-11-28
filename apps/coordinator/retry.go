//go:build unix

package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// codedError is a submit refusal with the engine socket's error code.
type codedError struct{ code, message string }

func (e codedError) Error() string { return e.message }

func coordinatorError(err error) map[string]any {
	var coded codedError
	if errors.As(err, &coded) {
		return errorReply(coded.code, "%s", coded.message)
	}
	return errorReply("invalid", "%v", err)
}

// retryTarget is what a rerun submit (the bot's and the chat TUI's Try
// again) runs: the thread's newest kept input. A recorded one (its message
// saved, its turn failed) is answered again without a new message, after
// the runner confirms under the lease that it is still the thread's last
// message without an answer (Retry). A not_started one (its message never
// saved) is sent as the new message it always was, so a retry never
// answers an older message. Nothing runs when the thread has an input
// whose outcome is unknown (pending from a coordinator that stopped, or
// ambiguous): that is a visible refusal, never a replay. A thread with no
// kept input (its failure saved by another run, such as the engine service
// before a switch) reruns its persisted history, as the engine service
// does, after the same check (historyRerun). t is the rerun request; the
// returned Turn is the input's.
func (s *Server) retryTarget(t Turn, lease *os.File) (Turn, Input, error) {
	all, err := Inputs(s.Home)
	if err != nil {
		return t, Input{}, codedError{"conflict", fmt.Sprintf("the kept inputs cannot all be read, so a retry cannot tell what thread %s holds: %v", t.ThreadID, err)}
	}
	var mine []Input
	for _, in := range all {
		if in.ThreadID == t.ThreadID {
			mine = append(mine, in)
		}
	}
	for _, in := range mine {
		if in.State == StatePending || in.State == StateAmbiguous {
			reason := in.Reason
			if in.State == StatePending {
				reason = "the coordinator stopped during its turn"
			}
			return t, Input{}, codedError{"conflict", fmt.Sprintf("thread %s has a message whose outcome is unknown (input %s, %s: %s), so nothing is retried on its own; reconcile it (zdx-go coordinator reconcile %s) or discard it", t.ThreadID, in.ID, in.State, reason, in.ID)}
		}
	}
	if len(mine) == 0 {
		return s.historyRerun(t, lease)
	}
	in := mine[len(mine)-1]
	if in.Profile {
		return t, Input{}, codedError{"invalid", fmt.Sprintf("thread %s is a persistent-profile thread; its turns are never rerun", t.ThreadID)}
	}
	if in.Client != t.Client || (in.Route == nil) != (t.Route == nil) {
		return t, Input{}, codedError{"invalid", fmt.Sprintf("the failed message of thread %s came from another client (%s); retry it there", t.ThreadID, in.Client)}
	}
	t.Root, t.Route, t.Client, t.Text, t.Images, t.Rerun = in.Root, in.Route, in.Client, in.Text, in.Images, false
	if in.State == StateRecorded {
		t.Rerun, t.Text, t.Images = true, "", nil
	}
	if err := t.validate(); err != nil {
		return t, Input{}, err
	}
	in.Runner = t.Runner
	return t, in, nil
}

// historyRerun is the rerun of a thread this coordinator kept no input
// for: the runner names its last user message and the lines before it
// (`coordinator_last_user_message`), kept as a recorded input, so the
// rerun runs only once reconcile-turn confirms under the lease that the
// message is still the thread's last and has no answer (a failure or an
// interruption saved after it, or no outcome, which it saves). That check
// runs first here, under lease (the thread's, taken for the rerun), so a
// thread it refuses keeps nothing. A missing thread is `not_found`, as in
// the engine service. Unlike the engine service, a last message that has
// an answer is not answered again (`invalid`).
func (s *Server) historyRerun(t Turn, lease *os.File) (Turn, Input, error) {
	line, _ := json.Marshal(map[string]any{"op": "coordinator_last_user_message", "thread_id": t.ThreadID})
	reply, err := s.runThreadOp(context.Background(), line, nil, false)
	if err != nil {
		return t, Input{}, codedError{"internal", err.Error()}
	}
	var answer struct {
		Reply      string  `json:"reply"`
		Code       *string `json:"code"`
		Message    string  `json:"message"`
		SinceLines *int    `json:"since_lines"`
		Text       string  `json:"text"`
	}
	if json.Unmarshal(reply, &answer) != nil {
		return t, Input{}, codedError{"internal", "the runner's answer cannot be read"}
	}
	if answer.Reply != "last_user_message" || answer.SinceLines == nil || answer.Text == "" {
		code := "invalid"
		if answer.Code != nil {
			code = *answer.Code
		}
		return t, Input{}, codedError{code, answer.Message}
	}
	id, err := newID()
	if err != nil {
		return t, Input{}, err
	}
	stamp := now()
	in := Input{ID: id, ThreadID: t.ThreadID, Root: t.Root, Client: t.Client, Route: t.Route, Text: answer.Text,
		State: StateRecorded, Reason: "a rerun of the thread's saved history", Runner: t.Runner, SinceLines: answer.SinceLines,
		Rerun: true, Owner: os.Getpid(), CreatedAt: stamp, UpdatedAt: stamp}
	if lease == nil {
		return t, Input{}, codedError{"conflict", fmt.Sprintf("thread '%s' has a turn running elsewhere; only one run may write a thread at a time", t.ThreadID)}
	}
	rec, err := reconcileLocked(context.Background(), t, in, lease)
	switch {
	case err != nil:
		return t, Input{}, codedError{"internal", "could not check the thread for a rerun: " + err.Error()}
	case !rec.LastUser || (rec.State != recFailed && rec.State != recInterrupted):
		return t, Input{}, codedError{"invalid", fmt.Sprintf("thread %s has no failed or interrupted last message to answer again (%s)", t.ThreadID, rerunRefusal(rec))}
	}
	if err := save(t.Home, in); err != nil {
		return t, Input{}, fmt.Errorf("keep the rerun input: %w", err)
	}
	t.Rerun, t.Text, t.Images = true, "", nil
	if err := t.validate(); err != nil {
		_ = remove(t.Home, in.ID)
		return t, Input{}, err
	}
	return t, in, nil
}

func rerunRefusal(rec Reconciled) string {
	switch {
	case !rec.LastUser:
		return "a later message follows it"
	case rec.Reason != "":
		return rec.Reason
	}
	return "its turn " + rec.State
}
