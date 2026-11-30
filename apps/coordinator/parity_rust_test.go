//go:build unix

package coordinator

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
)

// A rerun of a thread whose failure another run saved (the engine service
// before a switch): no input of this coordinator's names it, so it reruns
// the persisted history after the same check. The saved message is
// answered once, no new message is saved, and nothing is kept after. A
// second rerun (the message now has an answer) is refused and keeps
// nothing, and a thread that does not exist is not_found.
func TestRealServerRerunsAFailureAnotherRunSaved(t *testing.T) {
	runner := realRunner(t)
	h := newRealHome(t, nil)
	_, c := served(t, h.fixture, runner, h.env)
	ctx := context.Background()
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "MSG-1"}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	waitIdle(t, h, "thread-1")
	f, err := os.OpenFile(threadFile(h.home, "thread-1"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	f.WriteString(`{"type":"message","role":"user","text":"MSG-2","ts":"` + stamp + `"}` + "\n" +
		`{"type":"notice","kind":"turn_failed","message":"synthetic failure saved by another run","ts":"` + stamp + `"}` + "\n")
	f.Close()

	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Rerun: true}); err != nil {
		t.Fatalf("rerun: %v", err)
	}
	collect(t, sub, 1)
	waitIdle(t, h, "thread-1")
	want := "user:MSG-1|assistant:ANSWER-1|user:MSG-2|notice:turn_failed|assistant:ANSWER-2"
	if got := strings.Join(h.saved(), "|"); got != want {
		t.Fatalf("saved %q, want %q", got, want)
	}
	if !strings.Contains(h.lastUserOfLastRequest(), "MSG-2") {
		t.Fatal("the rerun did not answer the saved message")
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 {
		t.Fatalf("kept %+v", inputs)
	}

	_, err = c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Rerun: true})
	if err == nil || !strings.Contains(err.Error(), "no failed or interrupted last message") {
		t.Fatalf("a rerun of an answered thread: %v", err)
	}
	if h.count() != 2 {
		t.Fatalf("model requests %d, want 2", h.count())
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 {
		t.Fatalf("a refused rerun kept %+v", inputs)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "never-written", Rerun: true}); err == nil || !strings.Contains(err.Error(), "needs an existing thread") {
		t.Fatalf("a rerun of a missing thread: %v", err)
	}
}

// A chat submit, and a rerun, on a thread another run holds are refused
// at once with the lease's conflict, keep nothing and start no runner;
// once it is free the message runs.
func TestRealServerRefusesAThreadAnotherRunHolds(t *testing.T) {
	runner := realRunner(t)
	h := newRealHome(t, nil)
	_, c := served(t, h.fixture, runner, h.env)
	ctx := context.Background()
	lease, err := lockLease(h.home, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []chat.SubmitRequest{{ThreadID: "thread-1", Text: "MSG-1"}, {ThreadID: "thread-1", Rerun: true}} {
		_, err := c.Submit(ctx, req)
		if err == nil || !strings.Contains(err.Error(), "thread 'thread-1' has a turn running elsewhere") {
			t.Fatalf("%+v: %v", req, err)
		}
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 || h.count() != 0 {
		t.Fatalf("kept %+v, %d model requests", inputs, h.count())
	}
	releaseLease(lease)
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "MSG-1"}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	if got := strings.Join(h.saved(), "|"); got != "user:MSG-1|assistant:ANSWER-1" {
		t.Fatalf("saved %q", got)
	}
}

// pngData is a 1x1 PNG, base64.
const pngData = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

// A message of images alone (the chat TUI sends one for a pasted image
// with an empty composer), as the engine service takes it: saved with
// empty text, the image in the model request. A runner killed during that
// turn is reconciled by its empty text (recorded, its failure saved, never
// run again on its own), and Try again answers it once.
func TestRealServerRunsAnImageOnlyMessageAndRecoversIt(t *testing.T) {
	runner := realRunner(t)
	var h *realHome
	h = newRealHome(t, killFirstRequest(&h))
	_, c := served(t, h.fixture, h.pidWrapper(runner), h.env)
	ctx := context.Background()
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Images: []chat.Image{{MimeType: "image/png", Data: pngData}}}); err != nil {
		t.Fatalf("an image-only message: %v", err)
	}
	collect(t, sub, 1)
	waitIdle(t, h, "thread-1")
	inputs, _ := Inputs(h.home)
	if len(inputs) != 1 || inputs[0].State != StateRecorded || inputs[0].Text != "" || len(inputs[0].Images) != 1 || !strings.Contains(inputs[0].Reason, "its failure was saved") {
		t.Fatalf("kept %+v", inputs)
	}
	if got := strings.Join(h.saved(), "|"); got != "user:|notice:turn_failed" {
		t.Fatalf("saved %q", got)
	}
	h.mu.Lock()
	first := h.requests[0]
	h.mu.Unlock()
	if !strings.Contains(first, `"type":"image"`) {
		t.Fatalf("the image did not reach the model: %.400s", first)
	}
	if logs := h.logs(); logs == "" || strings.Contains(logs, pngData) {
		t.Fatalf("the image is logged, or there is no log (%d bytes)", len(logs))
	}

	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Rerun: true}); err != nil {
		t.Fatalf("Try again: %v", err)
	}
	collect(t, sub, 1)
	waitIdle(t, h, "thread-1")
	if got := strings.Join(h.saved(), "|"); got != "user:|notice:turn_failed|assistant:ANSWER-2" {
		t.Fatalf("saved after Try again %q", got)
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 {
		t.Fatalf("kept %+v", inputs)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "  "}); err == nil || !strings.Contains(err.Error(), "message is empty") {
		t.Fatalf("an empty message: %v", err)
	}
}

