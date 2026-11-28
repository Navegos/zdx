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
	"sync"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/gateway/internal/engine"
	"github.com/tallesborges/zdx/apps/gateway/internal/sandbox"
)

// installRunner replaces the coordinator's runner at dst with a copy of
// src, as an install does: a new file renamed over the old one.
func installRunner(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	tmp := dst + ".new"
	if err := os.WriteFile(tmp, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		t.Fatal(err)
	}
}

// lastToolUseID is the tool_use_id of the tool result in a request's last
// message, or "".
func lastToolUseID(body string) string {
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(body), &req) != nil || len(req.Messages) == 0 {
		return ""
	}
	var blocks []struct {
		Type string `json:"type"`
		ID   string `json:"tool_use_id"`
	}
	_ = json.Unmarshal(req.Messages[len(req.Messages)-1].Content, &blocks)
	for _, b := range blocks {
		if b.Type == "tool_result" {
			return b.ID
		}
	}
	return ""
}

// pairingCounts are what a refused runner must not change.
type pairingCounts struct {
	requests, updates, workerThreads, workerEvents, notices, users int
}

func (r *realRust) pairingCounts() pairingCounts {
	r.mu.Lock()
	c := pairingCounts{requests: len(r.requests), workerEvents: len(r.workerEvents)}
	for _, body := range r.requests {
		if _, text, _ := lastTurn(body); strings.Contains(text, "[worker update]") {
			c.updates++
		}
	}
	r.mu.Unlock()
	c.workerThreads = len(r.workerThreads(realThread))
	c.notices = r.countPrefix(5, "✅ Worker") + r.countPrefix(5, "❌ Worker") + r.countPrefix(5, "🚫 Worker")
	c.users = len(threadMessages(r, realThread, "user"))
	return c
}

// keptStates are the coordinator's kept inputs of realThread as
// "state:text" (text cut to its first line).
func (r *realRust) keptStates() []string {
	var out []string
	for _, in := range r.keptInputs() {
		text, _ := in["text"].(string)
		text, _, _ = strings.Cut(text, "\n")
		out = append(out, fmt.Sprintf("%v:%s", in["state"], text))
	}
	return out
}

