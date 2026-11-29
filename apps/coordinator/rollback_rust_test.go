//go:build unix

package coordinator

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
)

// Rollback to a retained older whole build: RollbackZdxEnv and
// RollbackZdxGoEnv name its zdx and zdx-go (a matching pair, never built
// here). Unset skips; with StrictEnv set a skip fails.
const (
	RollbackZdxEnv   = "ZDX_SHARED_TEST_ROLLBACK_ZDX"
	RollbackZdxGoEnv = "ZDX_SHARED_TEST_ROLLBACK_ZDX_GO"
)

// A thread history this build writes through the coordinator (a text turn,
// an image turn, a cancelled turn, a rerun) is history an older build reads
// and continues: its Go coordinator on the same home answers the next turn
// on the same thread, and so does its Rust engine service after it. Every
// earlier turn stays once, in order; nothing runs again.
func TestRealRollbackToAnOlderBuildContinuesTheHistory(t *testing.T) {
	runner := realRunner(t)
	oldZdx, oldGo := os.Getenv(RollbackZdxEnv), os.Getenv(RollbackZdxGoEnv)
	if oldZdx == "" || oldGo == "" {
		missing(t, RollbackZdxEnv+" and "+RollbackZdxGoEnv+" not set")
	}
	release := make(chan struct{})
	h := newRealHome(t, func(n int) {
		if n == 3 {
			select {
			case <-release:
			case <-time.After(20 * time.Second):
			}
		}
	})
	ctx := context.Background()

	// This build: the history.
	_, c, stop := startServer(t, h.fixture, runner, h.env)
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "NEW-TEXT"}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "NEW-IMAGE", Images: []chat.Image{{MimeType: "image/png", Data: pngData}}}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "NEW-CANCELLED"}); err != nil {
		t.Fatal(err)
	}
	for h.count() < 3 {
		time.Sleep(20 * time.Millisecond)
	}
	if err := c.Cancel(ctx, "thread-1", false); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	close(release)
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Rerun: true}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	waitIdle(t, h, "thread-1")
	written := strings.Join(h.saved(), "|")
	if !strings.HasPrefix(written, "user:NEW-TEXT|assistant:ANSWER-1|user:NEW-IMAGE|assistant:ANSWER-2|user:NEW-CANCELLED|") || !strings.HasSuffix(written, "assistant:ANSWER-4") {
		t.Fatalf("this build saved %q", written)
	}
	before := h.threadBytes()
	stop()

	// The older build's Go coordinator continues the thread.
	coord := startService(t, h.fixture, "go", oldZdx, oldGo, h.env)
	oc := chat.New(h.home, h.root)
	osub, err := oc.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatalf("the older coordinator: %v\n%s", err, coord.output())
	}
	if _, err := oc.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "OLD-GO"}); err != nil {
		t.Fatalf("the older coordinator: %v\n%s", err, coord.output())
	}
	collect(t, osub, 1)
	view, err := oc.Thread(ctx, "thread-1", nil)
	if err != nil || view.TotalMessages < 8 {
		t.Fatalf("the older coordinator's thread view: %v %+v\n%s", err, view, coord.output())
	}
	coord.kill()

	// The older build's Rust engine service continues it too.
	eng := startService(t, h.fixture, "in_process", oldZdx, oldGo, h.env)
	ec := chat.New(h.home, h.root)
	esub, err := ec.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatalf("the older engine service: %v\n%s", err, eng.output())
	}
	if _, err := ec.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "OLD-RUST"}); err != nil {
		t.Fatalf("the older engine service: %v\n%s", err, eng.output())
	}
	collect(t, esub, 1)
	eng.kill()

	after := h.threadBytes()
	if !strings.HasPrefix(after, before) {
		t.Fatal("the older build rewrote lines this build wrote")
	}
	got := strings.Join(h.saved(), "|")
	if got != written+"|user:OLD-GO|assistant:ANSWER-5|user:OLD-RUST|assistant:ANSWER-6" {
		t.Fatalf("after the rollback the thread is %q", got)
	}
	if h.count() != 6 {
		t.Fatalf("%d model requests for 6 answers", h.count())
	}
}
