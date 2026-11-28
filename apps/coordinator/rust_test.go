//go:build unix

package coordinator

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Opt-in checks against real Rust runners (prebuilt zdx binaries; never
// built here). RealRunnerEnv is a protocol 2 runner; OldRunnersEnv a
// comma-separated list of real builds that do not speak it (a pilot
// without the check, a protocol 1 build, a release before the pilot).
// Unset skips; with StrictEnv set a skip fails.
const (
	RealRunnerEnv = "ZDX_SHARED_TEST_RUNNER"
	OldRunnersEnv = "ZDX_SHARED_TEST_OLD_RUNNERS"
	StrictEnv     = "ZDX_SHARED_TEST_STRICT"
)

func realRunner(t *testing.T) string {
	t.Helper()
	bin := os.Getenv(RealRunnerEnv)
	if bin == "" {
		missing(t, RealRunnerEnv+" not set")
	}
	return bin
}

func missing(t *testing.T, why string) {
	t.Helper()
	if os.Getenv(StrictEnv) != "" {
		t.Fatal(why)
	}
	t.Skip(why)
}

func sse(text string) string {
	quoted, _ := json.Marshal(text)
	return `event: message_start
data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + string(quoted) + `}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`
}

// realHome is a fixture with a mock Anthropic endpoint and a home whose
// default model it serves. before runs before each answer.
type realHome struct {
	*fixture
	mu       sync.Mutex
	requests []string
	env      []string
}

func newRealHome(t *testing.T, before func(n int)) *realHome {
	h := &realHome{fixture: newFixture(t)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.requests = append(h.requests, string(body))
		n := len(h.requests)
		h.mu.Unlock()
		if before != nil {
			before(n)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse("ANSWER-"+strconv.Itoa(n)))
	}))
	t.Cleanup(srv.Close)
	if err := os.WriteFile(filepath.Join(h.home, "config.toml"), []byte("model = \"anthropic:claude-sonnet-5\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.env = []string{"PATH=/usr/bin:/bin", "HOME=" + h.dir, "TMPDIR=" + os.TempDir(),
		"ANTHROPIC_API_KEY=test-api-key", "ANTHROPIC_BASE_URL=" + srv.URL}
	return h
}

func (h *realHome) turn(runner, text string) Turn {
	t := h.fixture.turn(runner)
	t.Env, t.Text, t.HelloTimeout = h.env, text, 30*time.Second
	return t
}

func (h *realHome) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.requests)
}

// saved is the thread file's messages as role:text.
func (h *realHome) saved() []string {
	data, _ := os.ReadFile(filepath.Join(h.home, "threads", "thread-1.jsonl"))
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		var ev struct {
			Type, Role, Text, Kind string
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "message":
			out = append(out, ev.Role+":"+ev.Text)
		case "notice":
			out = append(out, "notice:"+ev.Kind)
		}
	}
	return out
}

// Two turns of one new thread through a real protocol 2 runner: each is
// saved by the runner (the only thread writer), the second sees the first,
// the events arrive, and nothing is kept or left behind.
func TestRealRunnerSavesTurns(t *testing.T) {
	runner := realRunner(t)
	h := newRealHome(t, nil)
	for i, text := range []string{"MSG-1", "MSG-2"} {
		turn := h.turn(runner, text)
		var types []string
		turn.Emit = func(ev json.RawMessage) {
			var e struct{ Type string }
			_ = json.Unmarshal(ev, &e)
			types = append(types, e.Type)
		}
		out := run1(t, turn)
		want := "ANSWER-" + strconv.Itoa(i+1)
		if out.Result != Saved || out.Status != "completed" || out.FinalText != want {
			t.Fatalf("turn %d: %+v", i+1, out)
		}
		if len(types) == 0 || types[len(types)-1] != "turn_finished" {
			t.Fatalf("events %v", types)
		}
	}
	want := []string{"user:MSG-1", "assistant:ANSWER-1", "user:MSG-2", "assistant:ANSWER-2"}
	if got := h.saved(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("saved %q", got)
	}
	h.mu.Lock()
	second := h.requests[1]
	h.mu.Unlock()
	if !strings.Contains(second, "MSG-1") || !strings.Contains(second, "ANSWER-1") {
		t.Fatal("the second request lacks the first turn")
	}
	if inputs, _ := Inputs(h.home); len(inputs) != 0 {
		t.Fatalf("kept %+v", inputs)
	}
	h.clean()
}

// A real runner killed after the go, while its model request runs: the
// runner saved the message and nothing else; the coordinator writes no
// thread event, keeps the input as ambiguous, frees the lease, and refuses
// to send it again unless told to.
func TestRealRunnerKilledAfterTheGoIsAmbiguous(t *testing.T) {
	runner := realRunner(t)
	var h *realHome
	h = newRealHome(t, func(int) {
		pid, _ := strconv.Atoi(strings.TrimSpace(h.read("pid")))
		if pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			time.Sleep(200 * time.Millisecond)
		}
	})
	wrapper := h.runner("echo $$ > \"$DIR/pid\"\nexec '" + runner + "' \"$@\"\n")
	out := run1(t, h.turn(wrapper, "hello"))
	if out.Result != Ambiguous || !strings.Contains(out.Reason, "before it saved") {
		t.Fatalf("%+v", out)
	}
	in := h.kept(StateAmbiguous)
	if got := h.saved(); strings.Join(got, "|") != "user:hello" {
		t.Fatalf("saved %q", got)
	}
	if h.count() != 1 {
		t.Fatalf("requests %d", h.count())
	}
	h.clean()
	if _, err := Retry(context.Background(), h.turn(runner, ""), in.ID, false); err == nil {
		t.Fatal("an ambiguous input was sent again")
	}
}

// Real builds that do not speak protocol 2 never get the go: nothing runs
// (no model request, no thread), the input is kept as not started, and a
// retry through a protocol 2 runner saves it once.
func TestRealOldRunnersNeverStart(t *testing.T) {
	runner := realRunner(t)
	list := os.Getenv(OldRunnersEnv)
	if list == "" {
		missing(t, OldRunnersEnv+" not set")
	}
	for _, old := range strings.Split(list, ",") {
		t.Run(filepath.Base(old), func(t *testing.T) {
			h := newRealHome(t, nil)
			out := run1(t, h.turn(old, "hello"))
			if out.Result != NotStarted {
				t.Fatalf("%+v", out)
			}
			t.Logf("refused: %s", out.Reason)
			in := h.kept(StateNotStarted)
			if h.count() != 0 || len(h.saved()) != 0 {
				t.Fatalf("an old runner ran: %d requests, saved %q", h.count(), h.saved())
			}
			h.clean()
			again, err := Retry(context.Background(), h.turn(runner, ""), in.ID, false)
			if err != nil || again.Result != Saved || again.FinalText != "ANSWER-1" {
				t.Fatalf("%+v %v", again, err)
			}
			if got := h.saved(); strings.Join(got, "|") != "user:hello|assistant:ANSWER-1" {
				t.Fatalf("saved %q", got)
			}
			if inputs, _ := Inputs(h.home); len(inputs) != 0 {
				t.Fatalf("kept %+v", inputs)
			}
		})
	}
}
