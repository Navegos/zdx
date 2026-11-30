//go:build unix

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
	"github.com/tallesborges/zdx/apps/shared/protocol"
)

// The rehearsal of the engine's upgrade from an older build with the Rust
// engine service to this build's Go coordinator, and of the rollback to that
// older build, runs real prebuilt binaries (never built here) under
// procLaunchd on temp homes: RehearsalZdxEnv and RehearsalZdxGoEnv are this
// build's pair, RehearsalOldZdxEnv and RehearsalOldZdxGoEnv a retained older
// pair whose zdx still has `engine serve`. Unset skips; with
// RehearsalStrictEnv set a skip fails.
const (
	RehearsalZdxEnv      = "ZDX_SHARED_TEST_RUNNER"
	RehearsalZdxGoEnv    = "ZDX_SHARED_TEST_ZDX_GO"
	RehearsalOldZdxEnv   = "ZDX_SHARED_TEST_ROLLBACK_ZDX"
	RehearsalOldZdxGoEnv = "ZDX_SHARED_TEST_ROLLBACK_ZDX_GO"
	RehearsalStrictEnv   = "ZDX_SHARED_TEST_STRICT"
)

// procLaunchd is a launchd that runs jobs: bootstrap starts a plist's
// ProgramArguments with its environment (plus HOME, so `zsh -c` reads the
// test home's .zshenv), working directory, and log files, as a session
// leader. KeepAlive restarts a job that exits after throttle. bootout and
// `kickstart -k` send SIGTERM, then SIGKILL after the plist's ExitTimeOut
// (launchd's default otherwise); when the job's process exits, the rest of
// its process group is killed (AbandonProcessGroup false). bootout returns
// before the job is gone, as launchctl does: Loaded stays true until then.
type procLaunchd struct {
	home     string
	throttle time.Duration
	exitWait time.Duration

	mu    sync.Mutex
	jobs  map[string]*procJob
	calls []string
}

type procJob struct {
	target   string
	plist    string
	cmd      *exec.Cmd
	done     chan struct{}
	stopping bool
	starts   int
}

func newProcLaunchd(home string) *procLaunchd {
	return &procLaunchd{home: home, throttle: 300 * time.Millisecond, exitWait: 20 * time.Second, jobs: map[string]*procJob{}}
}

var (
	plistArgs = regexp.MustCompile(`(?s)<key>ProgramArguments</key>\s*<array>(.*?)</array>`)
	plistEnv  = regexp.MustCompile(`(?s)<key>EnvironmentVariables</key>\s*<dict>(.*?)</dict>`)
	plistPair = regexp.MustCompile(`(?s)<key>(.*?)</key>\s*<string>(.*?)</string>`)
	plistInt  = regexp.MustCompile(`(?s)<key>ExitTimeOut</key>\s*<integer>(\d+)</integer>`)
)

func (l *procLaunchd) Run(args ...string) error {
	l.mu.Lock()
	l.calls = append(l.calls, strings.Join(args, " "))
	l.mu.Unlock()
	switch args[0] {
	case "bootstrap":
		label := strings.TrimSuffix(filepath.Base(args[2]), ".plist")
		target := args[1] + "/" + label
		l.mu.Lock()
		if l.jobs[target] != nil {
			l.mu.Unlock()
			return errors.New("launchctl bootstrap failed: Bootstrap failed: 5: Input/output error")
		}
		j := &procJob{target: target, plist: args[2]}
		l.jobs[target] = j
		l.mu.Unlock()
		return l.start(j)
	case "bootout":
		l.mu.Lock()
		j := l.jobs[args[1]]
		if j != nil {
			j.stopping = true
		}
		l.mu.Unlock()
		if j == nil {
			return errors.New("launchctl bootout failed: Boot-out failed: 3: No such process")
		}
		go func() {
			l.stop(j)
			l.mu.Lock()
			delete(l.jobs, j.target)
			l.mu.Unlock()
		}()
		return nil
	case "kickstart":
		target := args[len(args)-1]
		l.mu.Lock()
		j := l.jobs[target]
		l.mu.Unlock()
		if j == nil {
			return errors.New("launchctl kickstart failed: Could not find service")
		}
		if len(args) > 2 && args[1] == "-k" {
			l.mu.Lock()
			j.stopping = true
			l.mu.Unlock()
			l.stop(j)
			l.mu.Lock()
			j.stopping = false
			l.mu.Unlock()
		}
		return l.start(j)
	}
	return fmt.Errorf("procLaunchd: unexpected launchctl %v", args)
}