// Go coordinator only: its runner is a path an install can replace while
// it runs, and every process it starts for workers checks the worker exec
// contract on the binary that path holds then. Each real build from
// before the contract (sandbox.OldRunnersEnv) refuses an orchestrator
// turn before it runs anything: no model request, no worker, no worker
// event or notice, the message not saved and kept not_started with the
// reason. Installing the current runner (no coordinator restart) makes the
// next message run, its worker reviewed once. Rolled back while a worker
// works: the prompt already running finishes, the waiting one fails at
// its start without a model request (one ❌ notice), and the reviews of
// both are refused before any model request and kept; a mirror topic's
// message and cancel_worker are refused, nothing queued. Installing the
// current runner again makes the next message run.
func TestRealRustCoordinatorRefusesARunnerThatCannotRunItsWorkers(t *testing.T) {
	if sandbox.Coordinator(t) == "" {
		t.Skip("a runner path to replace: the Go coordinator's")
	}
	old := sandbox.OldRunners(t)
	current := sandbox.RustBinary(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open)
	// blocked is closed once the running prompt's model request arrived.
	blocked := make(chan struct{})
	var blockedOnce sync.Once
	var mu sync.Mutex
	worker := ""
	// midTurn, when set, is installed as the runner while the model
	// request that calls Create_Thread waits (once).
	midTurn := ""
	var r *realRust
	root := ""
	path := filepath.Join(t.TempDir(), "zdx")
	startOrchestrator(t, &r, func(ctx context.Context, n int, w http.ResponseWriter) {
		r.mu.Lock()
		body := r.requests[n]
		r.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, text, toolResult := lastTurn(body)
		mu.Lock()
		id, swap := worker, midTurn
		midTurn = ""
		mu.Unlock()
		call := func(toolID, name string, input any) {
			data, _ := json.Marshal(input)
			io.WriteString(w, sseToolUse(toolID, name, string(data)))
		}
		switch {
		case !strings.Contains(body, "ZDX Orchestrator") && strings.Contains(text, "BLOCK-PROMPT"):
			blockedOnce.Do(func() { close(blocked) })
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
			io.WriteString(w, sse("BLOCK-DONE"))
		case !strings.Contains(body, "ZDX Orchestrator"):
			io.WriteString(w, sse("WORKER-ANSWER"))
		case toolResult && lastToolUseID(body) == "toolu_send2":
			io.WriteString(w, sse("QUEUED-TWO"))
		case toolResult && lastToolUseID(body) == "toolu_send1":
			call("toolu_send2", "Send_Thread_Message", map[string]any{"thread_id": id, "message": "SECOND-PROMPT"})
		case toolResult && lastToolResult(body)["ok"] == false:
			io.WriteString(w, sse("CREATE-REFUSED"))
		case toolResult:
			io.WriteString(w, sse("STARTED-WORKER"))
		case strings.Contains(text, "[worker update]"):
			io.WriteString(w, sse("REVIEWED"))
		case strings.Contains(text, "please queue two"):
			call("toolu_send1", "Send_Thread_Message", map[string]any{"thread_id": id, "message": "BLOCK-PROMPT"})
		case strings.Contains(text, "please start a worker"):
			if swap != "" {
				installRunner(t, swap, path)
			}
			call("toolu_create", "Create_Thread", map[string]any{"prompt": "PAIR-TASK", "title": "pair worker", "model": mockModel, "root": root})
		default:
			io.WriteString(w, sse("OK"))
		}
	})
	root = r.h.RootForChat(-100)
	installRunner(t, current, path)
	r.runner = path
	r.restartService()
	r.waitFor("the coordinator again", 30*time.Second, func() bool { return r.settled(realThread) })
	time.Sleep(300 * time.Millisecond) // the bridge resubscribes
	msgID := int64(100)
	send := func(text string) {
		msgID++
		r.h.Dispatch(context.Background(), userMessage(t, msgID, text))
	}
	settle := func(what string) {
		t.Helper()
		r.waitFor(what, 60*time.Second, func() bool { return r.settled(realThread) })
		r.h.Wait()
	}

	// 1. Each old build refuses the orchestrator turn before it runs
	// anything.
	for i, bin := range old {
		installRunner(t, bin, path)
		before := r.pairingCounts()
		from := r.tg.count()
		text := fmt.Sprintf("please start a worker (old %d)", i)
		send(text)
		var refused map[string]any
		r.waitFor("the refused turn", 30*time.Second, func() bool {
			for _, in := range r.keptInputs() {
				if in["text"] == text && in["state"] != "pending" {
					refused = in
					return true
				}
			}
			return false
		})
		settle("settled after the refusal")
		if after := r.pairingCounts(); after != before {
			t.Fatalf("%s: a refused turn changed %+v into %+v", bin, before, after)
		}
		if refused["state"] != "not_started" || !strings.Contains(fmt.Sprint(refused["reason"]), "worker_exec") {
			t.Fatalf("%s: the refused message is kept not_started with the reason: %v", bin, refused)
		}
		t.Logf("%s refused: %s\nTelegram:\n%s", filepath.Base(bin), refused["reason"], strings.Join(r.workerTG(from), "\n"))
	}
	if workers, err := r.eng.ListWorkers(context.Background(), nil); err != nil || len(workers) != 0 {
		t.Fatalf("no worker: %+v %v", workers, err)
	}

	// 1b. Replaced during a turn the current build started: the thread
	// control that would create the worker starts the old build, which
	// refuses it before it acts. The model sees the failed tool and ends
	// its turn; no worker exists, none ran, no worker event.
	installRunner(t, current, path)
	mu.Lock()
	midTurn = old[0]
	mu.Unlock()
	before := r.pairingCounts()
	send("please start a worker (mid-turn)")
	r.waitFor("the refused tool's answer", 60*time.Second, func() bool { return r.sent("CREATE-REFUSED") })
	settle("settled after the mid-turn refusal")
	if after := r.pairingCounts(); after.workerThreads != 0 || after.workerEvents != before.workerEvents || after.notices != before.notices || after.requests != before.requests+2 {
		t.Fatalf("the turn's two model requests only, no worker: %+v -> %+v", before, after)
	}
	r.mu.Lock()
	toolOut := lastToolResult(r.requests[len(r.requests)-1])
	r.mu.Unlock()
	if !strings.Contains(fmt.Sprint(toolOut), "unexpected argument '--worker-exec'") {
		t.Fatalf("the tool says why: %v", toolOut)
	}

	// 2. The current runner, installed without a restart: the next message
	// runs, its worker once, its result reviewed once.
	installRunner(t, current, path)
	send("please start a worker")
	r.waitFor("the review", 60*time.Second, func() bool { return r.countPrefix(5, "REVIEWED") == 1 })
	settle("settled after the worker")
	threadID := realThread
	workers, err := r.eng.ListWorkers(context.Background(), &threadID)
	if err != nil || len(workers) != 1 {
		t.Fatalf("one worker: %+v %v", workers, err)
	}
	mu.Lock()
	worker = workers[0].ThreadID
	mu.Unlock()
	if n, s := r.countPrefix(5, "✅ Worker"), len(r.sendsOf("STARTED-WORKER")); n != 1 || s != 1 {
		t.Fatalf("one notice and one orchestrator answer: %d %d", n, s)
	}

	// 3. Rolled back while the worker works: its running prompt (a process
	// of the current build) finishes; the waiting one starts the old build,
	// which refuses it.
	send("please queue two")
	r.waitFor("the orchestrator answer", 60*time.Second, func() bool { return r.sent("QUEUED-TWO") })
	select {
	case <-blocked:
	case <-time.After(30 * time.Second):
		t.Fatal("the running prompt never asked the model")
	}
	if w, err := r.eng.GetWorker(context.Background(), worker); err != nil || w == nil || w.Status != "running" || w.QueueDepth != 1 {
		t.Fatalf("one prompt runs, one waits: %+v %v", w, err)
	}
	installRunner(t, old[0], path)
	before = r.pairingCounts()
	from := r.tg.count()
	open()
	r.waitFor("both results", 60*time.Second, func() bool {
		return r.countPrefix(5, "✅ Worker") == 2 && r.countPrefix(5, "❌ Worker") == 1
	})
	settle("settled after the rollback")
	w, err := r.eng.GetWorker(context.Background(), worker)
	if err != nil || w == nil || w.Status != "failed" || w.LastError == nil || !strings.Contains(*w.LastError, "--worker-exec") {
		t.Fatalf("the waiting prompt fails at its start, saying why: %+v %v", w, err)
	}
	after := r.pairingCounts()
	if after.requests != before.requests || after.updates != before.updates || after.users != before.users {
		t.Fatalf("no model request, review, or saved message after the rollback: %+v -> %+v", before, after)
	}
	if n := r.countPrefix(5, "REVIEWED"); n != 1 {
		t.Fatalf("no review ran: %d", n)
	}
	for _, m := range threadMessages(r, worker, "user") {
		if strings.Contains(m, "SECOND-PROMPT") {
			t.Fatal("the refused prompt was saved in the worker's thread")
		}
	}
	updates := 0
	for _, s := range r.keptStates() {
		if strings.HasPrefix(s, "not_started:[worker update]") {
			updates++
		}
	}
	if updates != 2 {
		t.Fatalf("both refused reviews are kept not_started: %q", r.keptStates())
	}
	t.Logf("rollback, Telegram:\n%s", strings.Join(r.workerTG(from), "\n"))

	// 4. Still rolled back: a mirror topic's message and cancel_worker
	// decide on workers, so the old build refuses them; nothing is queued.
	mirror := "telegram--100-topic-9"
	meta := fmt.Sprintf(`{"type":"meta","schema_version":1,"alias_to":%q,"worker_topic":true,"ts":"2026-01-01T00:00:00Z"}`, worker)
	if err := os.WriteFile(filepath.Join(r.home, "threads", mirror+".jsonl"), []byte(meta+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	topic := int64(9)
	before = r.pairingCounts()
	in := userMessage(t, 900, "MIRROR-MESSAGE")
	in.Message.ThreadID = &topic
	r.h.Resolver = ServiceResolver{Engine: r.eng}
	r.h.Dispatch(context.Background(), in)
	r.waitFor("the refusal in the mirror topic", 20*time.Second, func() bool { return r.countPrefix(9, "❌ Couldn't queue to the worker") == 1 })
	r.h.Wait()
	if _, err := r.eng.CancelWorker(context.Background(), worker); err == nil || !strings.Contains(err.Error(), "unexpected argument '--worker-exec'") {
		t.Fatalf("cancel_worker with the old build: %v", err)
	}
	if w, err := r.eng.GetWorker(context.Background(), worker); err != nil || w == nil || w.QueueDepth != 0 || w.Status != "failed" {
		t.Fatalf("nothing queued or changed: %+v %v", w, err)
	}
	if after := r.pairingCounts(); after != before || r.countPrefix(9, "📨 Queued") != 0 {
		t.Fatalf("a refused worker operation changed %+v into %+v", before, after)
	}
	for _, c := range r.tg.of("sendMessage") {
		if s, _ := c.body["text"].(string); strings.HasPrefix(s, "❌ Couldn't queue") {
			t.Logf("mirror topic: %s", s)
		}
	}

	// 5. The current runner again: the next message runs.
	installRunner(t, current, path)
	send("please start a worker")
	r.waitFor("the review", 60*time.Second, func() bool { return r.countPrefix(5, "REVIEWED") == 2 })
	settle("settled at the end")
	if n := len(r.sendsOf("STARTED-WORKER")); n != 2 {
		t.Fatalf("two orchestrator answers: %d", n)
	}
	t.Logf("kept inputs: %q", r.keptStates())
	if r.eng.Require(context.Background(), engine.CapWorkerMirrorRoute) != nil {
		t.Fatal("the coordinator reports worker_mirror_route")
	}
}
