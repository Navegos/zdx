//go:build unix

package coordinator

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// ZdxGoEnv names a prebuilt zdx-go (never built here) whose `acp` command
// is the editor agent end users run (`zdx acp`).
const ZdxGoEnv = "ZDX_SHARED_TEST_ZDX_GO"

// editor drives `zdx-go acp` over its stdio as an editor does (JSON-RPC,
// ACP v1).
type editor struct {
	t      *testing.T
	stdin  io.WriteCloser
	lines  chan map[string]any
	mu     sync.Mutex
	nextID int
	cmd    *exec.Cmd
}

func startEditor(t *testing.T, zdxGo, home, root string) *editor {
	t.Helper()
	cmd := exec.Command(zdxGo, "acp", "--root", root, "--zdx-home", home)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := &tail{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	e := &editor{t: t, stdin: stdin, lines: make(chan map[string]any, 1024), cmd: cmd}
	go func() {
		defer close(e.lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 16<<20)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				e.lines <- m
			}
		}
	}()
	t.Cleanup(func() {
		stdin.Close()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
		}
		if t.Failed() || testing.Verbose() {
			t.Logf("zdx-go acp stderr: %s", stderr.lines(20))
		}
	})
	return e
}

func (e *editor) send(msg map[string]any) {
	e.t.Helper()
	msg["jsonrpc"] = "2.0"
	data, _ := json.Marshal(msg)
	if _, err := e.stdin.Write(append(data, '\n')); err != nil {
		e.t.Fatal(err)
	}
}

func (e *editor) request(method string, params any) float64 {
	e.mu.Lock()
	e.nextID++
	id := e.nextID
	e.mu.Unlock()
	e.send(map[string]any{"id": id, "method": method, "params": params})
	return float64(id)
}

// until reads to the reply of id: the session/update notifications before
// it and the reply.
func (e *editor) until(id float64) ([]map[string]any, map[string]any) {
	e.t.Helper()
	var updates []map[string]any
	timeout := time.After(60 * time.Second)
	for {
		select {
		case m, ok := <-e.lines:
			if !ok {
				e.t.Fatalf("zdx-go acp exited; updates %v", updates)
			}
			if m["method"] == "session/update" {
				params, _ := m["params"].(map[string]any)
				update, _ := params["update"].(map[string]any)
				updates = append(updates, update)
				continue
			}
			if m["id"] == id {
				return updates, m
			}
		case <-timeout:
			e.t.Fatalf("no reply to %v; updates %v", id, updates)
		}
	}
}

// agentText is the agent message text of a prompt's updates.
func agentText(updates []map[string]any) string {
	var b strings.Builder
	for _, u := range updates {
		if u["sessionUpdate"] != "agent_message_chunk" {
			continue
		}
		content, _ := u["content"].(map[string]any)
		text, _ := content["text"].(string)
		b.WriteString(text)
	}
	return b.String()
}