func (l *procLaunchd) Loaded(target string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.jobs[target] != nil
}

// start runs j's plist now and restarts it whenever it exits on its own.
func (l *procLaunchd) start(j *procJob) error {
	b, err := os.ReadFile(j.plist)
	if err != nil {
		return err
	}
	plist := string(b)
	m := plistArgs.FindStringSubmatch(plist)
	if m == nil {
		return errors.New("procLaunchd: no ProgramArguments")
	}
	argv := plistStrings(m[1])
	env := []string{"HOME=" + l.home, "TMPDIR=" + os.TempDir(), "USER=" + os.Getenv("USER")}
	if e := plistEnv.FindStringSubmatch(plist); e != nil {
		for _, p := range plistPair.FindAllStringSubmatch(e[1], -1) {
			env = append(env, xmlUnescape(p[1])+"="+xmlUnescape(p[2]))
		}
	}
	wd, _ := plistStringAfterKey(plist, "WorkingDirectory")
	outPath, _ := plistStringAfterKey(plist, "StandardOutPath")
	errPath, _ := plistStringAfterKey(plist, "StandardErrorPath")
	open := func(p string) (*os.File, error) {
		return os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	}
	stdout, err := open(outPath)
	if err != nil {
		return err
	}
	stderr, err := open(errPath)
	if err != nil {
		stdout.Close()
		return err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, cmd.Dir, cmd.Stdout, cmd.Stderr = env, wd, stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		stdout.Close()
		stderr.Close()
		return err
	}
	done := make(chan struct{})
	l.mu.Lock()
	j.cmd, j.done = cmd, done
	j.starts++
	l.mu.Unlock()
	go func() {
		_ = cmd.Wait()
		stdout.Close()
		stderr.Close()
		// AbandonProcessGroup false: the rest of the job's group goes too.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		close(done)
		l.mu.Lock()
		keep := !j.stopping && l.jobs[j.target] == j && j.cmd == cmd
		l.mu.Unlock()
		if keep {
			time.Sleep(l.throttle)
			l.mu.Lock()
			keep = !j.stopping && l.jobs[j.target] == j && j.cmd == cmd
			l.mu.Unlock()
			if keep {
				_ = l.start(j)
			}
		}
	}()
	return nil
}

