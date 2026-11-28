//go:build unix

package coordinator

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"syscall"
	"time"
)

// ReleaseTimeout bounds a delivery hold: a turn not released this long
// after it ended frees its thread (an undelivered reply is lost), as in the
// Rust service (RELEASE_TIMEOUT in crates/zdx-engine/src/orchestration/runtime.rs).
var ReleaseTimeout = 10 * time.Minute

// holderRef is who delivers a held turn's reply: a subscription (the
// follower that submitted the turn, or the renderer), and whether its hold
// may go to the replay renderer when it leaves before it delivered.
type holderRef struct {
	sub    *subscriber
	replay bool
}

// hold is a routed thread waiting for the delivery of one turn's reply,
// the Rust service's Hold: the thread's run lease stays held, the next
// queued input waits, and only the holder's token may record the
// delivery or release the turn.
type hold struct {
	turnID uint64
	holder holderRef
	// started: a delivery record came in, so the turn is never replayed.
	started bool
	// record is the latest record of this turn, as sent.
	record json.RawMessage
	// stuck: marking a started delivery unknown failed; wait for the
	// timeout or a forced release.
	stuck bool
	reply replayReply
	lease *os.File
}

// replayReply is what a replay renders.
type replayReply struct {
	route     Route
	status    string
	finalText string
	errText   string
}

// notifyLocked wakes every held thread (s.mu held).
func (s *Server) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// newHold is the hold of a routed turn that just ended, or nil: held for
// q.holder, its follower or the renderer of a turn nobody follows. A
// holder that is gone keeps the hold only when its reply may be replayed.
func (s *Server) newHold(q *queued, turnID uint64, last finished) *hold {
	holder := q.holder
	if q.turn.Route == nil || holder == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, subscribed := s.subs[holder.sub]; !holder.replay && !subscribed {
		return nil
	}
	status := last.Status.Status
	if status == "" {
		status = "failed"
	}
	h := &hold{turnID: turnID, holder: *holder, lease: q.turn.Lease, reply: replayReply{
		route: *q.turn.Route, status: status, finalText: last.FinalText,
	}}
	if status == "failed" {
		h.reply.errText = last.Status.Message
	}
	return h
}

// currentRenderer is the subscribed renderer as a holder, or nil.
func (s *Server) currentRenderer() *holderRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		if sub.renderer {
			return &holderRef{sub: sub, replay: sub.replay}
		}
	}
	return nil
}

