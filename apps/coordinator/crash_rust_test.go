//go:build unix

package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
	"github.com/tallesborges/zdx/apps/shared/protocol"
)

// service is an engine socket server in its own process: the Rust engine
// service (`zdx engine serve`, chat_turns in_process or child) or `zdx-go
// coordinator serve`, so a test can kill it with SIGKILL.
type service struct {
	t     *testing.T
	mode  string
	f     *fixture
	env   []string
	bin   []string
	cmd   *exec.Cmd
	log   string
	waits chan error
}

// startService starts mode's server on f's home and waits until its
// socket answers.
func startService(t *testing.T, f *fixture, mode, runner, zdxGo string, env []string) *service {
	t.Helper()
	s := &service{t: t, mode: mode, f: f, env: env, log: filepath.Join(f.dir, mode+"-service.log")}
	if mode == "go" {
		s.bin = []string{zdxGo, "coordinator", "--root", f.root, "serve", "--runner", runner}
	} else {
		s.bin = []string{runner, "--root", f.root, "engine", "serve"}
	}
	s.start()
	return s
}

func (s *service) start() {
	s.t.Helper()
	logFile, err := os.OpenFile(s.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		s.t.Fatal(err)
	}
	defer logFile.Close()
	if s.mode != "go" {
		// As the Rust service's own tests do; the coordinator removes a
		// socket that does not answer itself.
		_ = os.Remove(protocol.SocketPath(s.f.home))
	}
	cmd := exec.Command(s.bin[0], s.bin[1:]...)
	cmd.Dir = s.f.root
	cmd.Env = append(append([]string(nil), s.env...), "ZDX_HOME="+s.f.home)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.cmd, s.waits = cmd, make(chan error, 1)
	go func() { s.waits <- cmd.Wait() }()
	s.t.Cleanup(s.kill)
	for deadline := time.Now().Add(30 * time.Second); ; {
		if conn, err := net.Dial("unix", protocol.SocketPath(s.f.home)); err == nil {
			conn.Close()
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("%s: the socket never answered: %s", s.mode, s.output())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// kill stops the server with SIGKILL, as a crash does: nothing of its
// own shutdown runs.
func (s *service) kill() {
	if s.cmd == nil {
		return
	}
	_ = s.cmd.Process.Signal(syscall.SIGKILL)
	<-s.waits
	s.cmd = nil
}

func (s *service) output() string {
	b, _ := os.ReadFile(s.log)
	return string(b)
}

func pgrep(pattern string) bool {
	return exec.Command("pgrep", "-f", pattern).Run() == nil
}

func waitGone(t *testing.T, what, pattern string, limit time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(limit); pgrep(pattern); {
		if time.Now().After(deadline) {
			t.Fatalf("%s still runs %v after the server died", what, limit)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

var bgIDPattern = regexp.MustCompile(`bg-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// bgIDs are the background job ids in a model request, in order of first
// appearance.
func bgIDs(body string) []string {
	var ids []string
	seen := map[string]bool{}
	for _, id := range bgIDPattern.FindAllString(body, -1) {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

// lastToolResult is the JSON a tool returned, from the last message of a
// model request.
func lastToolResult(t *testing.T, body string) map[string]any {
	t.Helper()
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil || len(req.Messages) == 0 {
		t.Fatalf("request: %v", err)
	}
	var blocks []struct {
		Type    string          `json:"type"`
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(req.Messages[len(req.Messages)-1].Content, &blocks)
	for _, block := range blocks {
		if block.Type != "tool_result" {
			continue
		}
		var text string
		if json.Unmarshal(block.Content, &text) != nil {
			var parts []struct{ Text string }
			_ = json.Unmarshal(block.Content, &parts)
			for _, p := range parts {
				text += p.Text
			}
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("tool result %q: %v", text, err)
		}
		return out
	}
	t.Fatalf("no tool result in the last message")
	return nil
}

// threadShape is a thread file's event types (messages with their role),
// in order, without the meta line.
func threadShape(home, thread string) []string {
	data, _ := os.ReadFile(threadFile(home, thread))
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		var ev struct{ Type, Role string }
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Type == "meta" {
			continue
		}
		if ev.Role != "" {
			ev.Type += ":" + ev.Role
		}
		out = append(out, ev.Type)
	}
	return out
}

// drainRun is what one server kind leaves after a crash during a drain.
type drainRun struct {
	Shape    []string
	Moved    string
	Detached string
}

// The server dies (SIGKILL) after turn 1 is saved, while that turn's
// runner still waits for two commands: one moved to the background after
// the foreground bound, and one started with `background: true`. The Rust
// service (in process, and with child turns) and the Go coordinator must
// leave the same result: the waiting runner stops with its server, the
// moved command stops with its runner, and the `background: true` command
// keeps running. After a restart the next turn runs, `background_output`
// reports both jobs the same way, and the thread has the same shape.
func TestRealServerDeathDuringABackgroundDrainMatchesRust(t *testing.T) {
	runner := realRunner(t)
	zdxGo := os.Getenv(ZdxGoEnv)
	if zdxGo == "" {
		missing(t, ZdxGoEnv+" not set")
	}
	runs := map[string]drainRun{}
	for _, mode := range []string{"in_process", "child", "go"} {
		t.Run(mode, func(t *testing.T) {
			runs[mode] = crashDuringDrain(t, mode, runner, zdxGo)
			t.Logf("%+v", runs[mode])
		})
	}
	if len(runs) != 3 {
		return
	}
	want := runs["in_process"]
	for _, mode := range []string{"child", "go"} {
		got := runs[mode]
		if strings.Join(got.Shape, "|") != strings.Join(want.Shape, "|") || got.Moved != want.Moved || got.Detached != want.Detached {
			t.Errorf("%s differs from the Rust service in process:\n%+v\n%+v", mode, got, want)
		}
	}
	t.Logf("in process: %+v", want)
}

func crashDuringDrain(t *testing.T, mode, runner, zdxGo string) drainRun {
	f := newFixture(t)
	thread := "drain-" + mode
	moved, detached := "MOVED-JOB-"+mode+"-"+filepath.Base(f.dir), "DETACHED-JOB-"+mode+"-"+filepath.Base(f.dir)
	t.Cleanup(func() {
		_ = exec.Command("pkill", "-f", moved).Run()
		_ = exec.Command("pkill", "-f", detached).Run()
	})
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(data))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		read := func(i int) {
			ids := bgIDs(string(data))
			if len(ids) <= i {
				io.WriteString(w, sse(fmt.Sprintf("NO-JOB-%d", i)))
				return
			}
			io.WriteString(w, sseTool(fmt.Sprintf("toolu_read_%d", n), "background_output", map[string]any{"bg_id": ids[i]}))
		}
		switch n {
		case 1:
			io.WriteString(w, sseTool("toolu_moved", "Bash", map[string]any{"command": "sleep 45; echo " + moved, "description": "A long job"}))
		case 2:
			io.WriteString(w, sseTool("toolu_detached", "Bash", map[string]any{"command": "sleep 45; echo " + detached, "description": "A detached job", "background": true}))
		case 3:
			io.WriteString(w, sse("T1"))
		case 4:
			read(0)
		case 5:
			read(1)
		default:
			io.WriteString(w, sse("T2"))
		}
	}))
	t.Cleanup(srv.Close)
	config := "model = \"anthropic:claude-sonnet-5\"\nbash_foreground_bound_secs = 1\n"
	if mode != "go" {
		config += "\n[engine]\nchat_turns = \"" + mode + "\"\n"
	}
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + f.dir, "TMPDIR=" + os.TempDir(),
		"ANTHROPIC_API_KEY=test-api-key", "ANTHROPIC_BASE_URL=" + srv.URL}
	s := startService(t, f, mode, runner, zdxGo, env)
	ctx := context.Background()

	turn := func(text string) []chat.Event {
		t.Helper()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		c := chat.New(f.home, f.root)
		sub, err := c.Subscribe(ctx, thread)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: thread, Text: text}); err != nil {
			t.Fatal(err)
		}
		return collect(t, sub, 1)
	}
	final := func(events []chat.Event) string {
		for _, ev := range events {
			if a, _ := ev.Agent(); a.Type == "turn_finished" {
				return a.Status.Status + ":" + a.FinalText
			}
		}
		return ""
	}

	if got := final(turn("start the jobs")); got != "completed:T1" {
		t.Fatalf("turn 1: %q\n%s", got, s.output())
	}
	waiting := "engine chat-turn --thread " + thread
	if !pgrep(moved) || !pgrep(detached) {
		t.Fatalf("the jobs do not run (moved %v, detached %v)", pgrep(moved), pgrep(detached))
	}
	if pgrep(waiting) != (mode != "in_process") {
		t.Fatalf("a runner waits for the jobs: %v", pgrep(waiting))
	}

	s.kill()
	waitGone(t, "the waiting runner", waiting, 15*time.Second)
	waitGone(t, "the moved command", moved, 15*time.Second)
	if !pgrep(detached) {
		t.Fatal("the background: true command stopped with the server")
	}

	s.start()
	if mode != "go" {
		if entries, _ := os.ReadDir(filepath.Join(f.home, "run", "chat-turns")); len(entries) != 0 {
			t.Fatalf("chat-turn files left: %v", entries)
		}
	}
	if got := final(turn("after restart")); got != "completed:T2" {
		t.Fatalf("turn 2: %q\n%s", got, s.output())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 6 {
		t.Fatalf("%d model requests", len(bodies))
	}
	job := func(body string) string {
		data, _ := lastToolResult(t, body)["data"].(map[string]any)
		return fmt.Sprintf("%v/%v", data["status"], data["exit_code"])
	}
	if strings.Count(strings.Join(savedOf(&realHome{fixture: f}, thread), "|"), "user:after restart") != 1 {
		t.Fatalf("saved %q", savedOf(&realHome{fixture: f}, thread))
	}
	return drainRun{Shape: threadShape(f.home, thread), Moved: job(bodies[4]), Detached: job(bodies[5])}
}

// The Go coordinator dies (SIGKILL) while a turn's model request runs,
// with a message queued behind the turn and a steer admitted into it. The
// runner stops with it, unsaved. The next coordinator reconciles what the
// dead one left before the thread runs anything, with the real runner
// under the lease: the turn's message is recorded with one saved failure,
// the queued message is not_started, and the steer is ambiguous (the
// runner may have added it). Nothing runs on its own, and a second restart
// changes nothing. Try again is refused while the steer is ambiguous; once
// the user discarded the steer and the queued message, it answers the
// saved message once, without sending it again.
func TestRealCoordinatorKilledMidTurnReconcilesAtRestart(t *testing.T) {
	runner := realRunner(t)
	zdxGo := os.Getenv(ZdxGoEnv)
	if zdxGo == "" {
		missing(t, ZdxGoEnv+" not set")
	}
	h := newRealHome(t, nil)
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		if n == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(60 * time.Second):
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse(fmt.Sprintf("ANSWER-%d", n)))
	}))
	t.Cleanup(srv.Close)
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return requests
	}
	env := append(append([]string(nil), h.env[:len(h.env)-1]...), "ANTHROPIC_BASE_URL="+srv.URL)
	s := startService(t, h.fixture, "go", runner, zdxGo, env)
	ctx := context.Background()
	c := chat.New(h.home, h.root)
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); count() < 1; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no model request: %s", s.output())
		}
	}
	if st, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "steer me", Steer: true}); err != nil || !st.InTurn {
		t.Fatalf("steer %+v %v", st, err)
	}
	if st, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "queued"}); err != nil || st.InTurn {
		t.Fatalf("queued %+v %v", st, err)
	}

	s.kill()
	waitGone(t, "the runner", "engine chat-turn --thread thread-1", 15*time.Second)
	if got := strings.Join(h.saved(), "|"); got != "user:hello" {
		t.Fatalf("saved before the restart %q", got)
	}

	states := func() map[string]string {
		inputs, err := Inputs(h.home)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, in := range inputs {
			out[in.Text] = in.State
		}
		return out
	}
	settled := func() map[string]string {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			got := states()
			pending := false
			for _, st := range got {
				pending = pending || st == StatePending
			}
			if !pending {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("still pending after the restart: %v\n%s", got, s.output())
			}
		}
	}
	s.start()
	want := map[string]string{"hello": StateRecorded, "queued": StateNotStarted, "steer me": StateAmbiguous}
	if got := settled(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after the restart %v", got)
	}
	if got := strings.Join(h.saved(), "|"); got != "user:hello|notice:turn_failed" || count() != 1 {
		t.Fatalf("saved %q, %d model requests", got, count())
	}
	before := h.threadBytes()
	s.kill()
	s.start()
	if got := settled(); fmt.Sprint(got) != fmt.Sprint(want) || h.threadBytes() != before || count() != 1 {
		t.Fatalf("a second restart changed something: %v, %d requests", got, count())
	}
	if entries, _ := os.ReadDir(filepath.Join(h.home, "run", "go-turns")); len(entries) != 0 {
		t.Logf("turn files the killed coordinator left: %d", len(entries))
	}

	c = chat.New(h.home, h.root)
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Rerun: true}); err == nil || !strings.Contains(err.Error(), "outcome is unknown") {
		t.Fatalf("Try again with an ambiguous steer: %v", err)
	}
	inputs, _ := Inputs(h.home)
	for _, in := range inputs {
		if in.Text != "hello" {
			if err := Discard(h.home, in.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Rerun: true}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	if got := strings.Join(h.saved(), "|"); got != "user:hello|notice:turn_failed|assistant:ANSWER-2" || count() != 2 {
		t.Fatalf("saved %q, %d model requests", got, count())
	}
	if left := states(); len(left) != 0 {
		t.Fatalf("kept %v", left)
	}
}