// A model for an existing persistent-profile thread is the runner's own
// refusal, without a code, as the engine service answers it.
func TestRealServerRelaysTheProfileModelRefusal(t *testing.T) {
	runner := realRunner(t)
	h := newRealHome(t, nil)
	served(t, h.fixture, runner, h.env)
	line := `{"op":"submit","thread_id":"orc-1","root":"` + h.root + `","text":"x","images":[],"follow":"none","delivery":"queue","model":"anthropic:claude-sonnet-5"}`
	if reply := raw(t, h.home, line); reply["reply"] != "submitted" {
		t.Fatalf("create: %v", reply)
	}
	reply := raw(t, h.home, line)
	if reply["reply"] != "error" || reply["code"] != nil || reply["message"] != "--model applies only when a thread is created; thread 'orc-1' exists" {
		t.Fatalf("a model for an existing profile thread: %v", reply)
	}
}

// The real `zdx engine send` against the server: `--ordinary` without a
// route runs a service turn (as the engine service runs it), and `--wait`
// (follow settled) prints the receipt, the turn's events, and `settled`,
// then exits 0; a second `--wait` on the same thread ends the same way.
func TestRealEngineSendAgainstTheServer(t *testing.T) {
	runner := realRunner(t)
	h := newRealHome(t, nil)
	served(t, h.fixture, runner, h.env)
	send := func(args ...string) (string, error) {
		cmd := exec.Command(runner, append([]string{"--root", h.root, "engine", "send"}, args...)...)
		cmd.Dir, cmd.Env = h.root, append(append(append([]string(nil), h.env...), guardEnv...), "ZDX_HOME="+h.home)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		done := make(chan error, 1)
		if err := cmd.Start(); err != nil {
			return "", err
		}
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				return out.String(), fmt.Errorf("%v: %s", err, errOut.String())
			}
			return out.String(), nil
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			<-done
			return out.String(), fmt.Errorf("timed out: %s", errOut.String())
		}
	}
	out, err := send("--ordinary", "--thread", "cli-1", "-p", "MSG-1")
	if err != nil || !strings.Contains(out, `"reply":"submitted"`) {
		t.Fatalf("send --ordinary: %v\n%s", err, out)
	}
	for deadline := time.Now().Add(30 * time.Second); strings.Join(savedOf(h, "cli-1"), "|") != "user:MSG-1|assistant:ANSWER-1"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("saved %q", savedOf(h, "cli-1"))
		}
	}
	waitIdle(t, h, "cli-1")
	for i, text := range []string{"MSG-2", "MSG-3"} {
		out, err = send("--ordinary", "--thread", "cli-1", "--wait", "-p", text)
		if err != nil {
			t.Fatalf("send --wait %s: %v\n%s", text, err, out)
		}
		answer := fmt.Sprintf("ANSWER-%d", i+2)
		for _, want := range []string{`"reply":"submitted"`, `"type":"turn_started"`, `"final_text":"` + answer + `"`, `"type":"turn_ended"`, `"type":"settled"`} {
			if !strings.Contains(out, want) {
				t.Fatalf("send --wait %s lacks %s:\n%s", text, want, out)
			}
		}
		if strings.LastIndex(out, `"type":"settled"`) < strings.LastIndex(out, `"type":"turn_ended"`) {
			t.Fatalf("settled before the turn ended:\n%s", out)
		}
	}
	// A routed one is held for delivery: `--wait` releases it itself and
	// still ends with settled.
	out, err = send("--ordinary", "--thread", "telegram--100-topic-5", "--route-chat", "-100", "--route-topic", "5", "--wait", "-p", "MSG-ROUTED")
	if err != nil || !strings.Contains(out, `"held":true`) || !strings.Contains(out, `"type":"settled"`) {
		t.Fatalf("send --wait with a route: %v\n%s", err, out)
	}
	h.mu.Lock()
	first := h.requests[0]
	h.mu.Unlock()
	if strings.Contains(first, "ZDX terminal chat (TUI)") {
		t.Fatal("a service turn got the chat TUI layer")
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 {
		t.Fatalf("kept %+v", inputs)
	}
}