// stop ends j's current process: SIGTERM, SIGKILL after ExitTimeOut.
func (l *procLaunchd) stop(j *procJob) {
	l.mu.Lock()
	cmd, done := j.cmd, j.done
	l.mu.Unlock()
	if cmd == nil {
		return
	}
	wait := l.exitWait
	if b, err := os.ReadFile(j.plist); err == nil {
		if m := plistInt.FindStringSubmatch(string(b)); m != nil {
			n, _ := strconv.Atoi(m[1])
			wait = time.Duration(n) * time.Second
		}
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(wait):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
}

// mainPID is the PID of target's running process, 0 when none.
func (l *procLaunchd) mainPID(target string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	j := l.jobs[target]
	if j == nil || j.cmd == nil {
		return 0
	}
	select {
	case <-j.done:
		return 0
	default:
	}
	return j.cmd.Process.Pid
}

func (l *procLaunchd) shutdown() {
	l.mu.Lock()
	var jobs []*procJob
	for _, j := range l.jobs {
		j.stopping = true
		jobs = append(jobs, j)
	}
	l.mu.Unlock()
	for _, j := range jobs {
		l.stop(j)
	}
}

// mockModel is an Anthropic endpoint: each answer is ANSWER-<n>; hold
// blocks answer n until release is closed.
type mockModel struct {
	srv     *httptest.Server
	mu      sync.Mutex
	n       int
	hold    map[int]chan struct{}
	started map[int]chan struct{}
}

func newMockModel(t *testing.T) *mockModel {
	m := &mockModel{hold: map[int]chan struct{}{}, started: map[int]chan struct{}{}}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if bytes.Contains(body, []byte("Generate a short, descriptive thread title")) {
			io.WriteString(w, anthropicSSE("TITLE-SYNTHETIC"))
			return
		}
		m.mu.Lock()
		m.n++
		n := m.n
		hold, started := m.hold[n], m.started[n]
		m.mu.Unlock()
		if started != nil {
			close(started)
		}
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		io.WriteString(w, anthropicSSE("ANSWER-"+strconv.Itoa(n)))
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// holdAnswer makes answer n wait for the returned release; started closes
// when its request arrives.
func (m *mockModel) holdAnswer(n int) (release func(), started <-chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, s := make(chan struct{}), make(chan struct{})
	m.hold[n], m.started[n] = h, s
	var once sync.Once
	return func() { once.Do(func() { close(h) }) }, s
}

func anthropicSSE(text string) string {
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

func rehearsalBinaries(t *testing.T) (zdx, zdxGo, oldZdx, oldZdxGo string) {
	t.Helper()
	zdx, zdxGo = os.Getenv(RehearsalZdxEnv), os.Getenv(RehearsalZdxGoEnv)
	oldZdx, oldZdxGo = os.Getenv(RehearsalOldZdxEnv), os.Getenv(RehearsalOldZdxGoEnv)
	if zdx == "" || zdxGo == "" || oldZdx == "" || oldZdxGo == "" {
		why := RehearsalZdxEnv + ", " + RehearsalZdxGoEnv + ", " + RehearsalOldZdxEnv + ", and " + RehearsalOldZdxGoEnv + " not set"
		if os.Getenv(RehearsalStrictEnv) != "" {
			t.Fatal(why)
		}
		t.Skip(why)
	}
	if _, err := os.Stat("/bin/zsh"); err != nil {
		t.Skip("the plists run /bin/zsh")
	}
	return zdx, zdxGo, oldZdx, oldZdxGo
}

// installByRename puts src at dst as `just install` does: a temp name,
// then a rename, never a write into a binary that may be running.
func installByRename(t *testing.T, src, dst string) {
	t.Helper()
	tmp := filepath.Join(filepath.Dir(dst), "."+filepath.Base(dst)+".new")
	copyExe(t, src, tmp)
	if err := os.Rename(tmp, dst); err != nil {
		t.Fatal(err)
	}
}

func copyExe(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(src, dst); err != nil {
		t.Fatal(err)
	}
}

type rehearsal struct {
	t       *testing.T
	h       *Host
	l       *procLaunchd
	model   *mockModel
	root    string
	gens    string
	program string
	env     []string
}

func (r *rehearsal) engineTarget() string { return r.h.serviceTarget(Engine) }

// send runs one chat turn (the chat TUI's submit, apps/shared/chat) on the
// home's engine socket and waits until the thread is idle again. The Go
// coordinator serves neither an unrouted `zdx engine send --ordinary` nor
// `--wait` (follow settled), so the CLI is not the client here.
func (r *rehearsal) send(thread, text string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c := chat.New(r.h.ZdxHome, r.root)
	sub, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: thread, Text: text})
	if err != nil {
		return "", err
	}
	for {
		idle, err := r.idle(ctx, thread)
		if err == nil && idle && strings.Contains(r.thread(thread), text) {
			return fmt.Sprintf("input %d", sub.InputID), nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("thread %s did not settle: %v (%v)", thread, ctx.Err(), err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// idle: the engine's status reports thread with no turn running, queued,
// or delivering.
func (r *rehearsal) idle(ctx context.Context, thread string) (bool, error) {
	line, _ := protocol.EncodeLine("status", protocol.Status{})
	out, err := r.h.engineClient().Call(ctx, line, 0)
	if err != nil {
		return false, err
	}
	report, err := decodeStatus(out)
	if err != nil {
		return false, err
	}
	for _, t := range report.Threads {
		if t.ThreadID == thread {
			return t.State == "idle" && t.QueuedInputs == 0, nil
		}
	}
	return true, nil
}

func (r *rehearsal) mustSend(thread, text, answer string) {
	r.t.Helper()
	out, err := r.send(thread, text)
	if err != nil {
		r.t.Fatalf("send %q: %v\n%s\n%s", text, err, out, r.logs())
	}
	if !strings.Contains(r.thread(thread), answer) {
		r.t.Fatalf("thread %s has no %s after %q:\n%s\n%s", thread, answer, text, r.thread(thread), r.logs())
	}
}

func (r *rehearsal) thread(id string) string {
	b, _ := os.ReadFile(filepath.Join(r.h.ZdxHome, "threads", id+".jsonl"))
	return string(b)
}

func (r *rehearsal) logs() string {
	b, _ := os.ReadFile(r.h.LogPath(Engine, true))
	if len(b) > 6000 {
		b = b[len(b)-6000:]
	}
	return "engine.err:\n" + string(b)
}

// engine is the running engine's PID and executable; the launchd job's
// main process executable too.
func (r *rehearsal) engine() (pid int, exe, job string) {
	r.t.Helper()
	pid, ok := r.h.runningPID(Engine)
	if !ok {
		r.t.Fatalf("no engine runs\n%s", r.logs())
	}
	exe, _ = executableOf(pid)
	job, _ = executableOf(r.l.mainPID(r.engineTarget()))
	return pid, exe, job
}

func (r *rehearsal) waitEngine(oldPID int) {
	r.t.Helper()
	if !r.h.waitForEngine(oldPID, oldPID != 0, 60*time.Second) {
		r.t.Fatalf("the engine did not answer\n%s", r.logs())
	}
}

func parentOf(pid int) int {
	out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return n
}

// TestRehearseTheUpgradeFromTheRustEngineAndTheRollback is the offline
// rehearsal of moving an installed older build (its Rust engine service and
// its plist) to this build, and back: an older install answers a turn; a
// restart with no current generation changes nothing; a turn in flight
// refuses the reinstall; a restart adopts the legacy plist onto generation A
// through the launcher; one engine per home; a crash restart; an upgrade to
// B and a generation rollback; prune; then the full rollback restores the
// older binaries and their plist by hand, and the older Rust engine service
// answers the same thread, which holds every turn once, in order.
func TestRehearseTheUpgradeFromTheRustEngineAndTheRollback(t *testing.T) {
	t.Parallel()
	zdx, zdxGo, oldZdx, oldZdxGo := rehearsalBinaries(t)
	dir, err := os.MkdirTemp("", "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = makeWritable(dir); os.RemoveAll(dir) })
	dir, _ = filepath.EvalSymlinks(dir)
	home := filepath.Join(dir, "u")
	l := newProcLaunchd(home)
	t.Cleanup(l.shutdown)
	h := &Host{Home: home, ZdxHome: filepath.Join(dir, "z"), UID: 501, Launchd: l,
		Timing: Timing{Poll: 100 * time.Millisecond, Polls: 300, EngineReady: 60 * time.Second, Preflight: 30 * time.Second}}
	model := newMockModel(t)
	r := &rehearsal{t: t, h: h, l: l, model: model, root: filepath.Join(dir, "root"), gens: h.DefaultGenerations(),
		program: h.DefaultProgram()}
	for _, d := range []string{r.root, h.runPath(""), h.logsDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The provider key comes from ~/.zshenv, as on the host.
	write(t, filepath.Join(home, ".zshenv"), "export ANTHROPIC_API_KEY=test-api-key\nexport ANTHROPIC_BASE_URL="+model.srv.URL+"\n")
	write(t, filepath.Join(h.ZdxHome, "config.toml"), "model = \"anthropic:claude-sonnet-5\"\ntitle_model = \"anthropic:claude-sonnet-5\"\n")
	r.env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "TMPDIR=" + os.TempDir(), "ZDX_HOME=" + h.ZdxHome}
	thread := chat.NewThreadID()

	// 1. The older install: its binaries and its Rust engine plist, as its
	// own `zdx service install` wrote it; the operator keeps a copy of all
	// three for the rollback.
	installByRename(t, oldZdx, h.DefaultProgram())
	installByRename(t, oldZdxGo, h.DefaultGoProgram())
	legacy := legacyRustEnginePlist(h, r.program, r.root)
	write(t, h.PlistPath(Engine), legacy)
	kept := filepath.Join(dir, "kept")
	copyExe(t, h.DefaultProgram(), filepath.Join(kept, "zdx"))
	copyExe(t, h.DefaultGoProgram(), filepath.Join(kept, "zdx-go"))
	if err := l.Run("bootstrap", h.domainTarget(), h.PlistPath(Engine)); err != nil {
		t.Fatal(err)
	}
	r.waitEngine(0)
	rustPID, exe, job := r.engine()
	if exe != r.program || job != r.program || h.RunningGeneration(r.gens) != "" {
		t.Fatalf("the older Rust engine runs %s (job %s)", exe, job)
	}
	r.mustSend(thread, "first", "ANSWER-1")

	// 2. This build installed; nothing to run yet: a restart finds the
	// legacy plist outdated but changes nothing without a generation.
	installByRename(t, zdx, h.DefaultProgram())
	installByRename(t, zdxGo, h.DefaultGoProgram())
	if _, err := h.Restart([]Service{Engine}, false); err == nil || !strings.Contains(err.Error(), "not changed") {
		t.Fatalf("a restart without a current generation: %v", err)
	}
	if b, _ := os.ReadFile(h.PlistPath(Engine)); string(b) != legacy {
		t.Fatal("a refused restart rewrote the plist")
	}
	if pid, _, _ := r.engine(); pid != rustPID {
		t.Fatal("a refused restart changed the engine")
	}

	// 3. Two generations of this build; staging changes nothing.
	for _, id := range []string{"A", "B"} {
		if _, err := h.Stage(StageOptions{Generations: r.gens, ID: id, Zdx: zdx, ZdxGo: zdxGo}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.Stage(StageOptions{Generations: r.gens, ID: "A", Zdx: zdx, ZdxGo: zdxGo}); err == nil {
		t.Fatal("generation A was staged twice")
	}
	if err := os.WriteFile(filepath.Join(r.gens, "generations", "A", "zdx"), []byte("x"), 0o755); err == nil {
		t.Fatal("a staged generation is writable")
	}
	if _, err := h.Use(r.gens, "A"); err != nil {
		t.Fatal(err)
	}

	// 4. A turn in flight refuses the reinstall; nothing changes.
	release, started := model.holdAnswer(2)
	sent := make(chan error, 1)
	go func() { _, err := r.send(thread, "second"); sent <- err }()
	select {
	case <-started:
	case <-time.After(60 * time.Second):
		t.Fatalf("the second turn did not reach the model\n%s", r.logs())
	}
	_, err = h.Restart([]Service{Engine}, false)
	var blocked *Blocked
	if !errors.As(err, &blocked) {
		t.Fatalf("a restart during a turn: %v", err)
	}
	if b, _ := os.ReadFile(h.PlistPath(Engine)); string(b) != legacy {
		t.Fatal("a refused restart rewrote the plist")
	}
	release()
	if err := <-sent; err != nil {
		t.Fatalf("the held turn: %v\n%s", err, r.logs())
	}
	if !strings.Contains(r.thread(thread), "ANSWER-2") {
		t.Fatal("the held turn was not saved")
	}

	// 5. The adoption: a restart installs the Go coordinator in place of the
	// legacy plist; the launcher stays the job, generation A's coordinator is
	// its child, and the same thread goes on.
	before := r.thread(thread)
	lines, err := h.Restart([]Service{Engine}, false)
	if err != nil {
		t.Fatalf("adoption: %v\n%s", err, r.logs())
	}
	t.Log(lines)
	r.waitEngine(rustPID)
	coordPID, exe, job := r.engine()
	genA := filepath.Join(r.gens, "generations", "A")
	if exe != filepath.Join(genA, "zdx-go") || job != r.program {
		t.Fatalf("after the adoption the engine runs %s under job %s", exe, job)
	}
	if parentOf(coordPID) != l.mainPID(r.engineTarget()) {
		t.Fatal("the coordinator is not the launcher's child")
	}
	if !h.Report().Services[2].Coordinator.equal(CoordinatorStatus{Current: "A", Generations: r.gens, Running: "A"}) {
		t.Fatalf("status: %+v", h.Report().Services[2].Coordinator)
	}
	if after := r.thread(thread); after != before {
		t.Fatal("the adoption changed the thread")
	}
	r.mustSend(thread, "third", "ANSWER-3")
	if !strings.HasPrefix(r.thread(thread), before) {
		t.Fatal("the coordinator's turn rewrote earlier lines")
	}

	// 6. One engine per home: neither another coordinator nor the older
	// Rust engine service starts beside it.
	for _, c := range []struct {
		argv []string
		why  string
	}{
		{[]string{filepath.Join(kept, "zdx"), "--root", r.root, "engine", "serve"}, "engine is already running (PID " + strconv.Itoa(coordPID) + ")"},
		{[]string{filepath.Join(genA, "zdx-go"), "coordinator", "--root", r.root, "serve", "--runner", filepath.Join(genA, "zdx")},
			"another zdx-go coordinator serves this home"},
	} {
		argv := c.argv
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = r.env
		done := make(chan error, 1)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(out.String(), c.why) {
				t.Fatalf("%s beside the coordinator: %v\n%s", argv[0], err, out.String())
			}
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatalf("%s kept running beside the coordinator:\n%s", argv[0], out.String())
		}
	}
	if pid, _, _ := r.engine(); pid != coordPID {
		t.Fatal("a second engine changed the running one")
	}

	// 7. A crashed launcher: launchd kills its group, restarts the job, and
	// a new coordinator on A answers.
	_ = syscall.Kill(l.mainPID(r.engineTarget()), syscall.SIGKILL)
	r.waitEngine(coordPID)
	coordPID, exe, _ = r.engine()
	if exe != filepath.Join(genA, "zdx-go") {
		t.Fatalf("after a crash the engine runs %s", exe)
	}
	r.mustSend(thread, "fourth", "ANSWER-4")

	// 8. Upgrade: current moves to B; the running coordinator keeps A
	// until a restart, which takes B and keeps the coordinator plist.
	if _, err := h.Use(r.gens, "B"); err != nil {
		t.Fatal(err)
	}
	if g := h.RunningGeneration(r.gens); g != "A" {
		t.Fatalf("moving current changed the running generation to %q", g)
	}
	if err := h.Prune(r.gens, "A"); err == nil {
		t.Fatal("a generation in use was pruned")
	}
	if _, err := h.Restart([]Service{Engine}, false); err != nil {
		t.Fatal(err)
	}
	r.waitEngine(coordPID)
	coordPID, _, _ = r.engine()
	if g := h.RunningGeneration(r.gens); g != "B" {
		t.Fatalf("after the restart the generation is %q\n%s", g, r.logs())
	}
	if l, _ := h.InstalledLaunch(Engine); l.Generations != r.gens || l.IsOutdated(Engine) {
		t.Fatal("the restart changed the engine's install root")
	}
	r.mustSend(thread, "fifth", "ANSWER-5")

	// 9. Rollback of the generation: back to A, then B can go.
	if _, err := h.Use(r.gens, "A"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Restart([]Service{Engine}, false); err != nil {
		t.Fatal(err)
	}
	r.waitEngine(coordPID)
	coordPID, _, _ = r.engine()
	if g := h.RunningGeneration(r.gens); g != "A" {
		t.Fatalf("after the rollback the generation is %q", g)
	}
	if err := h.Prune(r.gens, "A"); err == nil {
		t.Fatal("the current generation was pruned")
	}
	if err := h.Prune(r.gens, "B"); err != nil {
		t.Fatal(err)
	}

	// 10. The full rollback, by hand, as the runbook does it: stop the
	// engine job, put the kept older binaries and their plist back, start
	// it. The older Rust engine service answers the same thread, which holds
	// every turn of both builds once, in order.
	if err := l.Run("bootout", h.serviceTarget(Engine)); err != nil {
		t.Fatal(err)
	}
	h.waitUntilUnloaded(Engine)
	installByRename(t, filepath.Join(kept, "zdx"), h.DefaultProgram())
	installByRename(t, filepath.Join(kept, "zdx-go"), h.DefaultGoProgram())
	write(t, h.PlistPath(Engine), legacy)
	if err := l.Run("bootstrap", h.domainTarget(), h.PlistPath(Engine)); err != nil {
		t.Fatal(err)
	}
	r.waitEngine(coordPID)
	pid, exe, job := r.engine()
	if pid == coordPID || exe != r.program || job != r.program || h.RunningGeneration(r.gens) != "" {
		t.Fatalf("after the rollback the engine runs %s (job %s)", exe, job)
	}
	r.mustSend(thread, "sixth", "ANSWER-6")
	saved := r.thread(thread)
	last := -1
	for n := 1; n <= 6; n++ {
		answer := "ANSWER-" + strconv.Itoa(n)
		if strings.Count(saved, answer) != 1 {
			t.Fatalf("%s is saved %d times", answer, strings.Count(saved, answer))
		}
		i := strings.Index(saved, answer)
		if i < last {
			t.Fatalf("%s is out of order", answer)
		}
		last = i
	}
	model.mu.Lock()
	requests := model.n
	model.mu.Unlock()
	if n := requests; n != 6 {
		t.Fatalf("%d model requests for 6 turns (a turn ran twice or not at all)", n)
	}
}

func (c *CoordinatorStatus) equal(o CoordinatorStatus) bool { return c != nil && *c == o }
