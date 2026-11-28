//go:build unix

package coordinator

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
)

// The chat client against the server and a real runner: two turns of one
// thread, each streamed and saved; the turn's turn_finished arrives only
// once its answer is in the thread file, and turn_ended after it. An
// editor (acp) submit gets the editor layer. Nothing is kept.
func TestRealServerChatRoundTrip(t *testing.T) {
	runner := realRunner(t)
	h := newRealHome(t, nil)
	_, c := served(t, h.fixture, runner, h.env)
	ctx := context.Background()
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"MSG-1", "MSG-2"} {
		if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	answers := 0
	var finals []string
	timeout := time.After(60 * time.Second)
	for ended := 0; ended < 2; {
		select {
		case ev, ok := <-sub.Events:
			if !ok {
				t.Fatalf("closed: %v", sub.Err())
			}
			switch ev.Type {
			case chat.EventAgent:
				a, _ := ev.Agent()
				if a.Type == "turn_finished" {
					finals = append(finals, a.Status.Status+":"+a.FinalText)
					// Saved before it is streamed.
					if n := strings.Count(h.threadBytes(), `"role":"assistant"`); n != answers+1 {
						t.Fatalf("turn_finished before its answer was saved (%d answers on disk)", n)
					}
					answers++
				}
			case chat.EventTurnEnded:
				if len(finals) != ended+1 {
					t.Fatalf("turn_ended before turn_finished: %v", finals)
				}
				ended++
			}
		case <-timeout:
			t.Fatal("timed out")
		}
	}
	if strings.Join(finals, "|") != "completed:ANSWER-1|completed:ANSWER-2" {
		t.Fatalf("finals %v", finals)
	}
	want := "user:MSG-1|assistant:ANSWER-1|user:MSG-2|assistant:ANSWER-2"
	if got := strings.Join(h.saved(), "|"); got != want {
		t.Fatalf("saved %q", got)
	}
	h.mu.Lock()
	second := h.requests[1]
	h.mu.Unlock()
	if !strings.Contains(second, "ANSWER-1") || !strings.Contains(second, "TUI") {
		t.Fatal("the second request lacks the first turn or the chat layer")
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "editor-1", Text: "MSG-ACP", ACP: true}); err != nil {
		t.Fatal(err)
	}
	for h.count() < 3 {
		time.Sleep(20 * time.Millisecond)
	}
	h.mu.Lock()
	third := h.requests[2]
	h.mu.Unlock()
	if !strings.Contains(third, "Agent Client Protocol") {
		t.Fatal("an editor submit did not get the editor layer")
	}
	for {
		if turn, _ := c.RunningTurn(ctx, "editor-1"); turn == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 {
		t.Fatalf("kept %+v", inputs)
	}
}

// Cancel through the chat client while the real runner waits for its model:
// the runner saves the turn interrupted, the stream says so, and the next
// message runs on the same thread.
func TestRealServerCancel(t *testing.T) {
	runner := realRunner(t)
	release := make(chan struct{})
	h := newRealHome(t, func(n int) {
		if n == 1 {
			select {
			case <-release:
			case <-time.After(20 * time.Second):
			}
		}
	})
	defer close(release)
	_, c := served(t, h.fixture, runner, h.env)
	ctx := context.Background()
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "MSG-SLOW"}); err != nil {
		t.Fatal(err)
	}
	for h.count() < 1 {
		time.Sleep(20 * time.Millisecond)
	}
	if err := c.Cancel(ctx, "thread-1", false); err != nil {
		t.Fatal(err)
	}
	var status string
	for _, ev := range collect(t, sub, 1) {
		if a, _ := ev.Agent(); a.Type == "turn_finished" {
			status = a.Status.Status
		}
	}
	if status != "interrupted" {
		t.Fatalf("status %q", status)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "MSG-NEXT"}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	saved := strings.Join(h.saved(), "|")
	if !strings.HasPrefix(saved, "user:MSG-SLOW|") || !strings.HasSuffix(saved, "user:MSG-NEXT|assistant:ANSWER-2") {
		t.Fatalf("saved %q", saved)
	}
	if !strings.Contains(h.threadBytes(), `"type":"interrupted"`) {
		t.Fatal("the cancelled turn saved no interruption")
	}
}

// A Rust engine service on the same home refuses to start while the
// server runs (the server holds run/engine.pid).
func TestRealServerKeepsRustEngineOff(t *testing.T) {
	runner := realRunner(t)
	h := newRealHome(t, nil)
	served(t, h.fixture, runner, h.env)
	cmd := exec.Command(runner, "--root", h.root, "engine", "serve")
	cmd.Env = append(append([]string(nil), h.env...), "ZDX_HOME="+h.home)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "already running") {
		t.Fatalf("zdx engine serve: %v %s", err, out)
	}
}
