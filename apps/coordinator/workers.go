//go:build unix

package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// ServedThreadControls are the orchestrator tools this coordinator runs
// for a persistent-profile turn; the model is offered no other thread
// control (child input thread_controls).
var ServedThreadControls = []string{"Create_Thread", "Get_Thread_Status"}

func servedControl(tool string) bool {
	for _, name := range ServedThreadControls {
		if strings.EqualFold(name, tool) {
			return true
		}
	}
	return false
}

// worker is one worker thread this coordinator runs: an ordinary thread
// whose prompts run, one at a time, as `zdx --thread <id> exec` of the
// runner binary, created by an orchestrator thread's Create_Thread. Its
// results go back to that thread as `[worker update]` input (queued, never
// steered). Like the Rust service's WorkerManager, it lives in memory: a
// coordinator that stops stops its workers.
type worker struct {
	id, owner, root string
	status          string
	queue           []queuedPrompt
	latestFinal     *string
	lastError       *string
	stop            func()
}

type queuedPrompt struct {
	ID        uint64 `json:"id"`
	Text      string `json:"text"`
	Requester string `json:"requester_thread_id"`
	model     string
}

// snapshot is the worker as Rust's WorkerSnapshot.
func (w *worker) snapshot() json.RawMessage {
	queue := w.queue
	if queue == nil {
		queue = []queuedPrompt{}
	}
	data, _ := json.Marshal(map[string]any{
		"thread_id": w.id, "owner_thread_id": w.owner, "root": w.root, "status": w.status,
		"queue_depth": len(w.queue), "queue": queue, "latest_final_text": w.latestFinal, "last_error": w.lastError,
		"mirror_url": nil, "current_tool": nil, "current_tool_input": nil,
		"seconds_since_last_activity": nil, "turn_elapsed_seconds": nil,
	})
	return data
}

// workerState is the Server's worker bookkeeping (under s.mu).
type workerState struct {
	byID         map[string]*worker
	nextPromptID uint64
	// updating counts results whose update text is still being written,
	// per owner: the owner is not settled meanwhile.
	updating map[string]int
	wg       sync.WaitGroup
}

// ownerWorkers are owner's workers as Rust snapshots (s.mu held).
func (s *Server) ownerWorkers(owner string) []json.RawMessage {
	out := []json.RawMessage{}
	for _, w := range s.workers.byID {
		if w.owner == owner {
			out = append(out, w.snapshot())
		}
	}
	return out
}

// ownerBusy reports whether owner has a worker queued or running, or a
// result not yet queued as its update (s.mu held).
func (s *Server) ownerBusy(owner string) bool {
	if s.workers.updating[owner] > 0 {
		return true
	}
	for _, w := range s.workers.byID {
		if w.owner == owner && (w.status == "queued" || w.status == "running") {
			return true
		}
	}
	return false
}

