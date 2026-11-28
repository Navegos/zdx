//go:build unix

package coordinator

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

func sseTool(id, name string, input map[string]any) string {
	partial, _ := json.Marshal(input)
	quoted, _ := json.Marshal(string(partial))
	return `event: message_start
data: {"type":"message_start","message":{"id":"t","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` + string(quoted) + `}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`
}

// A real runner whose first turn starts a `background: true` command: the
// turn is saved and the runner waits for the command, but the thread's
// next turn runs and is saved meanwhile (the runner closed its lease
// before "persisted"); the first runner exits once the command ends.
func TestRealServerNextTurnDoesNotWaitForABackgroundCommand(t *testing.T) {
	runner := realRunner(t)
	f := newFixture(t)
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		n++
		k := n
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if k == 1 {
			io.WriteString(w, sseTool("toolu_bg", "Bash", map[string]any{"command": "sleep 6; echo BG-DONE", "description": "Wait in the background", "background": true}))
			return
		}
		io.WriteString(w, sse("ANSWER-"+strconv.Itoa(k)))
	}))
	t.Cleanup(srv.Close)
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("model = \"anthropic:claude-sonnet-5\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + f.dir, "TMPDIR=" + os.TempDir(), "ANTHROPIC_API_KEY=test-api-key", "ANTHROPIC_BASE_URL=" + srv.URL}
	s, c := served(t, f, runner, env)
	ctx := context.Background()
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for _, text := range []string{"MSG-BG", "MSG-NEXT"} {
		if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	collect(t, sub, 2)
	elapsed := time.Since(start)
	s.mu.Lock()
	draining := len(s.draining)
	s.mu.Unlock()
	if elapsed > 5*time.Second || draining < 1 {
		t.Fatalf("the next turn waited for the background command: %v, %d draining", elapsed, draining)
	}
	saved := strings.Join(savedOf(&realHome{fixture: f}, "thread-1"), "|")
	if !strings.HasPrefix(saved, "user:MSG-BG|") || !strings.HasSuffix(saved, "user:MSG-NEXT|assistant:ANSWER-3") {
		t.Fatalf("saved %q", saved)
	}
	for deadline := time.Now().Add(20 * time.Second); ; {
		s.mu.Lock()
		draining = len(s.draining)
		s.mu.Unlock()
		if draining == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first runner never exited")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if entries, _ := os.ReadDir(filepath.Join(f.home, "run", "go-turns")); len(entries) != 0 {
		t.Fatalf("turn files left: %v", entries)
	}
}
