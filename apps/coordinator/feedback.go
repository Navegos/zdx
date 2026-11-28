//go:build unix

package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"time"
)

// Mini App feedback (`feedback_submit`), in the engine service's order
// (crates/zdx-engine/src/orchestration/feedback.rs): the runner checks,
// saves, and composes it (`coordinator_feedback_prepare`, nothing marked);
// this server marks the bundle queued (`coordinator_feedback_mark`) right
// before it queues the turn in its own queue, routed and held for the
// renderer as the service queues it, and removes the marker again when the
// queue step fails, so an error reply means nothing is queued and a retry
// queues it. A retry of a queued submission is `duplicate`.
//
// The gate is this server's, as the service's is in its process: at most
// FeedbackConcurrency submissions are saved at once (else `busy`), and one
// submission id is handled once at a time (else `in_flight`). Rust keys
// that on the resolved thread and the id; this server does not know the
// thread before the runner answers, so it keys on the id alone, which only
// adds an `in_flight` for one id sent to two threads at once (Rust answers
// one of them `id_conflict`). Its checks come before the runner's: a busy
// server answers `busy` to a body the runner would refuse.
const (
	FeedbackConcurrency = 2
	// FeedbackTimeout bounds the runner's save and compose (a voice note
	// is transcribed), as the bot's client bounds the request.
	FeedbackTimeout = 2 * time.Minute
)

type feedbackGate struct {
	permits  chan struct{}
	inFlight map[string]bool
}

type feedbackPrepared struct {
	Reply        string            `json:"reply"`
	Status       string            `json:"status"`
	Message      string            `json:"message"`
	Receipt      json.RawMessage   `json:"receipt"`
	ThreadID     string            `json:"thread_id"`
	SubmissionID string            `json:"submission_id"`
	Kind         string            `json:"kind"`
	Route        *Route            `json:"route"`
	Root         string            `json:"root"`
	Text         string            `json:"text"`
	Images       []json.RawMessage `json:"images"`
	Annotations  int               `json:"annotations"`
	Stale        bool              `json:"stale"`
	ArtifactName string            `json:"artifact_name"`
}