// threadControl runs one thread-control call of threadID's running
// profile turn (Turn.ToolCall): Rust checks it against the thread's
// profile and runs the tool's own rules with this coordinator's workers
// (`zdx engine thread-op`); a worker it created is run here. The call acts
// for threadID only.
func (s *Server) threadControl(threadID, configRoot, tool string, input json.RawMessage, touched func(string)) json.RawMessage {
	refuse := func(code, message string) json.RawMessage {
		out, _ := json.Marshal(map[string]any{"ok": false, "error": map[string]string{"code": code, "message": message}})
		return out
	}
	if !servedControl(tool) {
		return refuse("not_served", fmt.Sprintf("`%s` is not served by this coordinator; it serves %s", tool, strings.Join(ServedThreadControls, " and ")))
	}
	s.mu.Lock()
	workers := s.ownerWorkers(threadID)
	s.workers.nextPromptID++
	promptID := s.workers.nextPromptID
	s.mu.Unlock()
	line, _ := json.Marshal(map[string]any{"op": "coordinator_thread_control", "owner_thread_id": threadID, "config_root": configRoot,
		"tool": tool, "input": input, "workers": workers, "next_prompt_id": promptID})
	reply, err := s.runThreadOp(context.Background(), line, nil, false)
	if err != nil {
		return refuse("internal", err.Error())
	}
	var answer struct {
		Reply   string          `json:"reply"`
		Message string          `json:"message"`
		Output  json.RawMessage `json:"output"`
		Created *struct {
			ThreadID  string  `json:"thread_id"`
			Owner     string  `json:"owner_thread_id"`
			Root      string  `json:"root"`
			Prompt    string  `json:"prompt"`
			PromptID  uint64  `json:"prompt_id"`
			ExecModel *string `json:"exec_model"`
		} `json:"created"`
	}
	if json.Unmarshal(reply, &answer) != nil || answer.Reply != "thread_control" {
		return refuse("internal", "the runner did not run the thread control: "+answer.Message)
	}
	if c := answer.Created; c != nil && c.Owner == threadID {
		model := ""
		if c.ExecModel != nil {
			model = *c.ExecModel
		}
		w := &worker{id: c.ThreadID, owner: threadID, root: c.Root, status: "queued",
			queue: []queuedPrompt{{ID: c.PromptID, Text: c.Prompt, Requester: threadID, model: model}}}
		s.mu.Lock()
		s.workers.byID[w.id] = w
		s.workers.wg.Add(1)
		s.mu.Unlock()
		touched(w.id)
		go s.runWorker(w)
	}
	return answer.Output
}

// runWorker runs w's prompts in order until its queue is empty.
func (s *Server) runWorker(w *worker) {
	defer s.workers.wg.Done()
	for {
		s.mu.Lock()
		if len(w.queue) == 0 || w.status == "cancelled" {
			s.mu.Unlock()
			return
		}
		p := w.queue[0]
		w.queue = w.queue[1:]
		w.status = "running"
		s.mu.Unlock()
		text, err := s.execWorker(w, p)
		s.mu.Lock()
		status := "completed"
		if err != nil {
			status = "failed"
			msg := err.Error()
			w.lastError = &msg
		} else {
			w.latestFinal, w.lastError = &text, nil
		}
		w.status = status
		w.stop = nil
		s.workers.updating[p.Requester]++
		s.mu.Unlock()
		s.queueWorkerUpdate(w, p.Requester, status, text, err)
	}
}

// execWorker runs one prompt as `zdx --root ROOT --thread ID exec` of the
// runner (the Rust service's worker runner: activity kind worker, parent
// the orchestrator), and returns its answer, its stdout trimmed.
func (s *Server) execWorker(w *worker, p queuedPrompt) (string, error) {
	f, err := os.CreateTemp("", "zdx-worker-prompt-*.md")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, werr := f.WriteString(p.Text)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return "", werr
	}
	args := []string{"--root", w.root, "--thread", w.id, "exec", "--prompt-file", f.Name()}
	if p.model != "" {
		args = append(args, "-m", p.model)
	}
	args = append(args, "--activity-kind", "worker", "--activity-parent-thread-id", w.owner)
	cmd := exec.Command(s.Runner, args...)
	cmd.Dir = w.root
	cmd.Env = runnerEnv(Turn{Home: s.Home, Env: s.Env})
	var stdout bytes.Buffer
	stderr := &tail{}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	prepare(cmd)
	if err := cmd.Start(); err != nil {
		return "", err
	}
	s.mu.Lock()
	w.stop = func() { kill(cmd) }
	s.mu.Unlock()
	log.Printf("zdx-go coordinator: worker %s of thread %s runs (pid %d)", w.id, w.owner, cmd.Process.Pid)
	if err := cmd.Wait(); err != nil {
		if msg := stderr.lines(5); msg != "" {
			return "", fmt.Errorf("Subagent failed: %s", msg)
		}
		return "", fmt.Errorf("Subagent failed: %v", err)
	}
	text := strings.TrimSpace(stdout.String())
	if text == "" {
		return "", fmt.Errorf("Subagent returned empty output")
	}
	return text, nil
}

