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
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// ServedThreadControls are the orchestrator tools this coordinator runs
// for a persistent-profile turn; the model is offered no other thread
// control (child input thread_controls).
var ServedThreadControls = []string{"Create_Thread", "Send_Thread_Message", "Get_Thread_Status", "Update_Thread", "Remove_Thread_Prompt", "Cancel_Thread"}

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
	// model is the `-m` its prompts run with ("" follows the root's config).
	model       string
	status      string
	queue       []queuedPrompt
	steers      []json.RawMessage
	latestFinal *string
	lastError   *string
	// running: a loop runs its queue; stop ends the running prompt, and
	// cancelling says a cancel did (it then ends cancelled).
	running    bool
	stop       func()
	cancelling bool
	// run is the steering of the running prompt, nil when it takes none.
	run *runSteer
}

// runSteer is one running prompt's steering, as the engine service's
// RunSteer: its steer file (`zdx exec --steer-file`), the steers written to
// it, and what the child reported.
type runSteer struct {
	path    string
	open    bool
	pending []pendingSteer
}

type pendingSteer struct {
	id        uint64
	text      string
	requester string
}

type queuedPrompt struct {
	ID        uint64  `json:"id"`
	Text      string  `json:"text"`
	Requester string  `json:"requester_thread_id"`
	SteerID   *uint64 `json:"steer_id,omitempty"`
}

// snapshot is the worker as Rust's WorkerSnapshot.
func (w *worker) snapshot() json.RawMessage {
	queue := w.queue
	if queue == nil {
		queue = []queuedPrompt{}
	}
	v := map[string]any{
		"thread_id": w.id, "owner_thread_id": w.owner, "root": w.root, "status": w.status,
		"queue_depth": len(w.queue), "queue": queue, "latest_final_text": w.latestFinal, "last_error": w.lastError,
		"mirror_url": nil, "current_tool": nil, "current_tool_input": nil,
		"seconds_since_last_activity": nil, "turn_elapsed_seconds": nil,
	}
	if len(w.steers) > 0 {
		v["steers"] = w.steers
	}
	data, _ := json.Marshal(v)
	return data
}

// receipt is one steer receipt (Rust SteerReceipt).
func receipt(id uint64, state string, promptID *uint64, reason string) json.RawMessage {
	v := map[string]any{"steer_id": id, "state": state}
	if promptID != nil {
		v["prompt_id"] = *promptID
	}
	if reason != "" {
		v["reason"] = reason
	}
	data, _ := json.Marshal(v)
	return data
}

// recordReceipt keeps r as w's receipt of its steer (replacing an older
// one), the newest 20.
func (w *worker) recordReceipt(r json.RawMessage) {
	var id struct {
		SteerID uint64 `json:"steer_id"`
	}
	_ = json.Unmarshal(r, &id)
	for i, old := range w.steers {
		var o struct {
			SteerID uint64 `json:"steer_id"`
		}
		if json.Unmarshal(old, &o) == nil && o.SteerID == id.SteerID {
			w.steers[i] = r
			return
		}
	}
	w.steers = append(w.steers, r)
	if len(w.steers) > 20 {
		w.steers = w.steers[len(w.steers)-20:]
	}
}

