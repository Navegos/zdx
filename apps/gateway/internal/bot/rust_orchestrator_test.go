package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/gateway/internal/engine"
)

// orchestratorTools are the tool names a model request offers, lowercased.
func orchestratorTools(body string) map[string]bool {
	var req struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	_ = json.Unmarshal([]byte(body), &req)
	out := map[string]bool{}
	for _, t := range req.Tools {
		out[strings.ToLower(t.Name)] = true
	}
	return out
}

// workerThreads are the threads of the home whose parent is owner.
func (r *realRust) workerThreads(owner string) []string {
	entries, _ := os.ReadDir(filepath.Join(r.home, "threads"))
	var out []string
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".jsonl")
		if !ok {
			continue
		}
		meta := r.events(id, "meta")
		if len(meta) > 0 && meta[0]["parent_thread_id"] == owner {
			out = append(out, id)
		}
	}
	return out
}

func threadMessages(r *realRust, thread, role string) []string {
	var out []string
	for _, ev := range r.events(thread, "message") {
		if ev["role"] == role {
			text, _ := ev["text"].(string)
			out = append(out, text)
		}
	}
	return out
}

// An orchestrator topic, end to end, with a real worker: the topic's turn
// creates a worker with Create_Thread and reads it back with
// Get_Thread_Status; the worker runs as its own `zdx exec` against the mock
// model; its result comes back to the orchestrator thread as a
// `[worker update]` turn of its own, routed to the topic, held for the
// renderer, and delivered there once. Against the Rust service and the Go
// coordinator; under the coordinator its turns run through its runner, its
// workers are its own processes, and the model is offered only the thread
// controls it serves.
func TestRealRustOrchestratorWorkerRoundTrip(t *testing.T) {
	var r *realRust
	root := ""
	r = startRealRust(t, func(_ context.Context, n int, w http.ResponseWriter) {
		r.mu.Lock()
		body := r.requests[n]
		r.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, text, toolResult := lastTurn(body)
		orchestrator := strings.Contains(body, "ZDX Orchestrator")
		switch {
		case !orchestrator && strings.Contains(text, "ROUND-TRIP-TASK"):
			io.WriteString(w, sse("WORKER-DONE"))
		case orchestrator && toolResult && strings.Contains(body, "toolu_status"):
			io.WriteString(w, sse("STARTED-WORKER"))
		case orchestrator && toolResult && strings.Contains(body, "toolu_create"):
			io.WriteString(w, sseToolUse("toolu_status", "Get_Thread_Status", `{}`))
		case orchestrator && strings.Contains(text, "please start a worker"):
			input := fmt.Sprintf(`{"prompt":"ROUND-TRIP-TASK: say done","title":"round trip worker","model":%q,"root":%q}`, mockModel, root)
			io.WriteString(w, sseToolUse("toolu_create", "Create_Thread", input))
		case orchestrator && strings.Contains(text, "[worker update]") && strings.Contains(text, "WORKER-DONE"):
			io.WriteString(w, sse("UPDATE-ANSWER"))
		default:
			io.WriteString(w, sse("OK"))
		}
	})
	r.requireHolds()
	root = r.h.RootForChat(-100)
	threadID := realThread
	setup := engine.Submit{ThreadID: &threadID, Root: root, Text: "setup"}
	if r.coordinator == "" {
		m := mockModel
		setup.Model = &m
	}
	sub, err := r.eng.SubmitFollow(context.Background(), setup)
	if err != nil {
		t.Fatalf("create the orchestrator thread: %v\n%s", err, r.log())
	}
	for range sub.Turn.Events {
	}
	sub.Turn.Wait()
	r.waitFor("setup settled", 20*time.Second, func() bool { return r.settled(realThread) })
	topic := int64(5)
	if route, err := r.eng.ResolveThread(context.Background(), -100, &topic); err != nil || route.Kind != engine.KindProfile {
		t.Fatalf("the topic is an orchestrator thread: %+v %v", route, err)
	}

	r.h.Dispatch(context.Background(), userMessage(t, 42, "please start a worker"))
	r.waitFor("the orchestrator answer", 30*time.Second, func() bool { return r.sent("STARTED-WORKER") })
	r.waitFor("the update answer", 60*time.Second, func() bool { return r.sent("UPDATE-ANSWER") })
	r.waitFor("settled", 30*time.Second, func() bool { return r.settled(realThread) })
	r.h.Wait()

	workers := r.workerThreads(realThread)
	if len(workers) != 1 {
		t.Fatalf("one worker thread, owned by the orchestrator: %v", workers)
	}
	worker := workers[0]
	meta := r.events(worker, "meta")[0]
	if meta["title"] != "round trip worker" || meta["root_path"] == nil {
		t.Fatalf("the worker thread's meta: %v", meta)
	}
	if u, a := threadMessages(r, worker, "user"), threadMessages(r, worker, "assistant"); len(u) != 1 || !strings.Contains(u[0], "ROUND-TRIP-TASK") ||
		!strings.Contains(u[0], "[Sent by the orchestrator in thread "+realThread+"]") || len(a) != 1 || a[0] != "WORKER-DONE" {
		t.Fatalf("the worker ran its framed prompt once: users %q answers %q", u, a)
	}

	r.mu.Lock()
	requests := append([]string(nil), r.requests...)
	r.mu.Unlock()
	var first, status, update string
	for _, body := range requests {
		_, text, toolResult := lastTurn(body)
		switch {
		case !strings.Contains(body, "ZDX Orchestrator"):
		case strings.Contains(text, "please start a worker") && !toolResult && first == "":
			first = body
		case toolResult && strings.Contains(body, "toolu_status") && status == "":
			status = body
		case strings.Contains(text, "[worker update]"):
			if update != "" {
				t.Fatal("the worker's result ran twice")
			}
			update = body
		}
	}
	if first == "" || status == "" || update == "" {
		t.Fatalf("the orchestrator requests: first %t status %t update %t", first != "", status != "", update != "")
	}
	if !strings.Contains(status, `\"count\":1`) || !strings.Contains(status, worker) {
		t.Fatalf("Get_Thread_Status lists the created worker:\n%.3000s", status)
	}
	if !strings.Contains(update, worker) || !strings.Contains(update, "WORKER-DONE") {
		t.Fatalf("the update names the worker and its answer:\n%.3000s", update)
	}
	tools := orchestratorTools(first)
	if !tools["create_thread"] || !tools["get_thread_status"] {
		t.Fatalf("the served thread controls are offered: %v", tools)
	}
	if r.coordinator != "" {
		for _, unserved := range []string{"send_thread_message", "update_thread", "remove_thread_prompt", "cancel_thread"} {
			if tools[unserved] {
				t.Fatalf("the coordinator does not offer %s: %v", unserved, tools)
			}
		}
	}

	users := threadMessages(r, realThread, "user")
	if len(users) != 3 || users[0] != "setup" || !strings.Contains(users[1], "please start a worker") || !strings.Contains(users[2], "[worker update]") {
		t.Fatalf("setup, the message, and one update are saved once each: %q", users)
	}
	r.requireSentIn("STARTED-WORKER", -100, 5)
	r.requireSentIn("UPDATE-ANSWER", -100, 5)
	if n, m := len(r.sendsOf("STARTED-WORKER")), len(r.sendsOf("UPDATE-ANSWER")); n != 1 || m != 1 {
		t.Fatalf("each answer is sent once: %d %d", n, m)
	}
	started, answered := -1, -1
	for i, c := range r.tg.of("sendMessage") {
		s, _ := c.body["text"].(string)
		if strings.HasPrefix(s, "STARTED-WORKER") {
			started = i
		}
		if strings.HasPrefix(s, "UPDATE-ANSWER") {
			answered = i
		}
	}
	if started < 0 || answered < started {
		t.Fatalf("the update answer follows the orchestrator answer: %d %d", started, answered)
	}
	if d := r.deliveries(); len(d) != 4 {
		t.Fatalf("the topic turn and the update turn each record pending and final: %+v", d)
	}
	r.requireRunner(realThread, 3)
	if r.coordinator != "" {
		if !strings.Contains(r.log(), "worker "+worker+" of thread "+realThread+" runs") {
			t.Fatalf("the coordinator ran the worker:\n%s", r.log())
		}
		if kept := r.keptInputs(); len(kept) != 0 {
			t.Fatalf("every saved turn's input is gone: %+v", kept)
		}
	}
}

// requireSentIn fails unless a sendMessage starting with text went to chat
// and topic.
func (r *realRust) requireSentIn(text string, chat, topic int64) {
	r.t.Helper()
	for _, c := range r.tg.of("sendMessage") {
		if s, _ := c.body["text"].(string); strings.HasPrefix(s, text) {
			if c.body["chat_id"] != float64(chat) || c.body["message_thread_id"] != float64(topic) {
				r.t.Fatalf("%q went to chat %v topic %v, want %d/%d", text, c.body["chat_id"], c.body["message_thread_id"], chat, topic)
			}
			return
		}
	}
	r.t.Fatalf("no sendMessage starting with %q", text)
}
