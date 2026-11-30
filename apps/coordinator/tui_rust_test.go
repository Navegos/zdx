//go:build unix

package coordinator

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tmux runs one isolated tmux server (its own socket) for a terminal
// client.
type tmux struct {
	t      *testing.T
	bin    string
	socket string
}

// TmuxEnv names the tmux binary (the test sandbox's PATH has none).
const TmuxEnv = "ZDX_SHARED_TEST_TMUX"

func newTmux(t *testing.T) *tmux {
	t.Helper()
	bin := os.Getenv(TmuxEnv)
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("tmux"); err != nil {
			missing(t, "no tmux: set "+TmuxEnv)
		}
	}
	dir, err := os.MkdirTemp("", "tm")
	if err != nil {
		t.Fatal(err)
	}
	m := &tmux{t: t, bin: bin, socket: filepath.Join(dir, "s")}
	t.Cleanup(func() {
		_ = exec.Command(m.bin, "-S", m.socket, "kill-server").Run()
		os.RemoveAll(dir)
	})
	return m
}

func (m *tmux) run(args ...string) string {
	m.t.Helper()
	out, err := exec.Command(m.bin, append([]string{"-S", m.socket}, args...)...).CombinedOutput()
	if err != nil {
		m.t.Fatalf("tmux %v: %v %s", args, err, out)
	}
	return string(out)
}

// start runs command in a new 120x40 pane that stays after it exits.
func (m *tmux) start(command string) {
	m.run("new-session", "-d", "-s", "z", "-x", "120", "-y", "40", "sh", "-c", command+"; echo EXITED $?; sleep 600")
}

func (m *tmux) screen() string { return m.run("capture-pane", "-p", "-t", "z", "-S", "-200") }

func (m *tmux) keys(keys ...string) { m.run(append([]string{"send-keys", "-t", "z"}, keys...)...) }

// await waits until the screen holds text.
func (m *tmux) await(text string, limit time.Duration) {
	m.t.Helper()
	deadline := time.Now().Add(limit)
	for !strings.Contains(m.screen(), text) {
		if time.Now().After(deadline) {
			m.t.Fatalf("the screen never showed %q:\n%s", text, m.screen())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// The chat TUI people run (`zdx-go tui`, unmodified) in a real terminal
// (an isolated tmux server) against the coordinator and a real runner: it
// starts (its whole capability set is served), runs two turns typed at its
// prompt and shows both answers; after both it and the coordinator
// restarted, `--thread` resumes the thread with its history on screen (the
// thread view), and a third turn continues it. The thread file holds
// exactly the runner's lines. The first message titles the thread
// (`generate` and `update_thread`, as against the engine service): one
// title helper run, on the mock's title model, writes its own helper
// thread, and the conversation stores the title.
func TestRealChatTUIAgainstTheServer(t *testing.T) {
	runner := realRunner(t)
	zdxGo := os.Getenv(ZdxGoEnv)
	if zdxGo == "" {
		missing(t, ZdxGoEnv+" not set")
	}
	h := newRealHome(t, nil)
	h.serveTitles(t)
	_, _, stopFirst := startServer(t, h.fixture, runner, h.env)
	tui := func(extra string) string {
		return "cd '" + h.root + "' && env -i PATH=/usr/bin:/bin TERM=xterm-256color HOME='" + h.dir + "' ZDX_HOME='" + h.home + "' '" +
			zdxGo + "' tui --root '" + h.root + "' --zdx /nonexistent" + extra
	}

	term := newTmux(t)
	term.start(tui(""))
	time.Sleep(time.Second)
	if s := term.screen(); strings.Contains(s, "EXITED") {
		t.Fatalf("the TUI did not start:\n%s", s)
	}
	for i, text := range []string{"MSG-1", "MSG-2"} {
		term.keys(text)
		term.keys("Enter")
		term.await("ANSWER-"+string(rune('1'+i)), 30*time.Second)
	}
	id, helpers := threadsByOrigin(t, h)
	waitIdle(t, h, id)
	for deadline := time.Now().Add(15 * time.Second); !strings.Contains(firstLine(t, h, id), `"title":"TITLE-SYNTHETIC"`); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the conversation never stored its title: %s", firstLine(t, h, id))
		}
	}
	h.mu.Lock()
	titles := len(h.titles)
	h.mu.Unlock()
	if titles != 1 || len(helpers) != 1 || helpers[0] != "helper:title" {
		t.Fatalf("one title helper run on the mock: %d title requests, helper threads %v", titles, helpers)
	}
	term.keys("C-d")
	term.await("EXITED 0", 10*time.Second)
	stopFirst()

	_, _, _ = startServer(t, h.fixture, runner, h.env)
	again := newTmux(t)
	again.start(tui(" --thread " + id))
	again.await("ANSWER-2", 15*time.Second)
	if s := again.screen(); !strings.Contains(s, "MSG-1") || !strings.Contains(s, "ANSWER-1") {
		t.Fatalf("the resumed TUI does not show the history:\n%s", s)
	}
	again.keys("MSG-3")
	again.keys("Enter")
	again.await("ANSWER-3", 30*time.Second)
	waitIdle(t, h, id)
	h.mu.Lock()
	third := h.requests[2]
	h.mu.Unlock()
	if !strings.Contains(third, "ANSWER-2") || !strings.Contains(third, "ZDX terminal chat (TUI)") {
		t.Fatal("the resumed turn lacks the history or the chat layer")
	}
	want := "user:MSG-1|assistant:ANSWER-1|user:MSG-2|assistant:ANSWER-2|user:MSG-3|assistant:ANSWER-3"
	if got := strings.Join(savedOf(h, id), "|"); got != want {
		t.Fatalf("saved %q", got)
	}
	if again, helpers := threadsByOrigin(t, h); again != id || len(helpers) != 1 {
		t.Fatalf("the resumed thread was titled again: %s, helpers %v", again, helpers)
	}
	if testing.Verbose() {
		t.Logf("resumed TUI screen:\n%s", again.screen())
	}
}

// threadsByOrigin is the home's one user conversation (a thread without
// origin_kind) and the origin_kind of every other thread.
func threadsByOrigin(t *testing.T, h *realHome) (string, []string) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(h.home, "threads", "*.jsonl"))
	var conversations, helpers []string
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		var meta struct {
			OriginKind string `json:"origin_kind"`
		}
		_ = json.Unmarshal([]byte(firstLine(t, h, id)), &meta)
		if meta.OriginKind == "" {
			conversations = append(conversations, id)
		} else {
			helpers = append(helpers, meta.OriginKind)
		}
	}
	if len(conversations) != 1 {
		t.Fatalf("one conversation, got %v (helpers %v)", conversations, helpers)
	}
	return conversations[0], helpers
}

func firstLine(t *testing.T, h *realHome, id string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(h.home, "threads", id+".jsonl"))
	line, _, _ := strings.Cut(string(b), "\n")
	return line
}

// waitIdle waits until no turn of thread runs and its runner left nothing.
func waitIdle(t *testing.T, h *realHome, thread string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		lease, err := lockLease(h.home, thread)
		if err == nil {
			releaseLease(lease)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("thread %s stayed busy", thread)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