// workerState is the Server's worker bookkeeping (under s.mu).
type workerState struct {
	byID         map[string]*worker
	nextPromptID uint64
	// ctl is held while a thread-control call is answered and applied:
	// no worker starts or ends a prompt meanwhile, so the runner decides
	// on the workers exactly as they are.
	ctl sync.Mutex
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
	s.workers.ctl.Lock()
	defer s.workers.ctl.Unlock()
	s.mu.Lock()
	workers := []json.RawMessage{}
	cancelling := []string{}
	steerFiles := map[string]string{}
	for _, w := range s.workers.byID {
		workers = append(workers, w.snapshot())
		if w.cancelling {
			cancelling = append(cancelling, w.id)
		}
		if w.run != nil && w.run.open && !w.cancelling && w.status == "running" {
			steerFiles[w.id] = w.run.path
		}
	}
	next := s.workers.nextPromptID + 1
	s.mu.Unlock()
	line, _ := json.Marshal(map[string]any{"op": "coordinator_thread_control", "owner_thread_id": threadID, "config_root": configRoot,
		"tool": tool, "input": input, "workers": workers, "cancelling": cancelling, "steer_files": steerFiles, "next_prompt_id": next})
	reply, err := s.runThreadOp(context.Background(), line, nil, false)
	if err != nil {
		// The call may have written (a worker thread, a title): never run
		// again; the tool says it failed.
		return refuse("internal", err.Error())
	}
	var answer struct {
		Reply        string          `json:"reply"`
		Message      string          `json:"message"`
		Output       json.RawMessage `json:"output"`
		NextPromptID uint64          `json:"next_prompt_id"`
		Workers      []struct {
			ThreadID string            `json:"thread_id"`
			Owner    string            `json:"owner_thread_id"`
			Root     string            `json:"root"`
			Status   string            `json:"status"`
			Queue    []queuedPrompt    `json:"queue"`
			Steers   []json.RawMessage `json:"steers"`
		} `json:"workers"`
		Effects []struct {
			Effect    string  `json:"effect"`
			ThreadID  string  `json:"thread_id"`
			Root      string  `json:"root"`
			ExecModel *string `json:"exec_model"`
			SteerID   uint64  `json:"steer_id"`
			Text      string  `json:"text"`
			Requester string  `json:"requester_thread_id"`
		} `json:"effects"`
	}
	if json.Unmarshal(reply, &answer) != nil || answer.Reply != "thread_control" {
		return refuse("internal", "the runner did not run the thread control: "+answer.Message)
	}
	s.mu.Lock()
	if answer.NextPromptID > 0 {
		s.workers.nextPromptID = answer.NextPromptID - 1
	}
	for _, e := range answer.Effects {
		if e.Effect == "spawn" && s.workers.byID[e.ThreadID] == nil {
			model := ""
			if e.ExecModel != nil {
				model = *e.ExecModel
			}
			s.workers.byID[e.ThreadID] = &worker{id: e.ThreadID, root: e.Root, model: model, status: "queued"}
		}
	}
	for _, c := range answer.Workers {
		w := s.workers.byID[c.ThreadID]
		if w == nil {
			continue
		}
		w.owner, w.queue, w.steers = c.Owner, c.Queue, c.Steers
		// A running prompt's status is this coordinator's own.
		if !(w.status == "running" && c.Status == "running") {
			w.status = c.Status
		}
	}
	for _, e := range answer.Effects {
		w := s.workers.byID[e.ThreadID]
		if w == nil {
			continue
		}
		switch e.Effect {
		case "stop":
			// Before its process started, the prompt then never starts.
			w.cancelling = true
			if w.run != nil {
				w.run.open = false
			}
			if w.stop != nil {
				w.stop()
			}
		case "steer_pending":
			if w.run != nil {
				w.run.pending = append(w.run.pending, pendingSteer{id: e.SteerID, text: e.Text, requester: e.Requester})
			}
		case "close_steer":
			if w.run != nil {
				w.run.open = false
			}
		}
	}
	// The workers the turn created or prompted (Rust's touched_worker_id).
	var out struct {
		OK   bool `json:"ok"`
		Data struct {
			ThreadID string `json:"thread_id"`
			Worker   struct {
				ThreadID string `json:"thread_id"`
			} `json:"worker"`
		} `json:"data"`
	}
	if (strings.EqualFold(tool, "Create_Thread") || strings.EqualFold(tool, "Send_Thread_Message")) && json.Unmarshal(answer.Output, &out) == nil && out.OK {
		if id := out.Data.ThreadID; id != "" {
			touched(id)
		} else if id := out.Data.Worker.ThreadID; id != "" {
			touched(id)
		}
	}
	for _, w := range s.workers.byID {
		if len(w.queue) > 0 && !w.running {
			w.running = true
			s.workers.wg.Add(1)
			go s.runWorker(w)
		}
	}
	s.mu.Unlock()
	return answer.Output
}

