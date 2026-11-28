package bot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// edited reports whether a message was edited to text.
func (r *realRust) edited(text string) bool {
	for _, e := range r.tg.of("editMessageText") {
		if e.body["text"] == text {
			return true
		}
	}
	return false
}

func (r *realRust) request(n int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests[n]
}

func count(texts []string, part string) int {
	n := 0
	for _, s := range texts {
		if strings.Contains(s, part) {
			n++
		}
	}
	return n
}

// A message sent while the turn runs a tool joins that turn at its next
// safe point (Added to the running turn): the next model request carries
// it, the turn answers once, and the thread saves it once. A `/queue`
// message sent meanwhile is not steered: it runs as the next turn, after
// the first reply.
func TestRealRustSteerJoinsTheRunningTurnAndQueueWaits(t *testing.T) {
	r := startRealRust(t, func(ctx context.Context, n int, w http.ResponseWriter) {
		if n == 0 {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, sseToolUse("toolu_wait", "Bash", `{"command":"sleep 3","description":"Wait a moment"}`))
			return
		}
		if n == 1 {
			answer("STEERED-ANSWER")(ctx, n, w)
			return
		}
		answer("QUEUED-ANSWER")(ctx, n, w)
	})
	r.h.Dispatch(context.Background(), userMessage(t, 42, "run the tool"))
	r.waitFor("the first model request", 20*time.Second, func() bool { return r.modelRequests() == 1 })
	time.Sleep(300 * time.Millisecond)
	r.h.Dispatch(context.Background(), userMessage(t, 43, "STEER-NOTE please"))
	r.waitFor("the steer ack", 10*time.Second, func() bool { return r.sent(AckPending) })
	r.h.Dispatch(context.Background(), userMessage(t, 44, "/queue LATE-NOTE"))
	r.waitFor("the steer added", 20*time.Second, func() bool { return r.edited(AckAdded) })
	r.waitFor("both answers", 30*time.Second, func() bool { return r.sent("STEERED-ANSWER") && r.sent("QUEUED-ANSWER") })
	r.waitFor("settled", 20*time.Second, func() bool { return r.settled(realThread) })
	r.h.Wait()

	if n := r.modelRequests(); n != 3 {
		t.Fatalf("model requests: %d", n)
	}
	steered := r.request(1)
	if !strings.Contains(steered, "STEER-NOTE") || strings.Contains(steered, "LATE-NOTE") {
		t.Fatalf("the steer joins the first turn, the queued message does not:\n%.2000s", steered)
	}
	if _, text, _ := lastTurn(r.request(2)); !strings.Contains(text, "LATE-NOTE") {
		t.Fatalf("the queued message is the next turn's: %q", text)
	}
	users := r.messages("user")
	if count(users, "STEER-NOTE") != 1 || count(users, "LATE-NOTE") != 1 || count(users, "run the tool") != 1 {
		t.Fatalf("each message is saved once: %q", users)
	}
	if n, m := len(r.sendsOf("STEERED-ANSWER")), len(r.sendsOf("QUEUED-ANSWER")); n != 1 || m != 1 {
		t.Fatalf("each answer is sent once: %d %d", n, m)
	}
	first, second := -1, -1
	for i, c := range r.tg.of("sendMessage") {
		s, _ := c.body["text"].(string)
		if strings.Contains(s, "STEERED-ANSWER") {
			first = i
		}
		if strings.Contains(s, "QUEUED-ANSWER") {
			second = i
		}
	}
	if first < 0 || second < first {
		t.Fatalf("the first turn's reply comes first: %d %d", first, second)
	}
	if d := r.deliveries(); len(d) != 4 {
		t.Fatalf("two turns, a pending and a final record each: %+v", d)
	}
	r.requireRunner(realThread, 2)
}

// A steer still waiting for a safe point when the turn is cancelled is
// not added (Not added: the turn was cancelled): it is never saved and
// never runs.
func TestRealRustCancelDropsAnUnreadSteer(t *testing.T) {
	r := startRealRust(t, func(ctx context.Context, n int, w http.ResponseWriter) {
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Second):
		}
	})
	r.h.Dispatch(context.Background(), userMessage(t, 42, "a long task"))
	r.waitFor("the model request", 20*time.Second, func() bool { return r.modelRequests() == 1 })
	r.h.Dispatch(context.Background(), userMessage(t, 43, "NEVER-NOTE"))
	r.waitFor("the steer ack", 10*time.Second, func() bool { return r.sent(AckPending) })
	r.h.HandleCallback(context.Background(), tap(t, "cancel:-100:42", 1, ""))
	r.waitFor("cancelled", 20*time.Second, func() bool { return r.edited(StatusCancelled) })
	r.waitFor("not added", 20*time.Second, func() bool { return r.edited(AckNotAdd) })
	r.waitFor("settled", 20*time.Second, func() bool { return r.settled(realThread) })
	r.h.Wait()
	time.Sleep(500 * time.Millisecond)
	if n := r.modelRequests(); n != 1 {
		t.Fatalf("the dropped steer never runs: %d requests", n)
	}
	if users := r.messages("user"); count(users, "NEVER-NOTE") != 0 || len(users) != 1 {
		t.Fatalf("the dropped steer is not saved: %q", users)
	}
	if len(r.deliveries()) != 0 {
		t.Fatal("a cancelled turn delivers nothing")
	}
	r.requireRunner(realThread, 1)
	if r.coordinator != "" {
		if kept := r.keptInputs(); len(kept) != 0 {
			t.Fatalf("an interrupted turn and a dropped steer keep no input: %+v", kept)
		}
	}
}

