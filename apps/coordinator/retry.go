//go:build unix

package coordinator

import (
	"errors"
	"fmt"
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
// ambiguous): that is a visible refusal, never a replay. t is the rerun
// request; the returned Turn is the input's.
func (s *Server) retryTarget(t Turn) (Turn, Input, error) {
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
		return t, Input{}, codedError{"not_found", fmt.Sprintf("thread %s has no failed message kept by this coordinator, so there is nothing to retry", t.ThreadID)}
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