// The editor agent end users run (`zdx-go acp`, unmodified) against the
// coordinator and a real runner: it starts a session (the model picker is
// answered by the runner), runs two prompts to end_turn with the answers
// streamed, cancels a third while the model is answering (cancelled; the
// runner saves the turn interrupted), and the fourth continues the thread.
// The thread file holds exactly what the runner wrote.
func TestRealACPAgentAgainstTheServer(t *testing.T) {
	runner := realRunner(t)
	zdxGo := os.Getenv(ZdxGoEnv)
	if zdxGo == "" {
		missing(t, ZdxGoEnv+" not set")
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open)
	var h *realHome
	h = newRealHome(t, func(n int) {
		if n == 3 {
			select {
			case <-release:
			case <-time.After(30 * time.Second):
			}
		}
	})
	_, c := served(t, h.fixture, runner, h.env)
	e := startEditor(t, zdxGo, h.home, h.root)

	_, init := e.until(e.request("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}))
	if result, _ := init["result"].(map[string]any); result["protocolVersion"] != float64(1) {
		t.Fatalf("initialize: %v", init)
	}
	_, created := e.until(e.request("session/new", map[string]any{"cwd": h.root, "mcpServers": []any{}}))
	result, _ := created["result"].(map[string]any)
	session, _ := result["sessionId"].(string)
	if session == "" {
		t.Fatalf("session/new: %v", created)
	}
	options, _ := result["configOptions"].([]any)
	if len(options) == 0 {
		t.Fatalf("session/new has no model picker (the runner answers catalog): %v", created)
	}
	// Another model of the picker, for a pick after the second prompt.
	model, _ := options[0].(map[string]any)
	var other string
	for _, g := range model["options"].([]any) {
		for _, v := range g.(map[string]any)["options"].([]any) {
			if value := v.(map[string]any)["value"].(string); other == "" && value != model["currentValue"] && strings.HasPrefix(value, "anthropic:") {
				other = value
			}
		}
	}
	if model["id"] != "model" || other == "" {
		t.Fatalf("model option: %v", model)
	}
	prompt := func(text string) float64 {
		return e.request("session/prompt", map[string]any{"sessionId": session, "prompt": []any{map[string]any{"type": "text", "text": text}}})
	}
	for i, text := range []string{"MSG-1", "MSG-2"} {
		updates, reply := e.until(prompt(text))
		res, _ := reply["result"].(map[string]any)
		want := "ANSWER-" + string(rune('1'+i))
		if res["stopReason"] != "end_turn" || agentText(updates) != want {
			t.Fatalf("prompt %d: %v, text %q", i+1, reply, agentText(updates))
		}
	}

	// The pick is stored by the runner (update_thread through thread-op)
	// and the next turn runs that model.
	_, picked := e.until(e.request("session/set_config_option", map[string]any{"sessionId": session, "configId": "model", "value": other}))
	if picked["error"] != nil {
		t.Fatalf("set_config_option: %v", picked)
	}
	if meta := metaOf(h, session); meta["model_override"] == nil {
		t.Fatalf("the pick is not stored: %v", meta)
	}

	id := prompt("MSG-SLOW")
	for h.count() < 3 {
		time.Sleep(20 * time.Millisecond)
	}
	e.send(map[string]any{"method": "session/cancel", "params": map[string]any{"sessionId": session}})
	_, reply := e.until(id)
	if res, _ := reply["result"].(map[string]any); res["stopReason"] != "cancelled" {
		t.Fatalf("cancelled prompt: %v", reply)
	}
	open()
	for {
		if turn, _ := c.RunningTurn(context.Background(), session); turn == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	updates, reply := e.until(prompt("MSG-NEXT"))
	if res, _ := reply["result"].(map[string]any); res["stopReason"] != "end_turn" || agentText(updates) != "ANSWER-4" {
		t.Fatalf("after cancel: %v, text %q", reply, agentText(updates))
	}

	saved := savedOf(h, session)
	want := "user:MSG-1|assistant:ANSWER-1|user:MSG-2|assistant:ANSWER-2|user:MSG-SLOW|interrupted|user:MSG-NEXT|assistant:ANSWER-4"
	if strings.Join(saved, "|") != want {
		t.Fatalf("saved %q", saved)
	}
	h.mu.Lock()
	last := h.requests[len(h.requests)-1]
	h.mu.Unlock()
	if !strings.Contains(last, "Agent Client Protocol") || !strings.Contains(last, "ANSWER-2") {
		t.Fatal("the last request lacks the editor layer or the history")
	}
	var req struct{ Model string }
	_ = json.Unmarshal([]byte(last), &req)
	if "anthropic:"+req.Model != other {
		t.Fatalf("the turn after the pick ran %q, picked %q", req.Model, other)
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 {
		t.Fatalf("kept %+v", inputs)
	}
}

// savedOf is a thread's messages and interruptions, in file order.
func savedOf(h *realHome, thread string) []string {
	data, _ := os.ReadFile(threadFile(h.home, thread))
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		var ev struct{ Type, Role, Text string }
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "message":
			out = append(out, ev.Role+":"+ev.Text)
		case "interrupted":
			out = append(out, "interrupted")
		}
	}
	return out
}

// metaOf is a thread's meta line.
func metaOf(h *realHome, thread string) map[string]any {
	data, _ := os.ReadFile(threadFile(h.home, thread))
	var meta map[string]any
	_ = json.Unmarshal([]byte(strings.SplitN(string(data), "\n", 2)[0]), &meta)
	return meta
}
