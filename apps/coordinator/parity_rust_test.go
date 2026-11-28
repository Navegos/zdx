//go:build unix

package coordinator

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
)

// A rerun of a thread whose failure another run saved (the engine service
// before a switch): no input of this coordinator's names it, so it reruns
// the persisted history after the same check. The saved message is
// answered once, no new message is saved, and nothing is kept after. A
// second rerun (the message now has an answer) is refused and keeps
// nothing, and a thread that does not exist is not_found.
func TestRealServerRerunsAFailureAnotherRunSaved(t *testing.T) {
	runner := realRunner(t)
	h := newRealHome(t, nil)
	_, c := served(t, h.fixture, runner, h.env)
	ctx := context.Background()
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "MSG-1"}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	waitIdle(t, h, "thread-1")
	f, err := os.OpenFile(threadFile(h.home, "thread-1"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	f.WriteString(`{"type":"message","role":"user","text":"MSG-2","ts":"` + stamp + `"}` + "\n" +
		`{"type":"notice","kind":"turn_failed","message":"synthetic failure saved by another run","ts":"` + stamp + `"}` + "\n")
	f.Close()

	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Rerun: true}); err != nil {
		t.Fatalf("rerun: %v", err)
	}
	collect(t, sub, 1)
	waitIdle(t, h, "thread-1")
	want := "user:MSG-1|assistant:ANSWER-1|user:MSG-2|notice:turn_failed|assistant:ANSWER-2"
	if got := strings.Join(h.saved(), "|"); got != want {
		t.Fatalf("saved %q, want %q", got, want)
	}
	if !strings.Contains(h.lastUserOfLastRequest(), "MSG-2") {
		t.Fatal("the rerun did not answer the saved message")
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 {
		t.Fatalf("kept %+v", inputs)
	}

	_, err = c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Rerun: true})
	if err == nil || !strings.Contains(err.Error(), "no failed or interrupted last message") {
		t.Fatalf("a rerun of an answered thread: %v", err)
	}
	if h.count() != 2 {
		t.Fatalf("model requests %d, want 2", h.count())
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 {
		t.Fatalf("a refused rerun kept %+v", inputs)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "never-written", Rerun: true}); err == nil || !strings.Contains(err.Error(), "needs an existing thread") {
		t.Fatalf("a rerun of a missing thread: %v", err)
	}
}

// A chat submit, and a rerun, on a thread another run holds are refused
// at once with the lease's conflict, keep nothing and start no runner;
// once it is free the message runs.
func TestRealServerRefusesAThreadAnotherRunHolds(t *testing.T) {
	runner := realRunner(t)
	h := newRealHome(t, nil)
	_, c := served(t, h.fixture, runner, h.env)
	ctx := context.Background()
	lease, err := lockLease(h.home, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []chat.SubmitRequest{{ThreadID: "thread-1", Text: "MSG-1"}, {ThreadID: "thread-1", Rerun: true}} {
		_, err := c.Submit(ctx, req)
		if err == nil || !strings.Contains(err.Error(), "thread 'thread-1' has a turn running elsewhere") {
			t.Fatalf("%+v: %v", req, err)
		}
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 || h.count() != 0 {
		t.Fatalf("kept %+v, %d model requests", inputs, h.count())
	}
	lease.Close()
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "MSG-1"}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	if got := strings.Join(h.saved(), "|"); got != "user:MSG-1|assistant:ANSWER-1" {
		t.Fatalf("saved %q", got)
	}
}