// Try again answers the failed message, not an earlier one: the retried
// request ends with the newer message, no message is saved twice, and only
// the answered turns deliver.
func TestRealRustRetryAnswersTheLatestMessage(t *testing.T) {
	r := startRealRust(t, func(ctx context.Context, n int, w http.ResponseWriter) {
		switch n {
		case 0:
			answer("OLDER-ANSWER")(ctx, n, w)
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"synthetic refusal"}}`)
		default:
			answer("RETRIED-ANSWER")(ctx, n, w)
		}
	})
	r.h.Dispatch(context.Background(), userMessage(t, 42, "OLDER message"))
	r.waitFor("the first answer", 20*time.Second, func() bool { return r.sent("OLDER-ANSWER") })
	r.waitFor("settled", 10*time.Second, func() bool { return r.settled(realThread) })
	r.h.Dispatch(context.Background(), userMessage(t, 43, "NEWER message"))
	r.waitFor("retry button", 20*time.Second, func() bool { return r.sent(RetryPrompt) })
	r.waitFor("settled", 10*time.Second, func() bool { return r.settled(realThread) })
	r.h.HandleCallback(context.Background(), tap(t, RetryGo, lastMessageID(r.tg), ""))
	r.waitFor("retried answer", 20*time.Second, func() bool { return r.sent("RETRIED-ANSWER") })
	r.waitFor("settled", 10*time.Second, func() bool { return r.settled(realThread) })
	r.h.Wait()

	if n := r.modelRequests(); n != 3 {
		t.Fatalf("model requests: %d", n)
	}
	if role, text, _ := lastTurn(r.request(2)); role != "user" || !strings.Contains(text, "NEWER message") {
		t.Fatalf("the retry answers the newer message: %s %q", role, text)
	}
	users := r.messages("user")
	if len(users) != 2 || count(users, "OLDER message") != 1 || count(users, "NEWER message") != 1 {
		t.Fatalf("no message is saved twice: %q", users)
	}
	if d := r.deliveries(); len(d) != 4 {
		t.Fatalf("the two answered turns deliver: %+v", d)
	}
	r.requireRunner(realThread, 3)
	if r.coordinator != "" {
		if kept := r.keptInputs(); len(kept) != 0 {
			t.Fatalf("an answered retry keeps no input: %+v", kept)
		}
	}
}

// keptInputs are the Go coordinator's kept inputs of realThread.
func (r *realRust) keptInputs() []map[string]any {
	dir := filepath.Join(r.home, "state", "coordinator", "inputs")
	entries, _ := os.ReadDir(dir)
	var out []map[string]any
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		var in map[string]any
		if err == nil && json.Unmarshal(data, &in) == nil && in["thread_id"] == realThread {
			out = append(out, in)
		}
	}
	return out
}

// Go coordinator only: a thread with a message whose outcome is unknown
// (an ambiguous kept input, written here as a runner that stopped would
// leave it) refuses Try again visibly, and runs and changes nothing.
func TestRealRustRetryRefusesAnAmbiguousThread(t *testing.T) {
	r := startRealRust(t, func(ctx context.Context, n int, w http.ResponseWriter) {
		if n == 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"synthetic refusal"}}`)
			return
		}
		answer("NEVER-RETRIED")(ctx, n, w)
	})
	if r.coordinator == "" {
		t.Skip("the kept-input store is the Go coordinator's")
	}
	r.h.Dispatch(context.Background(), userMessage(t, 42, "please fail"))
	r.waitFor("retry button", 20*time.Second, func() bool { return r.sent(RetryPrompt) })
	r.waitFor("settled", 10*time.Second, func() bool { return r.settled(realThread) })
	before := r.keptInputs()
	if len(before) != 1 || before[0]["state"] != "recorded" {
		t.Fatalf("the failed message is kept recorded: %+v", before)
	}
	ambiguous, _ := json.Marshal(map[string]any{
		"id": "0000000000000000000000000000abcd", "thread_id": realThread, "root": r.root, "client": "service",
		"route": map[string]any{"chat": -100, "topic": 5}, "text": "an earlier message", "state": "ambiguous",
		"reason": "the runner stopped and the thread does not say", "runner": "/nonexistent",
		"since_lines": 0, "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z",
	})
	if err := os.WriteFile(filepath.Join(r.home, "state", "coordinator", "inputs", "0000000000000000000000000000abcd.json"), ambiguous, 0o600); err != nil {
		t.Fatal(err)
	}
	r.h.HandleCallback(context.Background(), tap(t, RetryGo, lastMessageID(r.tg), ""))
	r.waitFor("the refusal", 20*time.Second, func() bool { return r.sent("outcome is unknown") || r.sentContaining("outcome is unknown") })
	r.h.Wait()
	time.Sleep(500 * time.Millisecond)
	if n := r.modelRequests(); n != 1 || r.sent("NEVER-RETRIED") {
		t.Fatalf("nothing runs: %d requests", n)
	}
	if users := r.messages("user"); len(users) != 1 {
		t.Fatalf("no message is saved: %q", users)
	}
	after := r.keptInputs()
	if len(after) != 2 {
		t.Fatalf("both inputs stay kept: %+v", after)
	}
	r.requireRunner(realThread, 1)
}

// sentContaining reports whether a sendMessage text contains part.
func (r *realRust) sentContaining(part string) bool {
	for _, c := range r.tg.of("sendMessage") {
		if s, _ := c.body["text"].(string); strings.Contains(s, part) {
			return true
		}
	}
	return false
}