// runWorker runs w's prompts in order until its queue is empty.
func (s *Server) runWorker(w *worker) {
	defer s.workers.wg.Done()
	for {
		s.workers.ctl.Lock()
		s.mu.Lock()
		if len(w.queue) == 0 || s.ctx.Err() != nil {
			w.running = false
			s.mu.Unlock()
			s.workers.ctl.Unlock()
			return
		}
		p := w.queue[0]
		w.queue = w.queue[1:]
		w.status = "running"
		w.run = s.newRunSteer(w.id)
		s.mu.Unlock()
		s.workers.ctl.Unlock()
		res := s.execWorker(w, p)
		text, err := res.text, res.err
		s.workers.ctl.Lock()
		s.mu.Lock()
		steers := s.settleWorkerSteers(w, res, w.cancelling)
		status := "completed"
		switch {
		case err != nil && w.cancelling:
			status = "cancelled"
		case err != nil:
			status = "failed"
		}
		if err != nil {
			msg := err.Error()
			w.lastError = &msg
		} else {
			w.latestFinal, w.lastError = &text, nil
		}
		w.status, w.stop, w.cancelling = status, nil, false
		if w.run != nil {
			_ = os.Remove(w.run.path)
			w.run = nil
		}
		s.workers.updating[p.Requester]++
		s.mu.Unlock()
		s.workers.ctl.Unlock()
		s.queueWorkerUpdate(w, p.Requester, status, text, err, steers)
	}
}

// execResult is how one worker prompt ended: its answer or error, and the
// steer reports its child wrote.
type execResult struct {
	text     string
	err      error
	injected map[string]bool
	closed   bool
}

