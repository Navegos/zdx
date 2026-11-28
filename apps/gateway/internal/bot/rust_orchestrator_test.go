package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/gateway/internal/engine"
	"github.com/tallesborges/zdx/apps/gateway/internal/sandbox"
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
// coordinator; under the coordinator its turns run through its runner and
// its workers are its own processes.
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
	if _, text, _ := lastTurn(update); !strings.Contains(text, "Worker thread `"+worker+"` finished a turn with status: completed.") ||
		!strings.Contains(text, "Final message:\nWORKER-DONE\n") || strings.Contains(text, "turn_finished") {
		t.Fatalf("the update names the worker and its answer, as Rust writes it:\n%s", text)
	}
	tools := orchestratorTools(first)
	for _, control := range []string{"create_thread", "send_thread_message", "get_thread_status", "update_thread", "remove_thread_prompt", "cancel_thread"} {
		if !tools[control] {
			t.Fatalf("the thread control %s is offered: %v", control, tools)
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

// startOrchestrator starts a real service with reply, sets *dst (reply may
// read it), and creates realThread as an orchestrator thread (its setup
// turn answered "OK").
func startOrchestrator(t *testing.T, dst **realRust, reply providerReply) *realRust {
	t.Helper()
	r := startRealRust(t, reply)
	*dst = r
	r.requireHolds()
	if r.coordinator == "" {
		// Worker results as turns of their own, as the coordinator runs
		// them (it never steers one into a running turn).
		r.writeHomeConfig("[workers]\nupdate_delivery = \"queue\"\n")
		r.restartService()
		time.Sleep(300 * time.Millisecond) // the bridge resubscribes
	}
	threadID := realThread
	setup := engine.Submit{ThreadID: &threadID, Root: r.h.RootForChat(-100), Text: "setup"}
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
	return r
}

// lastToolResult is the JSON of the tool result in a request's last
// message, or nil.
func lastToolResult(body string) map[string]any {
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(body), &req) != nil || len(req.Messages) == 0 {
		return nil
	}
	var blocks []map[string]any
	_ = json.Unmarshal(req.Messages[len(req.Messages)-1].Content, &blocks)
	for _, b := range blocks {
		if b["type"] != "tool_result" {
			continue
		}
		text := ""
		switch c := b["content"].(type) {
		case string:
			text = c
		case []any:
			for _, part := range c {
				if m, ok := part.(map[string]any); ok {
					s, _ := m["text"].(string)
					text += s
				}
			}
		}
		var out map[string]any
		if json.Unmarshal([]byte(text), &out) == nil {
			return out
		}
	}
	return nil
}

func dig(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// The six thread controls on one real worker, the same steps against the
// Rust service and the Go coordinator. Turn 1, while the worker's first
// prompt runs: Get_Thread_Status, Send_Thread_Message twice (both wait),
// a steer, Remove_Thread_Prompt (the second message), and Cancel_Thread.
// The worker's first prompt is stopped and the waiting ones never run; its
// cancelled result comes back as one update turn; turn 2 renames it with
// Update_Thread. The steer goes into the running prompt (in_turn), and the
// cancel drops it.
func TestRealRustOrchestratorSixThreadControls(t *testing.T) {
	var r *realRust
	root := ""
	var mu sync.Mutex
	results := map[string]map[string]any{}
	var order []string
	worker := func() string {
		id, _ := dig(results["toolu_create"], "data", "thread_id").(string)
		return id
	}
	startOrchestrator(t, &r, func(ctx context.Context, n int, w http.ResponseWriter) {
		r.mu.Lock()
		body := r.requests[n]
		r.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, text, isResult := lastTurn(body)
		if !strings.Contains(body, "ZDX Orchestrator") {
			// The worker's first prompt runs until Cancel_Thread stops it.
			select {
			case <-ctx.Done():
			case <-time.After(45 * time.Second):
				io.WriteString(w, sse("WORKER-NEVER"))
			}
			return
		}
		mu.Lock()
		defer mu.Unlock()
		last := ""
		if isResult {
			for _, id := range []string{"toolu_create", "toolu_status", "toolu_send1", "toolu_send2", "toolu_steer", "toolu_remove", "toolu_cancel", "toolu_rename"} {
				if strings.Contains(body, `"`+id+`"`) {
					last = id
				}
			}
			if _, seen := results[last]; !seen && last != "" {
				results[last] = lastToolResult(body)
				order = append(order, last)
			}
		}
		call := func(id, name string, input any) {
			data, _ := json.Marshal(input)
			io.WriteString(w, sseToolUse(id, name, string(data)))
		}
		switch {
		case !isResult && strings.Contains(text, "please rename it"):
			call("toolu_rename", "Update_Thread", map[string]any{"thread_id": worker(), "title": "renamed worker"})
		case last == "toolu_rename":
			io.WriteString(w, sse("RENAMED"))
		case !isResult && strings.Contains(text, "[worker update]"):
			io.WriteString(w, sse("UPDATE-SEEN"))
		case last == "toolu_cancel":
			io.WriteString(w, sse("SIX-DONE"))
		case last == "toolu_remove":
			call("toolu_cancel", "Cancel_Thread", map[string]any{"thread_id": worker()})
		case last == "toolu_steer":
			queue, _ := dig(results["toolu_send1"], "data", "worker", "queue").([]any)
			second := dig(queue[len(queue)-1], "prompt_id")
			call("toolu_remove", "Remove_Thread_Prompt", map[string]any{"thread_id": worker(), "prompt_id": fmt.Sprint(second)})
		case last == "toolu_send2":
			call("toolu_steer", "Send_Thread_Message", map[string]any{"thread_id": worker(), "message": "STEER-NOTE", "delivery": "steer"})
		case last == "toolu_send1":
			call("toolu_send2", "Send_Thread_Message", map[string]any{"thread_id": worker(), "message": "THIRD-PROMPT"})
		case last == "toolu_status":
			call("toolu_send1", "Send_Thread_Message", map[string]any{"thread_id": worker(), "message": "SECOND-PROMPT"})
		case last == "toolu_create":
			// Status once the worker's first prompt runs.
			call("toolu_status", "Get_Thread_Status", map[string]any{"thread_id": worker()})
		case !isResult && strings.Contains(text, "please use the controls"):
			call("toolu_create", "Create_Thread", map[string]any{"prompt": "SLOW-TASK", "title": "six worker", "model": mockModel, "root": root})
		default:
			io.WriteString(w, sse("OK"))
		}
	})
	root = r.h.RootForChat(-100)
	r.h.Dispatch(context.Background(), userMessage(t, 42, "please use the controls"))
	r.waitFor("the turn's answer", 60*time.Second, func() bool { return r.sent("SIX-DONE") })
	r.waitFor("the cancelled worker's update", 60*time.Second, func() bool { return r.sent("UPDATE-SEEN") })
	r.waitFor("settled", 30*time.Second, func() bool { return r.settled(realThread) })
	r.h.Dispatch(context.Background(), userMessage(t, 43, "please rename it"))
	r.waitFor("renamed", 30*time.Second, func() bool { return r.sent("RENAMED") })
	r.waitFor("settled", 30*time.Second, func() bool { return r.settled(realThread) })
	r.h.Wait()

	mu.Lock()
	defer mu.Unlock()
	want := []string{"toolu_create", "toolu_status", "toolu_send1", "toolu_send2", "toolu_steer", "toolu_remove", "toolu_cancel", "toolu_rename"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("each control answered once, in order: %v", order)
	}
	for _, id := range want {
		if results[id]["ok"] != true {
			t.Fatalf("%s: %v", id, results[id])
		}
	}
	id := worker()
	queueOf := func(step string) []string {
		var texts []string
		queue, _ := dig(results[step], "data", "worker", "queue").([]any)
		for _, p := range queue {
			s, _ := dig(p, "prompt").(string)
			texts = append(texts, s[strings.LastIndex(s, "\n")+1:])
		}
		return texts
	}
	if st := dig(results["toolu_status"], "data", "worker", "status"); st != "running" || len(queueOf("toolu_status")) != 0 {
		t.Fatalf("Get_Thread_Status sees the first prompt running: %v", results["toolu_status"])
	}
	if q := queueOf("toolu_send2"); strings.Join(q, ",") != "SECOND-PROMPT,THIRD-PROMPT" {
		t.Fatalf("both messages wait, in order: %q", q)
	}
	if steer := results["toolu_steer"]; dig(steer, "data", "outcome") != "in_turn" {
		t.Fatalf("the running worker takes the steer: %v", steer)
	}
	if removed := dig(results["toolu_remove"], "data", "removed", "prompt"); !strings.HasSuffix(fmt.Sprint(removed), "SECOND-PROMPT") {
		t.Fatalf("the second message is removed: %v", results["toolu_remove"])
	}
	if q := queueOf("toolu_cancel"); len(q) != 0 {
		t.Fatalf("cancel clears the queue: %q", q)
	}
	if dig(results["toolu_rename"], "data", "title") != "renamed worker" || r.events(id, "meta")[0]["title"] != "renamed worker" {
		t.Fatalf("the worker is renamed: %v", results["toolu_rename"])
	}

	// The worker ran only its first prompt (saved or not, by when the
	// stop came), and never answered it.
	if u, a := threadMessages(r, id, "user"), threadMessages(r, id, "assistant"); len(u) > 1 || (len(u) == 1 && !strings.Contains(u[0], "SLOW-TASK")) || len(a) != 0 {
		t.Fatalf("the worker ran only its first prompt: users %q answers %q", u, a)
	}
	if notices := r.events(realThread, "notice"); len(notices) != 0 {
		t.Fatalf("no orchestrator turn failed: %v", notices)
	}
	users := threadMessages(r, realThread, "user")
	if len(users) != 4 || count(users, "[worker update]") != 1 || !strings.Contains(users[2], "cancelled") {
		t.Fatalf("setup, the message, one cancelled update, the rename: %q", users)
	}
	if n := len(r.sendsOf("SIX-DONE")) + len(r.sendsOf("UPDATE-SEEN")) + len(r.sendsOf("RENAMED")); n != 3 {
		t.Fatalf("each answer is sent once: %d", n)
	}
	r.requireSentIn("UPDATE-SEEN", -100, 5)
	// The cancelled result's one notice, in the topic, before its review.
	r.requireNoticeBefore(`🚫 Worker 🛠 <a href="https://t.me/x/app?startapp=`+id+`">six worker</a> was cancelled · reviewing…`, "UPDATE-SEEN")
	r.requireRunner(realThread, 4)
	if r.coordinator != "" {
		if kept := r.keptInputs(); len(kept) != 0 {
			t.Fatalf("no input is left kept: %+v", kept)
		}
	}
}

// stopAfterCreate runs an orchestrator turn that creates a worker and is
// stopped (by stop) while the model request that carries Create_Thread's
// result waits. The worker's result then comes back as its own update
// turn. It returns the provider requests.
func stopAfterCreate(t *testing.T, stop func(r *realRust)) (*realRust, []string) {
	var r *realRust
	root := ""
	waiting := make(chan struct{})
	var once sync.Once
	startOrchestrator(t, &r, func(ctx context.Context, n int, w http.ResponseWriter) {
		r.mu.Lock()
		body := r.requests[n]
		r.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, text, isResult := lastTurn(body)
		switch {
		case !strings.Contains(body, "ZDX Orchestrator"):
			io.WriteString(w, sse("WORKER-DONE"))
		case !isResult && strings.Contains(text, "[worker update]"):
			io.WriteString(w, sse("UPDATE-ANSWER"))
		case isResult && strings.Contains(body, "toolu_create"):
			// Create_Thread took effect; the turn is stopped here.
			once.Do(func() { close(waiting) })
			select {
			case <-ctx.Done():
			case <-time.After(60 * time.Second):
				io.WriteString(w, sse("NEVER-REACHED"))
			}
		case !isResult && strings.Contains(text, "please start a worker"):
			input, _ := json.Marshal(map[string]any{"prompt": "ONE-TASK", "title": "one worker", "model": mockModel, "root": root})
			io.WriteString(w, sseToolUse("toolu_create", "Create_Thread", string(input)))
		default:
			io.WriteString(w, sse("OK"))
		}
	})
	root = r.h.RootForChat(-100)
	r.h.Dispatch(context.Background(), userMessage(t, 42, "please start a worker"))
	select {
	case <-waiting:
	case <-time.After(60 * time.Second):
		t.Fatal("Create_Thread never answered")
	}
	stop(r)
	r.waitFor("the update answer", 60*time.Second, func() bool { return r.sent("UPDATE-ANSWER") })
	r.waitFor("settled", 30*time.Second, func() bool { return r.settled(realThread) })
	r.h.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r, append([]string(nil), r.requests...)
}

// checkNoReplay checks that the stopped turn ran nothing twice: its
// message reached the model once, Create_Thread ran once, one worker ran
// its prompt once, and its result was delivered once, in the topic.
func checkNoReplay(t *testing.T, r *realRust, requests []string) {
	t.Helper()
	first, created := 0, 0
	for _, body := range requests {
		_, text, isResult := lastTurn(body)
		if !strings.Contains(body, "ZDX Orchestrator") {
			continue
		}
		if !isResult && strings.Contains(text, "please start a worker") {
			first++
		}
		if isResult && strings.Contains(body, "toolu_create") && !strings.Contains(text, "[worker update]") {
			created++
		}
	}
	if first != 1 || created != 1 {
		t.Fatalf("the stopped turn is not run again: first requests %d, Create_Thread results %d", first, created)
	}
	workers := r.workerThreads(realThread)
	if len(workers) != 1 {
		t.Fatalf("one worker: %v", workers)
	}
	if u, a := threadMessages(r, workers[0], "user"), threadMessages(r, workers[0], "assistant"); len(u) != 1 || len(a) != 1 || a[0] != "WORKER-DONE" {
		t.Fatalf("the worker ran once: %q %q", u, a)
	}
	users := threadMessages(r, realThread, "user")
	if len(users) != 3 || count(users, "please start a worker") != 1 || count(users, "[worker update]") != 1 {
		t.Fatalf("setup, the message, and one update, once each: %q", users)
	}
	if n := len(r.sendsOf("UPDATE-ANSWER")); n != 1 || r.sent("NEVER-REACHED") || r.sent(RetryPrompt) {
		t.Fatalf("the update is delivered once; no Try again: %d", n)
	}
	r.requireSentIn("UPDATE-ANSWER", -100, 5)
	r.requireNoticeBefore(`✅ Worker 🛠 <a href="https://t.me/x/app?startapp=`+workers[0]+`">one worker</a> finished · reviewing…`, "UPDATE-ANSWER")
}

// requireNoticeBefore fails unless notice was sent exactly once, in topic
// 5 of chat -100, before the one answer starting with answer, and no other
// worker notice was sent.
func (r *realRust) requireNoticeBefore(notice, answer string) {
	r.t.Helper()
	noticeAt, answerAt, notices := -1, -1, 0
	for i, c := range r.tg.of("sendMessage") {
		s, _ := c.body["text"].(string)
		if strings.Contains(s, " Worker 🛠 ") && (strings.HasPrefix(s, "✅") || strings.HasPrefix(s, "🚫") || strings.HasPrefix(s, "❌")) {
			notices++
			if s == notice && c.body["chat_id"] == float64(-100) && c.body["message_thread_id"] == float64(5) {
				noticeAt = i
			}
		}
		if strings.HasPrefix(s, answer) {
			answerAt = i
		}
	}
	if notices != 1 || noticeAt < 0 || answerAt < noticeAt {
		r.t.Fatalf("want one worker notice %q in -100/5 before %q: %d notices, at %d, answer at %d", notice, answer, notices, noticeAt, answerAt)
	}
}

// Go coordinator: the runner dies (SIGKILL) right after Create_Thread took
// effect. The turn fails once (shown, no Try again: an orchestrator turn is
// never rerun), nothing of it runs again, the worker it created runs once,
// and its result is delivered once. The message's input stays kept as the
// coordinator recorded it (its turn may have run in part), never pending.
func TestRealRustOrchestratorRunnerKilledAfterCreate(t *testing.T) {
	if sandbox.Coordinator(t) == "" {
		t.Skip("a runner of its own to kill: the Go coordinator's")
	}
	r, requests := stopAfterCreate(t, func(r *realRust) {
		out, _ := exec.Command("pkill", "-KILL", "-f", "engine chat-turn --thread "+realThread).CombinedOutput()
		r.t.Logf("killed the runner: %s", out)
	})
	checkNoReplay(t, r, requests)
	failed := false
	for _, e := range r.tg.of("editMessageText") {
		if s, _ := e.body["text"].(string); strings.Contains(s, "did not complete") || strings.Contains(s, "stopped") {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("the failed turn is shown: %+v", r.tg.of("editMessageText"))
	}
	if n := count(noticeKinds(r), "turn_failed"); n != 1 {
		t.Fatalf("the failure is saved once: %v", r.events(realThread, "notice"))
	}
	kept := r.keptInputs()
	if len(kept) != 1 || kept[0]["state"] == "pending" || kept[0]["state"] == "not_started" {
		t.Fatalf("the killed turn's input stays kept, not pending: %+v", kept)
	}
	t.Logf("kept input: %s: %s", kept[0]["state"], kept[0]["reason"])
	r.requireRunner(realThread, 3)
}

// A cancel right after Create_Thread took effect: the turn ends cancelled,
// nothing of it runs again, the worker it created still runs once, and
// its result is delivered once. The same against the Rust service.
func TestRealRustOrchestratorCancelAfterCreate(t *testing.T) {
	r, requests := stopAfterCreate(t, func(r *realRust) {
		r.h.HandleCallback(context.Background(), tap(r.t, "cancel:-100:42", 1, ""))
	})
	checkNoReplay(t, r, requests)
	if !r.edited(StatusCancelled) {
		t.Fatalf("the turn shows cancelled: %+v", r.tg.of("editMessageText"))
	}
	if n := count(noticeKinds(r), "turn_failed"); n != 0 {
		t.Fatalf("a cancelled turn is no failure: %v", r.events(realThread, "notice"))
	}
	r.requireRunner(realThread, 3)
	if r.coordinator != "" {
		if kept := r.keptInputs(); len(kept) != 0 {
			t.Fatalf("an interrupted, saved turn keeps no input: %+v", kept)
		}
	}
}

func noticeKinds(r *realRust) []string {
	var out []string
	for _, n := range r.events(realThread, "notice") {
		k, _ := n["kind"].(string)
		out = append(out, k)
	}
	return out
}

// steerWorld drives an orchestrator turn that creates one worker and, once
// the worker's first model request is in, runs steps (each a tool call the
// orchestrator makes, in order; the next one after the previous result).
// worker answers the worker's model requests (n counts them from 0).
// Every [worker update] turn answers UPDATE-SEEN.
type steerWorld struct {
	r       *realRust
	mu      sync.Mutex
	results map[string]map[string]any
	worker  []string // the worker's model requests
	updates []string // the update turns' texts
}

type step struct {
	id, tool string
	input    func(worker string) map[string]any
}

func runSteerWorld(t *testing.T, steps []step, worker func(ctx context.Context, n int, w http.ResponseWriter)) *steerWorld {
	t.Helper()
	sw := &steerWorld{results: map[string]map[string]any{}}
	root := ""
	firstSeen := make(chan struct{})
	var once sync.Once
	startOrchestrator(t, &sw.r, func(ctx context.Context, n int, w http.ResponseWriter) {
		sw.r.mu.Lock()
		body := sw.r.requests[n]
		sw.r.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, text, isResult := lastTurn(body)
		if !strings.Contains(body, "ZDX Orchestrator") {
			sw.mu.Lock()
			k := len(sw.worker)
			sw.worker = append(sw.worker, body)
			sw.mu.Unlock()
			once.Do(func() { close(firstSeen) })
			worker(ctx, k, w)
			return
		}
		if !isResult && strings.Contains(text, "[worker update]") {
			sw.mu.Lock()
			sw.updates = append(sw.updates, text)
			sw.mu.Unlock()
			io.WriteString(w, sse("UPDATE-SEEN"))
			return
		}
		call := func(id, name string, input any) {
			data, _ := json.Marshal(input)
			io.WriteString(w, sseToolUse(id, name, string(data)))
		}
		if !isResult && strings.Contains(text, "please start a worker") {
			call("toolu_create", "Create_Thread", map[string]any{"prompt": "STEER-TASK", "title": "steer worker", "model": mockModel, "root": root})
			return
		}
		if !isResult {
			io.WriteString(w, sse("OK"))
			return
		}
		sw.mu.Lock()
		last := "toolu_create"
		for _, st := range steps {
			if strings.Contains(body, `"`+st.id+`"`) {
				last = st.id
			}
		}
		if _, seen := sw.results[last]; !seen {
			sw.results[last] = lastToolResult(body)
		}
		id, _ := dig(sw.results["toolu_create"], "data", "thread_id").(string)
		sw.mu.Unlock()
		next := -1
		if last == "toolu_create" {
			// The steps start once the worker's first model request is in.
			select {
			case <-firstSeen:
			case <-time.After(30 * time.Second):
			}
			time.Sleep(500 * time.Millisecond)
			next = 0
		} else {
			for i, st := range steps {
				if st.id == last {
					next = i + 1
				}
			}
		}
		if next < 0 || next >= len(steps) {
			io.WriteString(w, sse("STEPS-DONE"))
			return
		}
		call(steps[next].id, steps[next].tool, steps[next].input(id))
	})
	root = sw.r.h.RootForChat(-100)
	return sw
}

func (sw *steerWorld) workerID() string {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	id, _ := dig(sw.results["toolu_create"], "data", "thread_id").(string)
	return id
}

func (sw *steerWorld) result(id string) map[string]any {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.results[id]
}

func steerStep(id, text string) step {
	return step{id: id, tool: "Send_Thread_Message", input: func(w string) map[string]any {
		return map[string]any{"thread_id": w, "message": text, "delivery": "steer"}
	}}
}

// run sends the topic message and waits until every one of results was
// reported in an answered update turn and the topic settled; it returns
// the update texts.
func (sw *steerWorld) run(t *testing.T, results ...string) []string {
	t.Helper()
	r := sw.r
	r.h.Dispatch(context.Background(), userMessage(t, 42, "please start a worker"))
	r.waitFor("the turn's answer", 60*time.Second, func() bool { return r.sent("STEPS-DONE") })
	all := func() bool {
		sw.mu.Lock()
		joined := strings.Join(sw.updates, "\n")
		n := len(sw.updates)
		sw.mu.Unlock()
		for _, want := range results {
			if !strings.Contains(joined, "Final message:\n"+want+"\n") && !strings.Contains(joined, want) {
				return false
			}
		}
		return len(r.sendsOf("UPDATE-SEEN")) >= n && n > 0
	}
	if !r.eventuallyFor(90*time.Second, all) {
		sw.mu.Lock()
		for i, u := range sw.updates {
			t.Logf("UPDATE %d: %.300q", i, u)
		}
		sw.mu.Unlock()
		t.Fatalf("timed out waiting for the updates %q\n%s", results, r.log())
	}
	r.waitFor("settled", 30*time.Second, func() bool { return r.settled(realThread) })
	r.h.Wait()
	time.Sleep(500 * time.Millisecond)
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if n := len(r.sendsOf("UPDATE-SEEN")); n != len(sw.updates) {
		t.Fatalf("each update turn is answered once: %d of %d", n, len(sw.updates))
	}
	return append([]string(nil), sw.updates...)
}

func steerIDOf(t *testing.T, result map[string]any) string {
	t.Helper()
	if dig(result, "ok") != true {
		t.Fatalf("the steer: %v", result)
	}
	return fmt.Sprint(dig(result, "data", "steer_id"))
}

// A steer to a running worker reaches the prompt it runs: the worker's
// next model request (after its tool) carries it, its thread saves it once,
// the worker runs no other prompt, and the one update says it was read in
// that turn. The same against the Rust service and the Go coordinator.
func TestRealRustOrchestratorSteerReachesTheRunningWorker(t *testing.T) {
	sw := runSteerWorld(t, []step{steerStep("toolu_steer", "STEER-NOTE")}, func(ctx context.Context, n int, w http.ResponseWriter) {
		if n == 0 {
			io.WriteString(w, sseToolUse("toolu_wait", "Bash", `{"command":"sleep 3","description":"Wait a moment"}`))
			return
		}
		io.WriteString(w, sse("WORKER-STEERED"))
	})
	updates := sw.run(t, "WORKER-STEERED")
	r, worker := sw.r, sw.workerID()
	steer := sw.result("toolu_steer")
	id := steerIDOf(t, steer)
	if dig(steer, "data", "outcome") != "in_turn" {
		t.Fatalf("the running worker takes the steer: %v", steer)
	}
	sw.mu.Lock()
	requests := append([]string(nil), sw.worker...)
	sw.mu.Unlock()
	if len(requests) != 2 || strings.Contains(requests[0], "STEER-NOTE") || !strings.Contains(requests[1], "STEER-NOTE") {
		t.Fatalf("the worker's next request carries the steer: %d requests", len(requests))
	}
	if n := strings.Count(strings.Join(r.allEvents(worker), "\n"), "STEER-NOTE"); n != 1 {
		t.Fatalf("the worker thread saves the steer once: %d", n)
	}
	if u := threadMessages(r, worker, "user"); count(u, "STEER-TASK") != 1 {
		t.Fatalf("the worker ran one prompt: %q", u)
	}
	if len(updates) != 1 || !strings.Contains(updates[0], "Final message:\nWORKER-STEERED\n") || !strings.Contains(updates[0], "- read in this turn: "+id+"\n") {
		t.Fatalf("one update, the steer read in its turn:\n%q", updates)
	}
	r.requireRunner(realThread, 3)
}

// A steer that comes too late for the running prompt (its last model
// request already out) is queued as the next prompt when the turn ends,
// behind a message that was waiting already: the worker runs the waiting
// message, then the steer, each once; the first update says the steer was
// not read in time. The same against the Rust service and the Go
// coordinator.
func TestRealRustOrchestratorLateSteerQueuesBehindWaitingPrompts(t *testing.T) {
	queued := step{id: "toolu_queue", tool: "Send_Thread_Message", input: func(w string) map[string]any {
		return map[string]any{"thread_id": w, "message": "QUEUED-NOTE"}
	}}
	sw := runSteerWorld(t, []step{queued, steerStep("toolu_steer", "LATE-NOTE")}, func(ctx context.Context, n int, w http.ResponseWriter) {
		switch n {
		case 0:
			// No tool, so no safe point after this request.
			select {
			case <-ctx.Done():
				return
			case <-time.After(6 * time.Second):
			}
			io.WriteString(w, sse("FIRST-DONE"))
		default:
			r := ""
			if n == 1 {
				r = "QUEUED-DONE"
			} else {
				r = "LATE-DONE"
			}
			io.WriteString(w, sse(r))
		}
	})
	updates := sw.run(t, "FIRST-DONE", "QUEUED-DONE", "LATE-DONE")
	r, worker := sw.r, sw.workerID()
	steer := sw.result("toolu_steer")
	id := steerIDOf(t, steer)
	if dig(steer, "data", "outcome") != "in_turn" {
		t.Fatalf("the steer is accepted for the running prompt: %v", steer)
	}
	sw.mu.Lock()
	requests := append([]string(nil), sw.worker...)
	sw.mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("the worker ran three prompts: %d requests", len(requests))
	}
	last := func(i int) string { _, text, _ := lastTurn(requests[i]); return text }
	if strings.Contains(requests[0], "LATE-NOTE") || !strings.Contains(last(1), "QUEUED-NOTE") || !strings.Contains(last(2), "LATE-NOTE") {
		t.Fatalf("the waiting message runs first, then the steer: %q / %q", last(1), last(2))
	}
	if u := threadMessages(r, worker, "user"); len(u) != 3 || count(u, "LATE-NOTE") != 1 || count(u, "QUEUED-NOTE") != 1 {
		t.Fatalf("each prompt is saved once: %q", u)
	}
	if !strings.Contains(updates[0], "Final message:\nFIRST-DONE\n") ||
		!strings.Contains(updates[0], "- not read in time, queued as the next prompt: "+id+"\n") {
		t.Fatalf("the first update says the steer was not read in time:\n%q", updates)
	}
	joined := strings.Join(updates, "\n")
	first, queuedAt, lateAt := strings.Index(joined, "FIRST-DONE"), strings.Index(joined, "QUEUED-DONE"), strings.Index(joined, "LATE-DONE")
	if first > queuedAt || queuedAt > lateAt || strings.Count(joined, "Final message:") != 3 {
		t.Fatalf("each result is reported once, in the worker's order:\n%q", updates)
	}
	// The Rust service runs waiting results as one turn; the coordinator
	// runs each as its own (it does not batch them).
	if r.coordinator != "" && len(updates) != 3 {
		t.Fatalf("one update turn per result: %d", len(updates))
	}
	if len(updates) < 2 || len(updates) > 3 {
		t.Fatalf("update turns: %d", len(updates))
	}
	r.requireRunner(realThread, 2+len(updates))
}

// A steer still waiting for a safe point when the worker is cancelled is
// dropped: the worker never reads it and runs nothing more, and its one
// (cancelled) update says the cancel dropped it. The same against the Rust
// service and the Go coordinator.
func TestRealRustOrchestratorCancelDropsAPendingWorkerSteer(t *testing.T) {
	cancel := step{id: "toolu_cancel", tool: "Cancel_Thread", input: func(w string) map[string]any {
		return map[string]any{"thread_id": w}
	}}
	sw := runSteerWorld(t, []step{steerStep("toolu_steer", "DROPPED-NOTE"), cancel}, func(ctx context.Context, n int, w http.ResponseWriter) {
		io.WriteString(w, sseToolUse("toolu_wait", "Bash", `{"command":"sleep 30","description":"Wait long"}`))
	})
	updates := sw.run(t, "status: cancelled")
	r, worker := sw.r, sw.workerID()
	id := steerIDOf(t, sw.result("toolu_steer"))
	if dig(sw.result("toolu_cancel"), "ok") != true {
		t.Fatalf("cancel: %v", sw.result("toolu_cancel"))
	}
	sw.mu.Lock()
	requests := append([]string(nil), sw.worker...)
	sw.mu.Unlock()
	if len(requests) != 1 {
		t.Fatalf("the cancelled worker runs nothing more: %d requests", len(requests))
	}
	if strings.Contains(strings.Join(r.allEvents(worker), "\n"), "DROPPED-NOTE") {
		t.Fatal("the dropped steer is not saved")
	}
	if len(updates) != 1 || !strings.Contains(updates[0], "finished a turn with status: cancelled.") ||
		!strings.Contains(updates[0], "- dropped by cancel: "+id+"\n") {
		t.Fatalf("one cancelled update, the steer dropped:\n%q", updates)
	}
	r.requireRunner(realThread, 3)
}

// allEvents are the thread file's lines.
func (r *realRust) allEvents(thread string) []string {
	b, _ := os.ReadFile(filepath.Join(r.home, "threads", thread+".jsonl"))
	return strings.Split(string(b), "\n")
}

func (r *realRust) eventuallyFor(limit time.Duration, pred func() bool) bool {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if pred() {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return pred()
}