func (s *Server) feedbackSubmit(ctx context.Context, conn net.Conn, line []byte) {
	var req struct {
		ThreadID   string `json:"thread_id"`
		UserID     int64  `json:"user_id"`
		Root       string `json:"root"`
		Submission string `json:"submission"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		write(conn, errorReply("invalid", "decode feedback_submit: %v", err))
		return
	}
	var body struct {
		SubmissionID string `json:"submission_id"`
	}
	_ = json.Unmarshal([]byte(req.Submission), &body)

	s.mu.Lock()
	if s.feedback.permits == nil {
		s.feedback = feedbackGate{permits: make(chan struct{}, FeedbackConcurrency), inFlight: map[string]bool{}}
	}
	key := body.SubmissionID
	if key != "" && s.feedback.inFlight[key] {
		s.mu.Unlock()
		write(conn, errorReply("in_flight", "This feedback is still being sent. Try again in a moment."))
		return
	}
	select {
	case s.feedback.permits <- struct{}{}:
	default:
		s.mu.Unlock()
		write(conn, errorReply("busy", "Another feedback upload is in progress. Try again in a moment."))
		return
	}
	if key != "" {
		s.feedback.inFlight[key] = true
	}
	s.mu.Unlock()
	// th is the thread while this submission counts against its settled
	// state. The id leaves in_flight in the same step that thread can
	// settle: a client that sees it settled never gets in_flight for it.
	var th *threadState
	defer func() {
		s.mu.Lock()
		<-s.feedback.permits
		delete(s.feedback.inFlight, key)
		if th != nil {
			th.feedback--
		}
		s.mu.Unlock()
	}()

	prepare, _ := json.Marshal(map[string]any{"op": "coordinator_feedback_prepare", "thread_id": req.ThreadID, "user_id": req.UserID,
		"root": req.Root, "submission": req.Submission})
	opCtx, cancel := context.WithTimeout(context.WithValue(ctx, longOp{}, true), FeedbackTimeout)
	defer cancel()
	reply, err := s.runThreadOp(opCtx, prepare, nil, false)
	if err != nil {
		write(conn, errorReply("internal", "%v", err))
		return
	}
	var p feedbackPrepared
	if json.Unmarshal(reply, &p) != nil || p.Reply != "feedback_prepared" {
		// A refusal: relayed as the runner answered it.
		writeLine(conn, reply)
		return
	}
	if p.Status == "duplicate" {
		var receipt map[string]any
		if json.Unmarshal(p.Receipt, &receipt) != nil {
			write(conn, errorReply("internal", "the runner's feedback receipt cannot be read"))
			return
		}
		receipt["reply"] = "feedback"
		write(conn, receipt)
		return
	}
	if p.Status != "prepared" || p.Route == nil {
		write(conn, errorReply("internal", "the runner's prepared feedback cannot be read"))
		return
	}
	ordinary := p.Kind == "ordinary"
	submit := submitRequest{ThreadID: &p.ThreadID, Root: p.Root, Ordinary: ordinary, Route: p.Route, Text: p.Text,
		Images: p.Images, Follow: "none", Delivery: "queue"}
	if p.Kind != "worker_mirror" {
		if why := submit.refusal(); why != "" {
			// Before the marker: nothing is queued, a retry sends it again.
			write(conn, errorReply("invalid", "this feedback cannot be queued here: %s", why))
			return
		}
	}
	s.mu.Lock()
	th = s.threads[p.ThreadID]
	if th == nil {
		th = &threadState{}
		s.threads[p.ThreadID] = th
	}
	th.feedback++
	s.mu.Unlock()
	if err := s.markFeedback(ctx, p, true); err != nil {
		s.unmarkFeedback(p)
		write(conn, errorReply("internal", "%v", err))
		return
	}
	var inputID any
	if p.Kind == "worker_mirror" {
		if out := s.workerControl("enqueue_from_topic", p.ThreadID, p.Text); out["reply"] == "error" {
			s.unmarkFeedback(p)
			write(conn, out)
			return
		}
	} else {
		out := s.enqueue(ctx, submit)
		if out["reply"] != "submitted" {
			s.unmarkFeedback(p)
			write(conn, out)
			return
		}
		inputID = out["input_id"]
	}
	log.Printf("zdx-go coordinator: thread %s: artifact feedback queued (%d annotations)", p.ThreadID, p.Annotations)
	receipt := map[string]any{"reply": "feedback", "status": "queued", "thread_id": p.ThreadID, "annotations": p.Annotations,
		"stale": p.Stale, "artifact_name": p.ArtifactName, "route": p.Route}
	if inputID != nil {
		receipt["input_id"] = inputID
	}
	write(conn, receipt)
}

func (s *Server) markFeedback(ctx context.Context, p feedbackPrepared, queued bool) error {
	line, _ := json.Marshal(map[string]any{"op": "coordinator_feedback_mark", "thread_id": p.ThreadID, "submission_id": p.SubmissionID, "queued": queued})
	reply, err := s.runThreadOp(ctx, line, nil, false)
	if err != nil {
		return err
	}
	var answer struct {
		Reply   string `json:"reply"`
		Message string `json:"message"`
	}
	if json.Unmarshal(reply, &answer) != nil || answer.Reply != "feedback_marked" {
		return fmt.Errorf("the feedback marker was not written: %s", answer.Message)
	}
	return nil
}

// unmarkFeedback removes the marker of a bundle that was not queued, so a
// retry queues it; it is logged when that fails (a retry then answers
// duplicate), as the service logs it.
func (s *Server) unmarkFeedback(p feedbackPrepared) {
	if err := s.markFeedback(context.Background(), p, false); err != nil {
		log.Printf("zdx-go coordinator: feedback for thread %s was not queued, and its queued marker could not be removed; a retry will report a duplicate: %v", p.ThreadID, err)
	}
}

// enqueue queues an unfollowed submit (follow none, delivery queue, no
// rerun), as submit does: the turn of a routed one is held for the
// renderer subscribed as it starts.
func (s *Server) enqueue(ctx context.Context, req submitRequest) map[string]any {
	if why := req.refusal(); why != "" {
		return errorReply("invalid", "%s", why)
	}
	t := Turn{Home: s.Home, Root: req.Root, ThreadID: *req.ThreadID, Text: req.Text, Images: req.Images, Client: "service", Route: req.Route,
		Profile: !req.Ordinary, Runner: s.Runner, Env: s.Env, HelloTimeout: s.HelloTimeout, CancelGrace: s.CancelGrace}
	if t.Profile {
		if refusal := s.openProfileThread(t, nil, nil); refusal != nil {
			return refusal
		}
	}
	s.mu.Lock()
	th := s.threads[t.ThreadID]
	if th == nil {
		th = &threadState{}
		s.threads[t.ThreadID] = th
	}
	if len(th.queue) >= MaxQueued {
		s.mu.Unlock()
		return errorReply("busy", "thread %s has %d inputs waiting; retry later", t.ThreadID, MaxQueued)
	}
	// The run lease is taken when the input is accepted, as in submit: a
	// thread another run holds (a chat TUI, `zdx exec`) is a `conflict`
	// and nothing is queued.
	if refusal := s.acceptLease(th, t.ThreadID); refusal != nil {
		s.mu.Unlock()
		return refusal
	}
	s.mu.Unlock()
	t, in, err := Accept(t)
	if err != nil {
		s.releaseIdleLease(th)
		return errorReply("invalid", "%v", err)
	}
	s.mu.Lock()
	s.nextID++
	q := &queued{id: s.nextID, turn: t, input: in, kind: "user"}
	if req.Route != nil {
		th.route = req.Route
	}
	th.root, th.ordinary = t.Root, !t.Profile
	ahead := len(th.queue)
	if th.running != nil || th.held != nil {
		ahead++
	}
	th.queue = append(th.queue, q)
	start := th.running == nil && th.held == nil
	s.mu.Unlock()
	if start {
		go s.drainThread(ctx, t.ThreadID)
	}
	return map[string]any{"reply": "submitted", "thread_id": t.ThreadID, "input_id": q.id, "queued_ahead": ahead, "in_turn": false}
}
