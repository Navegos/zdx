package bot

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/gateway/internal/engine"
)

// These run on either service (sandbox.CoordinatorEnv selects the Go
// coordinator): the same requests, the same visible outcome.

// holdLease takes a thread's run lease as another run (a chat TUI, `zdx
// exec`) would; the returned func releases it.
func (r *realRust) holdLease(threadID string) func() {
	r.t.Helper()
	path := filepath.Join(r.home, "run", "thread-runs", threadID+".lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		r.t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		r.t.Fatal(err)
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }
}

// A message to a thread another run holds is refused at once with the
// lease's conflict (shown as a failed request), nothing is saved or sent
// to the model, and nothing runs later; once the other run ends, the next
// message is answered once.
func TestRealRustBusyThreadIsRefused(t *testing.T) {
	t.Parallel()
	r := startRealRust(t, answer("BUSY-ANSWER"))
	release := r.holdLease(realThread)
	r.h.Dispatch(context.Background(), userMessage(t, 41, "while another run holds it"))
	r.waitFor("the refusal", 20*time.Second, func() bool {
		return r.sent("❌ Request failed.") && r.sent("has a turn running elsewhere")
	})
	time.Sleep(500 * time.Millisecond)
	if n := r.modelRequests(); n != 0 {
		t.Fatalf("a refused message reached the model: %d requests", n)
	}
	if users := r.events(realThread, "message"); len(users) != 0 {
		t.Fatalf("a refused message was saved: %v", users)
	}
	release()
	time.Sleep(500 * time.Millisecond)
	if n := r.modelRequests(); n != 0 {
		t.Fatal("the refused message ran after the lease was released")
	}
	r.h.Dispatch(context.Background(), userMessage(t, 42, "after the other run"))
	r.waitFor("the answer", 20*time.Second, func() bool { return r.sent("BUSY-ANSWER") })
	r.waitFor("settled", 10*time.Second, func() bool { return r.settled(realThread) })
	if n := r.modelRequests(); n != 1 {
		t.Fatalf("model requests %d, want 1", n)
	}
}

// `model` (`zdx engine send --model`) creates a thread on that model: its
// meta stores it and the turn's request asks for it; a model for an
// existing thread is refused, and an undefined mode is refused before the
// thread is written.
func TestRealRustModelOnlyForANewThread(t *testing.T) {
	t.Parallel()
	r := startRealRust(t, answer("MODEL-ANSWER"))
	ctx := context.Background()
	root := r.h.RootForChat(-100)
	topic := int64(9)
	thread := "telegram--100-topic-9"
	opus := "anthropic:claude-opus-5-5"
	sub, err := r.eng.SubmitOrdinary(ctx, engine.Submit{ThreadID: &thread, Root: root, Model: &opus, Route: &engine.Route{Chat: -100, Topic: &topic}, Text: "on opus"})
	if err != nil {
		t.Fatalf("submit with a model: %v\n%s", err, r.log())
	}
	for range sub.Turn.Events {
	}
	end := sub.Turn.Wait()
	if end.Held {
		if err := r.eng.ReleaseHeld(ctx, thread, end.TurnID, sub.Holder); err != nil {
			t.Fatal(err)
		}
	}
	r.waitFor("settled", 10*time.Second, func() bool { return r.settled(thread) })
	if metas := r.events(thread, "meta"); len(metas) == 0 || metas[0]["model_override"] != opus {
		t.Fatalf("the thread's meta: %v", metas)
	}
	r.mu.Lock()
	last := r.requests[len(r.requests)-1]
	r.mu.Unlock()
	if !strings.Contains(last, `"model":"claude-opus-5-5"`) {
		t.Fatalf("the turn did not ask for the thread's model: %.300s", last)
	}
	_, err = r.eng.SubmitOrdinary(ctx, engine.Submit{ThreadID: &thread, Root: root, Model: &opus, Route: &engine.Route{Chat: -100, Topic: &topic}, Text: "again"})
	if err == nil || !strings.Contains(err.Error(), "--model applies only when a thread is created; thread '"+thread+"' exists") {
		t.Fatalf("a model for an existing thread: %v", err)
	}
	gone, other := "mode:gone", "telegram--100-topic-10"
	topic10 := int64(10)
	if _, err := r.eng.SubmitOrdinary(ctx, engine.Submit{ThreadID: &other, Root: root, Model: &gone, Route: &engine.Route{Chat: -100, Topic: &topic10}, Text: "x"}); err == nil {
		t.Fatal("an undefined mode was taken")
	}
	if _, err := os.Stat(filepath.Join(r.home, "threads", other+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("a refused model wrote the thread: %v", err)
	}
}

// An image sent to a persistent-profile (orchestrator) thread reaches its
// turn's model request, as it does on an ordinary thread.
func TestRealRustProfileTurnSeesItsImage(t *testing.T) {
	t.Parallel()
	r := startRealRust(t, answer("PROFILE-IMAGE-ANSWER"))
	ctx := context.Background()
	threadID := realThread
	topic := int64(5)
	m := mockModel
	setup, err := r.eng.SubmitFollow(ctx, engine.Submit{ThreadID: &threadID, Root: r.h.RootForChat(-100), Model: &m, Text: "setup"})
	if err != nil {
		t.Fatalf("create profile thread: %v\n%s", err, r.log())
	}
	setup.Turn.Wait()
	r.waitFor("setup settled", 20*time.Second, func() bool { return r.settled(realThread) })

	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{200, 10, 10, 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	sub, err := r.eng.SubmitFollow(ctx, engine.Submit{ThreadID: &threadID, Root: r.h.RootForChat(-100), Route: &engine.Route{Chat: -100, Topic: &topic},
		Text: "what is in this picture", Images: []engine.InputImage{{MimeType: "image/png", Data: base64.StdEncoding.EncodeToString(buf.Bytes())}}})
	if err != nil {
		t.Fatalf("an image on a profile thread: %v\n%s", err, r.log())
	}
	for range sub.Turn.Events {
	}
	end := sub.Turn.Wait()
	if end.Held {
		if err := r.eng.ReleaseHeld(ctx, threadID, end.TurnID, sub.Holder); err != nil {
			t.Fatal(err)
		}
	}
	r.waitFor("settled", 20*time.Second, func() bool { return r.settled(realThread) })
	r.mu.Lock()
	last := r.requests[len(r.requests)-1]
	r.mu.Unlock()
	if !strings.Contains(last, "what is in this picture") || !strings.Contains(last, `"type":"image"`) || !strings.Contains(last, `"media_type":"image/png"`) {
		t.Fatalf("the profile turn's request lacks the image: %.600s", last)
	}
}