// waitForLease takes threadID's run lease, waiting while another run holds
// it; nil when ctx ends first or the lease cannot be taken (the attempt
// then reports why and keeps the input not_started).
func (s *Server) waitForLease(ctx context.Context, home, threadID string) *os.File {
	logged := false
	for {
		lease, err := lockLease(home, threadID)
		if err == nil {
			return lease
		}
		if !errors.Is(err, errBusy) {
			return nil
		}
		if !logged {
			log.Printf("zdx-go coordinator: thread %s: another run holds the thread; the queued input waits for it", threadID)
			logged = true
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// orphan is what waitForRelease does about a hold whose owner is gone.
type orphan int

const (
	orphanWait orphan = iota
	orphanRelease
	orphanMarkUnknown
	orphanReplay
)

// orphanAction ports orphan_action: an owner still subscribed (or a stuck
// hold) waits; gone after its delivery started: mark the pending items
// unknown, or release when none is pending; gone before: hand the hold to
// the replay renderer when the owner opted in (or wait for one), else
// release. s.mu held; a replay moves the hold to the renderer.
func (s *Server) orphanAction(h *hold) (orphan, *subscriber) {
	if _, subscribed := s.subs[h.holder.sub]; subscribed || h.stuck {
		return orphanWait, nil
	}
	if h.started {
		if hasPending(h.record) {
			return orphanMarkUnknown, nil
		}
		return orphanRelease, nil
	}
	if !h.holder.replay {
		return orphanRelease, nil
	}
	for sub := range s.subs {
		if sub.renderer && sub.replay {
			h.holder = holderRef{sub: sub, replay: true}
			return orphanReplay, sub
		}
	}
	return orphanWait, nil
}

// hasPending reports whether a delivery record has an item still pending.
func hasPending(record json.RawMessage) bool {
	var r struct {
		Items []struct {
			Status string `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(record, &r) != nil {
		return false
	}
	for _, item := range r.Items {
		if item.Status == "pending" {
			return true
		}
	}
	return false
}

// waitForRelease waits until h ends: released by its holder, ReleaseTimeout
// after the turn ended, or settled here when its holder goes away.
func (s *Server) waitForRelease(threadID string, h *hold) {
	deadline := time.Now().Add(ReleaseTimeout)
	for {
		s.mu.Lock()
		changed := s.changed
		th := s.threads[threadID]
		if th == nil || th.held != h {
			s.mu.Unlock()
			return
		}
		action, renderer := s.orphanAction(h)
		record := h.record
		s.mu.Unlock()
		switch action {
		case orphanRelease:
			log.Printf("zdx-go coordinator: thread %s turn %d: hold owner gone; releasing the turn", threadID, h.turnID)
			s.clearHold(threadID, h)
			return
		case orphanReplay:
			log.Printf("zdx-go coordinator: thread %s turn %d: hold owner gone before delivering; replaying the turn to the renderer", threadID, h.turnID)
			ev := map[string]any{"type": "turn_replay", "thread_id": threadID, "turn_id": h.turnID,
				"route": h.reply.route, "status": h.reply.status, "final_text": h.reply.finalText, "error": nil}
			if h.reply.errText != "" {
				ev["error"] = h.reply.errText
			}
			s.emitTo(renderer, ev)
			continue
		case orphanMarkUnknown:
			line, _ := json.Marshal(map[string]any{"op": "record_delivery", "thread_id": threadID, "record": record})
			reply, err := s.runThreadOp(context.Background(), line, h.lease, true)
			if err == nil && replyIs(reply, "delivery_recorded") {
				log.Printf("zdx-go coordinator: thread %s turn %d: hold owner gone mid-delivery; pending items marked unknown", threadID, h.turnID)
				s.clearHold(threadID, h)
				return
			}
			log.Printf("zdx-go coordinator: thread %s turn %d: could not mark an interrupted delivery unknown (%v %s); the thread stays held until the release timeout", threadID, h.turnID, err, reply)
			s.mu.Lock()
			h.stuck = true
			s.mu.Unlock()
			continue
		}
		select {
		case <-changed:
		case <-time.After(time.Until(deadline)):
			log.Printf("zdx-go coordinator: thread %s turn %d: never released; continuing (an undelivered reply is lost)", threadID, h.turnID)
			s.clearHold(threadID, h)
			return
		}
	}
}

func replyIs(reply []byte, kind string) bool {
	var head struct {
		Reply string `json:"reply"`
	}
	return json.Unmarshal(reply, &head) == nil && head.Reply == kind
}

func (s *Server) clearHold(threadID string, h *hold) {
	s.mu.Lock()
	if th := s.threads[threadID]; th != nil && th.held == h {
		th.held = nil
	}
	s.notifyLocked()
	s.mu.Unlock()
}

// emitTo sends ev to one subscription only.
func (s *Server) emitTo(sub *subscriber, ev map[string]any) {
	data, err := json.Marshal(map[string]any{"reply": "event", "event": ev})
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.subs[sub]; !ok {
		return
	}
	select {
	case sub.out <- data:
	default:
		delete(s.subs, sub)
		sub.close()
		s.notifyLocked()
	}
}

// releaseOp ends a hold: only with the hold's token, or force. A turn not
// held (released already, or never held) is fine.
func (s *Server) releaseOp(conn net.Conn, line []byte) {
	var req struct {
		ThreadID string  `json:"thread_id"`
		TurnID   uint64  `json:"turn_id"`
		Holder   *string `json:"holder"`
		Force    bool    `json:"force"`
	}
	if err := json.Unmarshal(line, &req); err != nil || req.ThreadID == "" {
		write(conn, errorReply("invalid", "release needs a thread_id and a turn_id"))
		return
	}
	if req.Holder == nil && !req.Force {
		write(conn, errorReply("invalid", "release needs the hold's `holder` token, or `force`"))
		return
	}
	s.mu.Lock()
	th := s.threads[req.ThreadID]
	if th == nil || th.held == nil || th.held.turnID != req.TurnID {
		s.mu.Unlock()
		write(conn, map[string]any{"reply": "ok"})
		return
	}
	if !req.Force && *req.Holder != th.held.holder.sub.token {
		s.mu.Unlock()
		write(conn, errorReply("conflict", "turn %d of thread '%s' is held by another client", req.TurnID, req.ThreadID))
		return
	}
	if req.Force {
		log.Printf("zdx-go coordinator: thread %s turn %d: hold released by force", req.ThreadID, req.TurnID)
	}
	th.held = nil
	s.notifyLocked()
	s.mu.Unlock()
	write(conn, map[string]any{"reply": "ok"})
}

// recordDelivery checks a record against the thread's hold, then has the
// runner write it (Rust writes every thread line). While the thread is
// held, the record must name the hold's turn and token; the turn then
// counts as started before anything is written, so it is never replayed,
// and the write runs under the hold's run lease.
func (s *Server) recordDelivery(ctx context.Context, conn net.Conn, line []byte) {
	var req struct {
		ThreadID string          `json:"thread_id"`
		Record   json.RawMessage `json:"record"`
		TurnID   *uint64         `json:"turn_id"`
		Holder   *string         `json:"holder"`
	}
	if err := json.Unmarshal(line, &req); err != nil || req.ThreadID == "" || len(req.Record) == 0 {
		write(conn, errorReply("invalid", "record_delivery needs a thread_id and a record"))
		return
	}
	var lease *os.File
	s.mu.Lock()
	if th := s.threads[req.ThreadID]; th != nil && th.held != nil {
		h := th.held
		if req.TurnID == nil || *req.TurnID != h.turnID || req.Holder == nil || *req.Holder != h.holder.sub.token {
			s.mu.Unlock()
			write(conn, errorReply("conflict", "thread '%s' is held for turn %d; a record for it must name that turn and its holder", req.ThreadID, h.turnID))
			return
		}
		h.started = true
		h.record = req.Record
		// A copy of the lease, so the write keeps the thread's lease even
		// when the hold ends meanwhile. Close-on-exec, set under ForkLock:
		// a worker process started meanwhile must not inherit the lease (it
		// would hold the thread for its whole run).
		if h.lease != nil {
			syscall.ForkLock.RLock()
			fd, err := syscall.Dup(int(h.lease.Fd()))
			if err == nil {
				syscall.CloseOnExec(fd)
			}
			syscall.ForkLock.RUnlock()
			if err == nil {
				lease = os.NewFile(uintptr(fd), h.lease.Name())
			}
		}
	}
	s.mu.Unlock()
	if lease != nil {
		defer lease.Close()
	}
	reply, err := s.runThreadOp(ctx, line, lease, false)
	if err != nil {
		write(conn, errorReply("internal", "%v", err))
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, _ = conn.Write(append(reply, '\n'))
}

// subscribeRenderer subscribes the one renderer (the bot): it gets every
// thread's events and holds the routed turns nobody follows; replay: it
// also takes the holds of followers that left before they delivered.
func (s *Server) subscribeRenderer(ctx context.Context, conn net.Conn, r *bufio.Reader, replay, oneThread bool) {
	if oneThread {
		write(conn, errorReply("invalid", "a renderer subscribes to every thread; `thread_id` applies only to observers"))
		return
	}
	token, err := newID()
	if err != nil {
		write(conn, errorReply("internal", "make a holder token: %v", err))
		return
	}
	sub := &subscriber{renderer: true, replay: replay, token: token, out: make(chan []byte, 1024), done: make(chan struct{})}
	s.mu.Lock()
	for other := range s.subs {
		if other.renderer {
			s.mu.Unlock()
			write(conn, errorReply("conflict", "another renderer is subscribed; only one may render this service's threads"))
			return
		}
	}
	s.subs[sub] = struct{}{}
	if replay {
		// A hold waiting for a replay renderer can go to this one.
		s.notifyLocked()
	}
	s.mu.Unlock()
	if !write(conn, map[string]any{"reply": "subscribed", "holder": token}) {
		s.unsubscribe(sub)
		return
	}
	s.stream(ctx, conn, r, sub)
}
