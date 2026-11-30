//go:build unix

package coordinator

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
)

// viewsCase answers a fake runner's view lines: each logs its line to
// $DIR/views; artifact_canonical waits for $DIR/release; usage_report
// answers a body with config_error when its line asks for 7 days.
const viewsCase = `case " $* " in *" thread-op "*)
IFS= read -r line
case "$line" in *'"op":"artifact_canonical"'*|*'"op":"usage_report"'*|*'"op":"monitor_snapshot"'*)
printf '%s\n' "$line" >> "$DIR/views"
case "$line" in *artifact_canonical*) while [ ! -e "$DIR/release" ]; do sleep 0.05; done;; esac
case "$line" in *'"days":7'*) echo '{"reply":"view","body":{"days":7,"config_error":"broken"}}';;
*) echo '{"reply":"view","body":{"from":"runner"}}';; esac
exit 0;; esac;; esac
`

func (f *fixture) viewLines(op string) int {
	return strings.Count(f.read("views"), `"op":"`+op+`"`)
}

// At most ImageReads artifact_canonical requests run a runner at once; the
// others wait, then run. Other views do not wait for them.
func TestServerBoundsImageReads(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	served(t, f, f.runner(viewsCase+echoRunner), []string{"PATH=/usr/bin:/bin"})
	var wg sync.WaitGroup
	replies := make(chan map[string]any, ImageReads+1)
	for range ImageReads + 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replies <- raw(t, f.home, `{"op":"artifact_canonical","thread_id":"thread-1","path":"a.png"}`)
		}()
	}
	for deadline := time.Now().Add(10 * time.Second); f.viewLines("artifact_canonical") < ImageReads; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d image reads started", f.viewLines("artifact_canonical"))
		}
	}
	time.Sleep(300 * time.Millisecond)
	if n := f.viewLines("artifact_canonical"); n != ImageReads {
		t.Fatalf("%d image reads ran at once, want %d", n, ImageReads)
	}
	if reply := raw(t, f.home, `{"op":"monitor_snapshot"}`); reply["reply"] != "view" {
		t.Fatalf("monitor_snapshot waited behind the image reads: %v", reply)
	}
	f.touch("release")
	wg.Wait()
	close(replies)
	for reply := range replies {
		if reply["reply"] != "view" {
			t.Fatalf("%v", reply)
		}
	}
	if n := f.viewLines("artifact_canonical"); n != ImageReads+1 {
		t.Fatalf("%d image reads ran, want %d", n, ImageReads+1)
	}
}

// A usage_report is answered from its window's reply for UsageCacheTTL:
// one runner per window; a reply with a config_error is not kept, and a
// refused window is not cached.
func TestServerCachesUsageReports(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	served(t, f, f.runner(viewsCase+echoRunner), []string{"PATH=/usr/bin:/bin"})
	for range 3 {
		if reply := raw(t, f.home, `{"op":"usage_report","days":30}`); reply["reply"] != "view" {
			t.Fatalf("%v", reply)
		}
	}
	raw(t, f.home, `{"op":"usage_report"}`)
	raw(t, f.home, `{"op":"usage_report"}`)
	if n := f.viewLines("usage_report"); n != 2 {
		t.Fatalf("%d usage builds for two windows, want 2:\n%s", n, f.read("views"))
	}
	raw(t, f.home, `{"op":"usage_report","days":7}`)
	reply := raw(t, f.home, `{"op":"usage_report","days":7}`)
	if body, _ := reply["body"].(map[string]any); body["config_error"] != "broken" {
		t.Fatalf("%v", reply)
	}
	if n := f.viewLines("usage_report"); n != 4 {
		t.Fatalf("a reply with a config_error was kept: %d builds", n)
	}
}

// While a real runner's turn waits for its model, the active_agents view
// lists that run (the runner's own run marker); once it ended, nothing.
func TestRealServerActiveAgentsSeeTheRunnersTurn(t *testing.T) {
	runner := realRunner(t)
	release := make(chan struct{})
	h := newRealHome(t, func(n int) {
		if n == 1 {
			select {
			case <-release:
			case <-time.After(20 * time.Second):
			}
		}
	})
	_, c := served(t, h.fixture, runner, h.env)
	ctx := context.Background()
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "MSG-SLOW"}); err != nil {
		t.Fatal(err)
	}
	for h.count() < 1 {
		time.Sleep(20 * time.Millisecond)
	}
	agents := raw(t, h.home, `{"op":"active_agents"}`)
	body, _ := agents["body"].([]any)
	if len(body) != 1 || body[0].(map[string]any)["thread_id"] != "thread-1" {
		t.Fatalf("active agents while the turn runs: %v", agents)
	}
	close(release)
	collect(t, sub, 1)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		agents = raw(t, h.home, `{"op":"active_agents"}`)
		if body, _ := agents["body"].([]any); len(body) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("active agents after the turn: %v", agents)
		}
	}
}