// execWorker runs one prompt as `zdx --root ROOT --thread ID exec` of the
// runner (the Rust service's worker runner: activity kind worker, parent
// the orchestrator, `--steer-file` when the prompt takes steers), and reads
// its JSONL stdout as Rust does (run_child_streaming): the turn's answer,
// the steers it added (user_message_injected), and its closing steer
// marker.
func (s *Server) execWorker(w *worker, p queuedPrompt) execResult {
	fail := func(err error) execResult { return execResult{err: err} }
	f, err := os.CreateTemp("", "zdx-worker-prompt-*.md")
	if err != nil {
		return fail(err)
	}
	defer os.Remove(f.Name())
	_, werr := f.WriteString(p.Text)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fail(werr)
	}
	args := []string{"--root", w.root, "--thread", w.id, "exec", "--prompt-file", f.Name()}
	s.mu.Lock()
	if w.run != nil {
		args = append(args, "--steer-file", w.run.path)
	}
	s.mu.Unlock()
	if w.model != "" {
		args = append(args, "-m", w.model)
	}
	args = append(args, "--activity-kind", "worker", "--activity-parent-thread-id", w.owner)
	cmd := exec.Command(s.Runner, args...)
	cmd.Dir = w.root
	if s.ctx.Err() != nil {
		return fail(fmt.Errorf("the coordinator is stopping"))
	}
	cmd.Env = runnerEnv(Turn{Home: s.Home, Env: s.Env})
	var stdout bytes.Buffer
	stderr := &tail{}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	prepare(cmd)
	s.mu.Lock()
	if w.cancelling {
		s.mu.Unlock()
		return fail(fmt.Errorf("cancelled"))
	}
	if err := cmd.Start(); err != nil {
		s.mu.Unlock()
		return fail(err)
	}
	w.stop = func() { kill(cmd) }
	s.mu.Unlock()
	log.Printf("zdx-go coordinator: worker %s of thread %s runs (pid %d)", w.id, w.owner, cmd.Process.Pid)
	waitErr := cmd.Wait()
	res := execResult{injected: map[string]bool{}}
	var turn *struct {
		Status struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"status"`
		FinalText string `json:"final_text"`
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line == steerClosedLine {
			res.closed = true
			continue
		}
		var ev struct {
			Type   string `json:"type"`
			ID     string `json:"id"`
			Status struct {
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"status"`
			FinalText string `json:"final_text"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "user_message_injected":
			res.injected[ev.ID] = true
		case "turn_finished":
			t := ev
			turn = &struct {
				Status struct {
					Status  string `json:"status"`
					Message string `json:"message"`
				} `json:"status"`
				FinalText string `json:"final_text"`
			}{Status: t.Status, FinalText: t.FinalText}
		}
	}
	switch {
	case turn != nil && turn.Status.Status == "failed":
		res.err = fmt.Errorf("Subagent turn failed: %s", turn.Status.Message)
	case waitErr != nil:
		if msg := stderr.lines(5); msg != "" {
			res.err = fmt.Errorf("Subagent failed: %s", msg)
		} else {
			res.err = fmt.Errorf("Subagent failed: %v", waitErr)
		}
	case turn == nil || strings.TrimSpace(turn.FinalText) == "":
		res.err = fmt.Errorf("Subagent returned empty output")
	default:
		res.text = turn.FinalText
	}
	return res
}

// steerClosedLine is the line `zdx exec --steer-file` writes once every
// steer report is out (Rust STEER_CLOSED_LINE).
const steerClosedLine = `{"type":"steer_closed"}`

// newRunSteer is a prompt's steering: a new steer file under
// $ZDX_HOME/run/steer (the runner creates it on the first steer), or nil
// when that directory cannot be made (the prompt then takes no steers).
func (s *Server) newRunSteer(workerID string) *runSteer {
	dir := filepath.Join(s.Home, "run", "steer")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("zdx-go coordinator: worker %s takes no steers: %v", workerID, err)
		return nil
	}
	name, err := newID()
	if err != nil {
		return nil
	}
	return &runSteer{path: filepath.Join(dir, workerID+"-"+name+".jsonl"), open: true}
}

// settleWorkerSteers ends the steers of w's prompt that just ended (s.mu held),
// as the engine service settles a local worker's (`settle_steers`): a
// steer the child added is injected; else a cancel dropped it; else, when
// the child closed its reports, it is queued as the next prompt
// (turn_ended), behind the ones already waiting; else whether it was read
// is unknown, and it is not sent again. Returns the receipts.
func (s *Server) settleWorkerSteers(w *worker, res execResult, cancelled bool) []json.RawMessage {
	if w.run == nil {
		return nil
	}
	var out []json.RawMessage
	for _, st := range w.run.pending {
		var r json.RawMessage
		switch {
		case res.injected[strconv.FormatUint(st.id, 10)]:
			r = receipt(st.id, "injected", nil, "")
		case cancelled:
			r = receipt(st.id, "discarded", nil, "")
		case res.closed:
			s.workers.nextPromptID++
			id := s.workers.nextPromptID
			steerID := st.id
			w.queue = append(w.queue, queuedPrompt{ID: id, Text: st.text, Requester: st.requester, SteerID: &steerID})
			r = receipt(st.id, "queued", &id, "turn_ended")
		default:
			r = receipt(st.id, "uncertain", nil, "")
		}
		w.recordReceipt(r)
		out = append(out, r)
	}
	if len(out) > 0 {
		log.Printf("zdx-go coordinator: worker %s: settled %d steers (closed %t, cancelled %t)", w.id, len(out), res.closed, cancelled)
	}
	return out
}

// queueWorkerUpdate queues a finished prompt's `[worker update]` (Rust's
// text) on the orchestrator thread that queued it, as its own turn: routed
// to the owner's route and held for the renderer, never steered into a
// running turn (update_delivery = "queue").
func (s *Server) queueWorkerUpdate(w *worker, owner, status, text string, runErr error, steers []json.RawMessage) {
	defer func() {
		s.mu.Lock()
		s.workers.updating[owner]--
		s.mu.Unlock()
	}()
	event := map[string]any{"owner_thread_id": owner, "worker_thread_id": w.id, "status": status,
		"final_text": nil, "error": nil, "mirror_url": nil}
	if len(steers) > 0 {
		event["steers"] = steers
	}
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
