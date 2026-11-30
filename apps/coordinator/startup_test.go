//go:build unix

package coordinator

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
)

// deadPID is the id of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// A server that starts settles the pending inputs stopped coordinators
// left, as `reconcile` would, and nothing else: no turn runs again on its
// own, nothing kept is dropped, and inputs that may still be active are
// not touched. An input never started becomes not_started; a steered one
// ambiguous; one whose runner got the go is reconciled by the runner
// under the thread's lease (here: recorded). An input of a live process, a
// record without an owner, one whose thread another run holds, and the
// ones already settled stay as they were (the held thread waits for its
// lease once, then keeps all of its inputs pending). While its thread is reconciled,
// a rerun is refused busy and a new message waits, then runs.
func TestServerReconcilesInputsLeftByStoppedCoordinators(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dead := deadPID(t)
	live := exec.Command("/bin/sleep", "60")
	if err := live.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = live.Process.Kill(); _ = live.Wait() })
	zero := 0
	stamp := now()
	left := map[string]Input{
		"a1": {ThreadID: "thread-a", State: StatePending, Owner: dead},
		"b1": {ThreadID: "thread-b", State: StatePending, Owner: dead, Steered: true},
		"c1": {ThreadID: "thread-c", State: StatePending, Owner: dead, SinceLines: &zero},
		"d1": {ThreadID: "thread-d", State: StatePending, Owner: live.Process.Pid, SinceLines: &zero},
		"e1": {ThreadID: "thread-e", State: StatePending, Owner: dead, SinceLines: &zero},
		"e2": {ThreadID: "thread-e", State: StatePending, Owner: dead},
		"g1": {ThreadID: "thread-g", State: StatePending, SinceLines: &zero},
		"h1": {ThreadID: "thread-h", State: StateAmbiguous, Owner: dead, Reason: "kept"},
		"h2": {ThreadID: "thread-h", State: StateRecorded, Owner: dead, Reason: "kept", SinceLines: &zero},
	}
	for id, in := range left {
		in.ID, in.Root, in.Client, in.Text, in.Runner, in.CreatedAt, in.UpdatedAt = id, f.root, "chat", "hello", "/nonexistent", stamp, stamp
		if err := save(f.home, in); err != nil {
			t.Fatal(err)
		}
	}
	held, err := lockLease(f.home, "thread-e")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLease(held)

	runner := f.runnerWith(echoRunner, `sed -n '/^--thread$/{n;p;}' "$DIR/rargs" >> "$DIR/rlog"
sleep 1
`+reconciled("failed", true, true, 2))
	_, c := served(t, f, runner, []string{"PATH=/usr/bin:/bin"})
	ctx := context.Background()
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-c", Rerun: true}); err == nil || !strings.Contains(err.Error(), "has work") {
		t.Fatalf("a rerun while the thread is reconciled: %v", err)
	}
	sub, err := c.Subscribe(ctx, "thread-c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-c", Text: "next"}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	if !f.exists("rlog") || f.read("log") != "start next\nend next\n" {
		t.Fatalf("the new message did not wait for the reconcile: rlog %v, log %q", f.exists("rlog"), f.read("log"))
	}
	// One wait for the thread, not one per input.
	for deadline := time.Now().Add(StartupLeaseWait + 2*time.Second); ; {
		report, _ := raw(t, f.home, `{"op":"status","thread_id":"thread-e"}`)["report"].(map[string]any)
		if threads, _ := report["threads"].([]any); len(threads) == 1 && threads[0].(map[string]any)["settled"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("thread-e never settled")
		}
		time.Sleep(50 * time.Millisecond)
	}

	if got := strings.TrimSpace(f.read("rlog")); got != "thread-c" {
		t.Fatalf("the runner reconciled %q", got)
	}
	want := map[string]string{"a1": StateNotStarted, "b1": StateAmbiguous, "c1": StateRecorded, "d1": StatePending,
		"e1": StatePending, "e2": StatePending, "g1": StatePending, "h1": StateAmbiguous, "h2": StateRecorded}
	inputs, err := Inputs(f.home)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, in := range inputs {
		got[in.ID] = in.State
		if strings.HasPrefix(in.ID, "h") && in.Reason != "kept" {
			t.Fatalf("a settled input changed: %+v", in)
		}
	}
	for id, state := range want {
		if got[id] != state {
			t.Errorf("%s: %q, want %q", id, got[id], state)
		}
	}
	if len(got) != len(want) {
		t.Errorf("kept %v", got)
	}
	if strings.Contains(f.read("log"), "hello") {
		t.Fatalf("a left input ran again: %q", f.read("log"))
	}
	if _, err := os.Stat(threadFile(f.home, "thread-a")); err == nil {
		t.Fatal("a thread was written")
	}
}

// A server stopped while it reconciles at start stops at once: the runner
// is stopped, and the input stays pending (what it found is unknown), for
// the next start.
func TestServerStoppedDuringItsStartupReconcileKeepsTheInputPending(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	zero := 0
	stamp := now()
	in := Input{ID: "c1", ThreadID: "thread-c", Root: f.root, Client: "chat", Text: "hello", State: StatePending,
		Runner: "/nonexistent", Owner: deadPID(t), SinceLines: &zero, CreatedAt: stamp, UpdatedAt: stamp}
	if err := save(f.home, in); err != nil {
		t.Fatal(err)
	}
	runner := f.runnerWith(echoRunner, "touch \"$DIR/reconciling\"\nsleep 30\n"+reconciled("failed", true, true, 2))
	_, _, stop := startServer(t, f, runner, []string{"PATH=/usr/bin:/bin"})
	for i := 0; i < 1000 && !f.exists("reconciling"); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if !f.exists("reconciling") {
		t.Fatal("the startup reconcile never started")
	}
	start := time.Now()
	stop()
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("stopping waited %v for the reconcile", waited)
	}
	kept, err := LoadInput(f.home, "c1")
	if err != nil || kept.State != StatePending || kept.UpdatedAt != stamp {
		t.Fatalf("%+v %v", kept, err)
	}
	f.clean()
}

// Settling uses the record as it is on disk under the lease, not the copy
// read before: a steer marked meanwhile (same state and time) is settled
// ambiguous, never not_started.
func TestSettleUsesTheRecordOnDisk(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	stamp := now()
	read := Input{ID: "s1", ThreadID: "thread-1", Root: f.root, Client: "chat", Text: "hello", State: StatePending,
		Runner: "/absent", Owner: deadPID(t), CreatedAt: stamp, UpdatedAt: stamp}
	marked := read
	marked.Steered = true
	if err := save(f.home, marked); err != nil {
		t.Fatal(err)
	}
	lease, err := lockLease(f.home, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLease(lease)
	out, ok := settleLocked(context.Background(), Turn{Home: f.home}, read, lease)
	if !ok || out.Result != Ambiguous {
		t.Fatalf("%+v %v", out, ok)
	}
}
