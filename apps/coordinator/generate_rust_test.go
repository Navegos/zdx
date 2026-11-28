//go:build unix

package coordinator

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
	"github.com/tallesborges/zdx/apps/shared/protocol"
)

func dial(t *testing.T, home string) net.Conn {
	t.Helper()
	conn, err := net.Dial("unix", protocol.SocketPath(home))
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// guardEnv sends every non-loopback request of a runner and its helpers to
// a closed loopback port: only the test's mocks can answer.
var guardEnv = []string{"HTTPS_PROXY=http://127.0.0.1:9", "HTTP_PROXY=http://127.0.0.1:9", "ALL_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost"}

// helperModel serves every helper role in these tests (the mock answers it).
const helperModel = "anthropic:claude-sonnet-5"

// generateHome is a real home whose helper models are the mock's. The mock
// answers with its request number, fails a request that carries FAIL-ME,
// and holds one that carries HOLD-ME until release closes (it records when
// that client went away).
type generateHome struct {
	*fixture
	env      []string
	mu       sync.Mutex
	requests []string
	release  chan struct{}
	gone     chan struct{}
}

func newGenerateHome(t *testing.T) *generateHome {
	h := &generateHome{fixture: newFixture(t), release: make(chan struct{}), gone: make(chan struct{}, 4)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.requests = append(h.requests, string(body))
		n := len(h.requests)
		h.mu.Unlock()
		switch {
		case strings.Contains(string(body), "FAIL-ME"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"synthetic refusal"}}`)
			return
		case strings.Contains(string(body), "HOLD-ME"):
			select {
			case <-h.release:
			case <-r.Context().Done():
				h.gone <- struct{}{}
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse("HELPER-"+strconv.Itoa(n)))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		select {
		case <-h.release:
		default:
			close(h.release)
		}
	})
	config := "model = \"" + helperModel + "\"\n"
	for _, role := range []string{"title_model", "tldr_model", "handoff_model", "prompt_builder_model"} {
		config += role + " = \"" + helperModel + "\"\n"
	}
	if err := os.WriteFile(filepath.Join(h.home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	h.env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + h.dir, "TMPDIR=" + os.TempDir(),
		"ANTHROPIC_API_KEY=test-api-key", "ANTHROPIC_BASE_URL=" + srv.URL}, guardEnv...)
	return h
}

func (h *generateHome) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.requests)
}

func (h *generateHome) generate(t *testing.T, fields string) map[string]any {
	t.Helper()
	return raw(t, h.home, `{"op":"generate","root":"`+h.root+`",`+fields+`}`)
}

// generate through the server and a real runner, every kind, against the
// mock: a title, a recap and a handoff of a thread a real turn wrote, a
// drafted prompt; Rust's refusals before any model call (empty text, a
// missing thread) with their codes; a model failure as an error without a
// code, and nothing else asked of the model.
func TestRealServerGenerates(t *testing.T) {
	runner := realRunner(t)
	h := newGenerateHome(t)
	_, c := served(t, h.fixture, runner, h.env)
	ctx := context.Background()
	if err := c.Require(ctx, "generate"); err != nil {
		t.Fatal(err)
	}
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "plan the synthetic trip"}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)

	for _, fields := range []string{
		`"kind":"title","text":"plan the synthetic trip","thread_id":"thread-1"`,
		`"kind":"tldr","thread_id":"thread-1"`,
		`"kind":"handoff","thread_id":"thread-1","goal":"continue the synthetic plan"`,
		`"kind":"prompt_builder","text":"a synthetic intent","thread_id":"thread-1"`,
	} {
		before := h.count()
		reply := h.generate(t, fields)
		if text, _ := reply["text"].(string); reply["reply"] != "generated" || !strings.Contains(text, "HELPER-") {
			t.Fatalf("%s: %v", fields, reply)
		}
		if h.count() == before {
			t.Fatalf("%s: answered without the model", fields)
		}
	}
	before := h.count()
	for fields, code := range map[string]string{
		`"kind":"title","text":"  "`:                 "invalid",
		`"kind":"tldr","thread_id":"no-such-thread"`: "not_found",
		`"kind":"handoff","thread_id":"../escape"`:   "invalid",
		`"kind":"prompt_builder","text":""`:          "invalid",
	} {
		if reply := h.generate(t, fields); reply["reply"] != "error" || reply["code"] != code {
			t.Fatalf("%s: %v, want %s", fields, reply, code)
		}
	}
	if h.count() != before {
		t.Fatal("a refused generate asked the model")
	}
	reply := h.generate(t, `"kind":"prompt_builder","text":"FAIL-ME"`)
	if reply["reply"] != "error" || reply["code"] != nil || !strings.Contains(reply["message"].(string), "synthetic refusal") {
		t.Fatalf("a model failure: %v", reply)
	}
}

// A generate whose client goes away still finishes (the engine service
// finishes it and drops the answer); one still running when its bound
// ends, or when the server stops, is stopped with its helper: the helper's
// model request goes away and the reply is an internal error.
func TestRealServerBoundsAndStopsAGenerate(t *testing.T) {
	runner := realRunner(t)
	h := newGenerateHome(t)
	_, _, stop := startServer(t, h.fixture, runner, h.env)

	saved := longOps["generate"]
	longOps["generate"] = 3 * time.Second
	t.Cleanup(func() { longOps["generate"] = saved })
	start := time.Now()
	reply := h.generate(t, `"kind":"prompt_builder","text":"HOLD-ME bounded"`)
	if reply["reply"] != "error" || reply["code"] != "internal" {
		t.Fatalf("a generate past its bound: %v", reply)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("the bound took %v", d)
	}
	select {
	case <-h.gone:
	case <-time.After(15 * time.Second):
		t.Fatal("the helper's model request outlived the runner's bound")
	}
	longOps["generate"] = saved

	done := make(chan map[string]any, 1)
	go func() { done <- h.generate(t, `"kind":"prompt_builder","text":"HOLD-ME stopped"`) }()
	for deadline := time.Now().Add(30 * time.Second); h.count() < 2; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the second helper never asked the model")
		}
	}
	stop()
	select {
	case <-h.gone:
	case <-time.After(15 * time.Second):
		t.Fatal("the helper's model request outlived the server")
	}
	if reply := <-done; reply["reply"] != "error" {
		t.Fatalf("a generate stopped with the server: %v", reply)
	}
}

// The client going away does not stop the generation: the helper's model
// request is answered and the server keeps serving.
func TestRealServerFinishesAGenerateWhoseClientLeft(t *testing.T) {
	runner := realRunner(t)
	h := newGenerateHome(t)
	_, c := served(t, h.fixture, runner, h.env)
	conn := dial(t, h.home)
	if _, err := conn.Write([]byte(`{"op":"generate","root":"` + h.root + `","kind":"prompt_builder","text":"HOLD-ME left"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); h.count() < 1; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the helper never asked the model")
		}
	}
	conn.Close()
	time.Sleep(300 * time.Millisecond)
	close(h.release)
	select {
	case <-h.gone:
		t.Fatal("the helper was stopped when its client left")
	case <-time.After(2 * time.Second):
	}
	if reply := h.generate(t, `"kind":"prompt_builder","text":"after"`); reply["reply"] != "generated" {
		t.Fatalf("the next generate: %v", reply)
	}
	if err := c.Require(context.Background(), "generate"); err != nil {
		t.Fatal(err)
	}
}