// queueWorkerUpdate queues a finished prompt's `[worker update]` (Rust's
// text) on the orchestrator thread that queued it, as its own turn: routed
// to the owner's route and held for the renderer, never steered into a
// running turn (update_delivery = "queue").
func (s *Server) queueWorkerUpdate(w *worker, owner, status, text string, runErr error) {
	defer func() {
		s.mu.Lock()
		s.workers.updating[owner]--
		s.mu.Unlock()
	}()
	event := map[string]any{"owner_thread_id": owner, "worker_thread_id": w.id, "status": status,
		"final_text": nil, "error": nil, "mirror_url": nil}
	if runErr != nil {
		event["error"] = runErr.Error()
	} else {
		event["final_text"] = text
	}
	if s.ctx.Err() != nil {
		// A stopping coordinator stops its workers; their results are not
		// delivered, as a Rust service restart loses them.
		return
	}
	s.mu.Lock()
	th := s.threads[owner]
	var route *Route
	root := s.Root
	if th != nil {
		route = th.route
		if th.root != "" {
			root = th.root
		}
	}
	s.mu.Unlock()
	line, _ := json.Marshal(map[string]any{"op": "coordinator_worker_update", "event": event, "config_root": root})
	reply, err := s.runThreadOp(context.Background(), line, nil, false)
	var answer struct {
		Reply string `json:"reply"`
		Text  string `json:"text"`
	}
	if err != nil || json.Unmarshal(reply, &answer) != nil || answer.Reply != "text" || answer.Text == "" {
		log.Printf("zdx-go coordinator: worker %s: its result could not be written as an update for %s (%v %s); it is not delivered", w.id, owner, err, reply)
		return
	}
	t := Turn{Home: s.Home, Root: root, ThreadID: owner, Text: answer.Text, Client: "service", Route: route, Profile: true,
		Runner: s.Runner, Env: s.Env, HelloTimeout: s.HelloTimeout, CancelGrace: s.CancelGrace}
	t, in, err := Accept(t)
	if err != nil {
		log.Printf("zdx-go coordinator: worker %s: keep its update for %s: %v", w.id, owner, err)
		return
	}
	s.mu.Lock()
	th = s.threads[owner]
	if th == nil {
		th = &threadState{}
		s.threads[owner] = th
	}
	s.nextID++
	q := &queued{id: s.nextID, turn: t, input: in, kind: "worker_update"}
	th.queue = append(th.queue, q)
	start := th.running == nil && th.held == nil
	s.mu.Unlock()
	if start {
		go s.drainThread(s.ctx, owner)
	}
}

// stopWorkers stops every worker process (the coordinator is stopping).
func (s *Server) stopWorkers() {
	s.mu.Lock()
	for _, w := range s.workers.byID {
		w.queue = nil
		if w.stop != nil {
			w.stop()
		}
		if w.status == "queued" {
			w.status = "cancelled"
		}
	}
	s.mu.Unlock()
}

// openProfileThread has the runner open t's persistent-profile thread
// (create it when it does not exist); the error reply to send, or nil.
func (s *Server) openProfileThread(t Turn, profile *string) map[string]any {
	req := map[string]any{"op": "coordinator_open_profile_thread", "thread_id": t.ThreadID, "root": t.Root}
	if profile != nil {
		req["profile"] = *profile
	}
	line, _ := json.Marshal(req)
	reply, err := s.runThreadOp(context.Background(), line, nil, false)
	if err != nil {
		return errorReply("internal", "%v", err)
	}
	var answer struct {
		Reply   string  `json:"reply"`
		Message string  `json:"message"`
		Code    *string `json:"code"`
	}
	if json.Unmarshal(reply, &answer) != nil {
		return errorReply("internal", "the runner's answer cannot be read")
	}
	if answer.Reply != "thread_opened" {
		code := "invalid"
		if answer.Code != nil {
			code = *answer.Code
		}
		return errorReply(code, "%s", answer.Message)
	}
	return nil
}
