package bot

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/gateway/internal/engine"
	"github.com/tallesborges/zdx/apps/gateway/internal/sandbox"
)

// Real-Rust checks of the ordinary Telegram delivery path and of what a
// service restart does to it today (SPEC §18 Routes and delivery holds,
// Completion delivery and restart semantics). Each test ends with
// requireRunner, so a run with sandbox.RustChatTurnsEnv=child fails unless
// the turns really ran in child processes.

// inFlightGate holds the first sendMessage whose text starts with prefix:
// reached closes when it arrives, and the send waits until open.
type inFlightGate struct {
	reached chan struct{}
	release chan struct{}
	hit     sync.Once
	opened  sync.Once
}

func holdSend(t *testing.T, tg *fakeTG, prefix string) *inFlightGate {
	g := &inFlightGate{reached: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(g.open)
	tg.setGate(func(method string, body map[string]any) {
		text, _ := body["text"].(string)
		if method != "sendMessage" || !strings.HasPrefix(text, prefix) {
			return
		}
		first := false
		g.hit.Do(func() { first = true; close(g.reached) })
		if first {
			<-g.release
		}
	})
	return g
}

func (g *inFlightGate) open() { g.opened.Do(func() { close(g.release) }) }

func (g *inFlightGate) wait(t *testing.T, r *realRust) {
	t.Helper()
	select {
	case <-g.reached:
	case <-time.After(30 * time.Second):
		t.Fatalf("the reply never reached Telegram\nservice log:\n%s", r.log())
	}
}

// threadState is the service's state of realThread.
func (r *realRust) threadState() engine.ThreadStatus {
	r.t.Helper()
	thread := realThread
	rep, err := r.eng.StatusReport(context.Background(), &thread)
	if err != nil || len(rep.Threads) != 1 {
		r.t.Fatalf("status: %+v %v", rep, err)
	}
	return rep.Threads[0]
}

// messages are the thread's saved message texts of one role, in order.
func (r *realRust) messages(role string) []string {
	var out []string
	for _, ev := range r.events(realThread, "message") {
		if ev["role"] == role {
			text, _ := ev["text"].(string)
			out = append(out, text)
		}
	}
	return out
}

// savedRecord is one delivery event of the thread file: its id, route, and
// each item's status and message id.
type savedRecord struct {
	id       string
	chat     any
	topic    any
	statuses []string
	ids      []any
}

// deliveries are the thread's delivery records in file order.
func (r *realRust) deliveries() []savedRecord {
	var out []savedRecord
	for _, ev := range r.events(realThread, "delivery") {
		rec := savedRecord{chat: ev["chat_id"], topic: ev["topic_id"]}
		rec.id, _ = ev["id"].(string)
		items, _ := ev["items"].([]any)
		for _, it := range items {
			m, _ := it.(map[string]any)
			s, _ := m["status"].(string)
			rec.statuses = append(rec.statuses, s)
			rec.ids = append(rec.ids, m["message_id"])
		}
		out = append(out, rec)
	}
	return out
}

// sendsOf are the sendMessage calls whose text starts with prefix.
func (r *realRust) sendsOf(prefix string) []tgCall {
	var out []tgCall
	for _, c := range r.tg.of("sendMessage") {
		if s, _ := c.body["text"].(string); strings.HasPrefix(s, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// submitQueued queues an unfollowed ordinary input on the existing routed
// realThread, as a second message would; the renderer bridge delivers it.
func (r *realRust) submitQueued(text string) {
	r.t.Helper()
	thread, topic := realThread, int64(5)
	if _, err := r.eng.CallOK(context.Background(), engine.Submit{
		ThreadID: &thread, Ordinary: true, Root: r.root, Route: &engine.Route{Chat: -100, Topic: &topic},
		Text: text, Follow: engine.FollowNone, Delivery: engine.DeliveryQueue,
	}); err != nil {
		r.t.Fatalf("queued submit: %v\n%s", err, r.log())
	}
}

// S1 baseline: one ordinary Telegram turn through the Go handler. The turn
// is on disk before its reply is sent; while the reply is in flight the
// thread is held (state delivering, not settled) and a queued input waits
// without reaching the model; the pending and final records share one id
// and name the sent message; the release lets the queued input run, and
// the bridge delivers it the same way.
func TestRealRustOrdinaryTelegramTurnHoldsUntilRelease(t *testing.T) {
	r := startRealRust(t, func(ctx context.Context, n int, w http.ResponseWriter) {
		answer(fmt.Sprintf("S1-ANSWER-%d", n+1))(ctx, n, w)
	})
	r.requireHolds()
	gate := holdSend(t, r.tg, "S1-ANSWER-1")
	r.h.Dispatch(context.Background(), userMessage(t, 42, "S1 first"))
	gate.wait(t, r)

	if st := r.threadState(); st.State != "delivering" || st.Settled {
		t.Fatalf("a reply in flight holds the thread: %+v", st)
	}
	if users, answers := r.messages("user"), r.messages("assistant"); len(users) != 1 || !strings.Contains(users[0], "S1 first") ||
		len(answers) != 1 || !strings.Contains(answers[0], "S1-ANSWER-1") {
		t.Fatalf("the turn is saved before its delivery: users %q answers %q", users, answers)
	}
	if d := r.deliveries(); len(d) != 1 || len(d[0].statuses) != 1 || d[0].statuses[0] != engine.DeliveryPending ||
		d[0].chat != float64(-100) || d[0].topic != float64(5) {
		t.Fatalf("one pending record before the send: %+v", d)
	}
	r.submitQueued("S1 second")
	time.Sleep(500 * time.Millisecond)
	if st := r.threadState(); r.modelRequests() != 1 || st.QueuedInputs != 1 || st.Settled {
		t.Fatalf("a held thread runs nothing else: requests %d, %+v", r.modelRequests(), st)
	}

	gate.open()
	r.waitFor("the queued answer", 30*time.Second, func() bool { return r.sent("S1-ANSWER-2") })
	r.waitFor("settled", 20*time.Second, func() bool { return r.settled(realThread) })
	r.h.Wait()

	first, second := r.sendsOf("S1-ANSWER-1"), r.sendsOf("S1-ANSWER-2")
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("each reply is sent once: %d and %d\n%+v", len(first), len(second), r.tg.calls)
	}
	d := r.deliveries()
	if len(d) != 4 {
		t.Fatalf("two turns, a pending and a final record each: %+v", d)
	}
	for i, sent := range []tgCall{first[0], second[0]} {
		pending, final := d[2*i], d[2*i+1]
		if pending.id == "" || pending.id != final.id || pending.statuses[0] != engine.DeliveryPending ||
			final.statuses[0] != engine.DeliverySent || final.ids[0] != float64(sent.id) {
			t.Fatalf("turn %d: the final record supersedes its pending one and names message %d: %+v %+v", i+1, sent.id, pending, final)
		}
	}
	if users := r.messages("user"); len(users) != 2 || !strings.Contains(users[1], "S1 second") {
		t.Fatalf("each input is saved once: %q", users)
	}
	if n := r.modelRequests(); n != 2 {
		t.Fatalf("model requests: %d", n)
	}
	r.requireRunner(realThread, 2)
}

// A service that dies mid-turn loses that turn (all its state is in
// memory). The status line says the connection was lost, with no Try
// again; after the restart nothing is replayed or resumed; the user message
// stays saved once with no answer; the run lease is free, so the next
// message runs and delivers normally.
func TestRealRustEngineCrashMidTurnLosesOnlyThatTurn(t *testing.T) {
	r := startRealRust(t, func(ctx context.Context, n int, w http.ResponseWriter) {
		if n == 0 {
			select {
			case <-ctx.Done():
			case <-time.After(60 * time.Second):
			}
			return
		}
		answer("AFTER-CRASH")(ctx, n, w)
	})
	r.requireHolds()
	r.h.Dispatch(context.Background(), userMessage(t, 42, "crash me"))
	r.waitFor("the model request", 20*time.Second, func() bool { return r.modelRequests() == 1 })
	r.crashAndRestartService()
	r.waitFor("the connection-lost status", 20*time.Second, func() bool {
		for _, e := range r.tg.of("editMessageText") {
			if e.body["text"] == StatusConnectionLost {
				return true
			}
		}
		return false
	})
	r.h.Wait()
	// The bridge resubscribes to the new service; a lost turn must not come
	// back through it.
	time.Sleep(time.Second)
	if n := r.modelRequests(); n != 1 || r.sent("AFTER-CRASH") || r.sent(RetryPrompt) {
		t.Fatalf("a crashed turn is neither resumed, replayed, nor offered again: requests %d\n%+v", n, r.tg.calls)
	}

	r.h.Dispatch(context.Background(), userMessage(t, 43, "after crash"))
	r.waitFor("the next answer", 30*time.Second, func() bool { return r.sent("AFTER-CRASH") })
	r.waitFor("settled", 20*time.Second, func() bool { return r.settled(realThread) })
	r.h.Wait()

	users, answers := r.messages("user"), r.messages("assistant")
	if len(users) != 2 || !strings.Contains(users[0], "crash me") || !strings.Contains(users[1], "after crash") ||
		len(answers) != 1 || !strings.Contains(answers[0], "AFTER-CRASH") {
		t.Fatalf("the crashed turn keeps its input once and has no answer: users %q answers %q", users, answers)
	}
	if d := r.deliveries(); len(d) != 2 || d[1].statuses[0] != engine.DeliverySent {
		t.Fatalf("only the next turn delivers: %+v", d)
	}
	if n := len(r.sendsOf("AFTER-CRASH")); n != 1 {
		t.Fatalf("the next answer is sent once: %d", n)
	}
	r.requireRunner(realThread, 2)
}

// A service that dies while a reply is in flight (its pending record
// acknowledged, the send not yet answered): the send completes once and is
// never repeated; its outcome cannot be recorded, so the thread keeps the
// lone pending record (unconfirmed). After the restart the next message
// runs, and its model request carries a <delivery_status> note for that
// reply.
func TestRealRustEngineCrashDuringDeliveryNeverResends(t *testing.T) {
	r := startRealRust(t, func(ctx context.Context, n int, w http.ResponseWriter) {
		answer(fmt.Sprintf("C-ANSWER-%d", n+1))(ctx, n, w)
	})
	r.requireHolds()
	gate := holdSend(t, r.tg, "C-ANSWER-1")
	r.h.Dispatch(context.Background(), userMessage(t, 42, "deliver me"))
	gate.wait(t, r)
	r.killService()
	gate.open()
	r.h.Wait()
	if d := r.deliveries(); len(d) != 1 || d[0].statuses[0] != engine.DeliveryPending {
		t.Fatalf("the outcome cannot reach a dead service; the pending record stays: %+v", d)
	}

	r.stopService, r.killService = r.serve()
	time.Sleep(time.Second) // the bridge resubscribes
	r.h.Dispatch(context.Background(), userMessage(t, 43, "next"))
	r.waitFor("the next answer", 30*time.Second, func() bool { return r.sent("C-ANSWER-2") })
	r.waitFor("settled", 20*time.Second, func() bool { return r.settled(realThread) })
	r.h.Wait()

	if n := len(r.sendsOf("C-ANSWER-1")); n != 1 {
		t.Fatalf("a reply in flight at the crash is sent once and never again: %d\n%+v", n, r.tg.calls)
	}
	d := r.deliveries()
	if len(d) != 3 || d[0].id == d[1].id || d[1].id != d[2].id || d[2].statuses[0] != engine.DeliverySent {
		t.Fatalf("the first reply keeps only its pending record; the next turn records both: %+v", d)
	}
	r.mu.Lock()
	next := r.requests[len(r.requests)-1]
	r.mu.Unlock()
	if r.modelRequests() != 2 || !strings.Contains(next, "delivery_status") {
		t.Fatalf("the next request tells the model the earlier reply is unconfirmed: requests %d\n%.3000s", r.modelRequests(), next)
	}
	r.requireRunner(realThread, 2)
}

// Repeated acknowledgements, as a gateway retry after a lost answer sends
// them: the same pending record twice, the same outcome twice, and a second
// release are all accepted; the latest record wins, and the thread settles.
func TestRealRustRepeatedRecordsAndReleasesAreHarmless(t *testing.T) {
	r := startRealRust(t, answer("REPEATED"))
	r.requireHolds()
	sub, end, _ := r.followRaw("hi", false)
	ctx := context.Background()
	hold := &engine.Hold{TurnID: end.TurnID, Holder: sub.Holder}
	rec := r.pendingRecord()
	for i := 0; i < 2; i++ {
		if _, err := r.eng.RecordDelivery(ctx, realThread, hold, rec); err != nil {
			t.Fatalf("pending record, try %d: %v", i+1, err)
		}
	}
	id := int64(4242)
	rec.Items[0].MarkSent(&id)
	for i := 0; i < 2; i++ {
		if _, err := r.eng.RecordDelivery(ctx, realThread, hold, rec); err != nil {
			t.Fatalf("final record, try %d: %v", i+1, err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := r.eng.ReleaseHeld(ctx, realThread, end.TurnID, sub.Holder); err != nil {
			t.Fatalf("release, try %d: %v", i+1, err)
		}
	}
	r.waitFor("settled", 10*time.Second, func() bool { return r.settled(realThread) })
	d := r.deliveries()
	if len(d) == 0 {
		t.Fatal("no delivery records")
	}
	for _, x := range d {
		if x.id != rec.ID {
			t.Fatalf("every record has the one id: %+v", d)
		}
	}
	if last := d[len(d)-1]; last.statuses[0] != engine.DeliverySent || last.ids[0] != float64(id) {
		t.Fatalf("the latest record wins: %+v", d)
	}
	r.requireRunner(realThread, 1)
}

// The runner proof itself: in a run with chat_turns = "child", an unrouted
// chat TUI turn (a kind the pilot does move) counts as one child turn. So a
// requireRunner failure on a Telegram turn means that route is not enabled,
// not that the proof cannot see child turns. The gateway client has no chat
// submit, so this one is a raw request line.
func TestRealRustRunnerProofSeesAChildChatTurn(t *testing.T) {
	if sandbox.RustChatTurns(t) != "child" {
		t.Skip("only for a run with " + sandbox.RustChatTurnsEnv + "=child")
	}
	r := startRealRust(t, answer("CHAT-ANSWER"))
	if r.eng.Require(context.Background(), "chat_submit") != nil {
		sandbox.RustFeatureMissing(t, "the binary lacks chat_submit")
	}
	const thread = "chat-probe"
	req, _ := json.Marshal(map[string]any{
		"op": "submit", "thread_id": thread, "ordinary": true, "chat": true, "root": r.root, "model": mockModel,
		"text": "probe", "images": []any{}, "follow": "turn", "delivery": "queue",
	})
	conn, err := net.Dial("unix", engine.SocketPath(r.home))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := conn.Write(append(req, '\n')); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(conn)
	lines.Buffer(make([]byte, 1<<20), 16<<20)
	ended := false
	for !ended && lines.Scan() {
		line := lines.Text()
		if strings.Contains(line, `"error"`) && !strings.Contains(line, `"event"`) {
			t.Fatalf("chat submit refused: %s", line)
		}
		ended = strings.Contains(line, `"turn_ended"`)
	}
	if !ended {
		t.Fatalf("the chat turn never ended: %v\n%s", lines.Err(), r.log())
	}
	r.requireRunner(thread, 1)
	found := false
	for _, ev := range r.events(thread, "message") {
		if s, _ := ev["text"].(string); ev["role"] == "assistant" && strings.Contains(s, "CHAT-ANSWER") {
			found = true
		}
	}
	if !found {
		t.Fatal("the child turn saved no answer")
	}
}
