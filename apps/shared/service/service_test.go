package service

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/protocol"
	"github.com/tallesborges/zdx/apps/shared/sandbox"
)

func TestMain(m *testing.M) { os.Exit(sandbox.Main(m.Run)) }

// fakeLaunchd keeps loaded jobs in memory and records every call. A
// kickstart runs onKickstart, which plays the restarted process.
type fakeLaunchd struct {
	mu          sync.Mutex
	calls       []string
	loaded      map[string]bool
	fail        map[string]error
	onKickstart func(target string)
	onBootstrap func(plist string)
}

func newFakeLaunchd() *fakeLaunchd {
	return &fakeLaunchd{loaded: map[string]bool{}, fail: map[string]error{}}
}

func (f *fakeLaunchd) Run(args ...string) error {
	f.mu.Lock()
	f.calls = append(f.calls, strings.Join(args, " "))
	err := f.fail[args[0]]
	f.mu.Unlock()
	if err != nil {
		return err
	}
	switch args[0] {
	case "bootstrap":
		label := strings.TrimSuffix(filepath.Base(args[2]), ".plist")
		f.mu.Lock()
		f.loaded[args[1]+"/"+label] = true
		f.mu.Unlock()
		if f.onBootstrap != nil {
			f.onBootstrap(args[2])
		}
	case "bootout":
		f.mu.Lock()
		delete(f.loaded, args[1])
		f.mu.Unlock()
	case "kickstart":
		if f.onKickstart != nil {
			f.onKickstart(args[len(args)-1])
		}
	}
	return nil
}

func (f *fakeLaunchd) Loaded(target string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loaded[target]
}

func (f *fakeLaunchd) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// testHost is a Host on fresh, short temp directories (Unix socket paths
// are limited to 104 bytes on macOS) with a fake launchd.
func testHost(t *testing.T) (*Host, *fakeLaunchd) {
	t.Helper()
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	dir, _ = filepath.EvalSymlinks(dir)
	l := newFakeLaunchd()
	h := &Host{Home: filepath.Join(dir, "u"), ZdxHome: filepath.Join(dir, "z"), UID: 501, Launchd: l,
		Timing: Timing{Poll: time.Millisecond, Polls: 40, EngineReady: 2 * time.Second, Preflight: 5 * time.Second}}
	for _, d := range []string{h.Home, h.runPath("")} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	return h, l
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exe(t *testing.T, path, script string) {
	t.Helper()
	write(t, path, "#!/bin/sh\n"+script+"\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// liveChild is a running process other than this one.
func liveChild(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd.Process.Pid
}

// deadPID is the PID of a process that exited and was reaped.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func writePID(t *testing.T, h *Host, name string, pid int) {
	t.Helper()
	write(t, h.runPath(name+".pid"), strconv.Itoa(pid))
}

func install(t *testing.T, h *Host, s Service) {
	t.Helper()
	write(t, h.PlistPath(s), h.RenderPlist(s, h.DefaultProgramFor(s), "/r"))
}

func TestTargetsLabelsAndOrder(t *testing.T) {
	t.Parallel()
	for target, want := range map[string]string{"bot": "bot", "scheduler": "scheduler", "engine": "engine", "all": "bot,scheduler,engine"} {
		got, err := ParseTarget(target)
		if err != nil || names(got) != strings.ReplaceAll(want, ",", ", ") {
			t.Fatalf("%s: %v %v", target, got, err)
		}
	}
	if _, err := ParseTarget("monitor"); err == nil || err.Error() != "unknown service 'monitor' (expected: bot, scheduler, engine, all)" {
		t.Fatal(err)
	}
	if Bot.Label() != "dev.zdx.bot" || Scheduler.Label() != "dev.zdx.scheduler" || Engine.Label() != "dev.zdx.engine" {
		t.Fatal("labels")
	}
	if got := names(restartOrder(All)); got != "engine, scheduler, bot" {
		t.Fatal(got)
	}
	if got := names(restartOrder([]Service{Bot})); got != "bot" {
		t.Fatal(got)
	}
}

func TestFormatUptime(t *testing.T) {
	t.Parallel()
	for d, want := range map[time.Duration]string{59 * time.Second: "59s", 61 * time.Second: "1m", 3*time.Hour + 5*time.Minute: "3h 5m", 50 * time.Hour: "2d 2h"} {
		if got := FormatUptime(d); got != want {
			t.Fatalf("%v: %q", d, got)
		}
	}
}

// fixtureHost is the synthetic machine of the golden plists.
func fixtureHost() *Host { return &Host{Home: "/Users/x", ZdxHome: "/Users/x/.zdx"} }

// The plists are byte-identical to what the Rust `zdx service install`
// wrote (the golden files were checked against it). The Rust reader
// (zdx_engine::service::parse_launch) parses the same files.
func TestPlistsMatchTheGoldenFiles(t *testing.T) {
	t.Parallel()
	h := fixtureHost()
	golden := map[string]string{"escaped": h.RenderPlist(Scheduler, "/tmp/a&b/zdx", "/Users/x/it's <work> & co")}
	for _, s := range All {
		golden[string(s)] = h.RenderPlist(s, h.DefaultProgramFor(s), "/Users/x/projects/zdx")
	}
	for name, got := range golden {
		path := filepath.Join("testdata", name+".plist")
		if os.Getenv("ZDX_SHARED_TEST_UPDATE") == "1" {
			write(t, path, got)
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Fatalf("%s plist differs:\n%s", name, got)
		}
	}
}

func TestPlistEscapesAndReadsBack(t *testing.T) {
	t.Parallel()
	h := fixtureHost()
	root := "/Users/x/it's <work> & co"
	plist := h.RenderPlist(Scheduler, "/tmp/a&b/zdx", root)
	if !strings.Contains(plist, "/tmp/a&amp;b/zdx") || !strings.Contains(plist, `'/Users/x/it'\''s &lt;work&gt; &amp; co'`) {
		t.Fatal(plist)
	}
	l, err := ParseLaunch(plist)
	if err != nil {
		t.Fatal(err)
	}
	if l.Root != root || l.WorkingDirectory != root || l.ZdxHome == nil || *l.ZdxHome != "/Users/x/.zdx" {
		t.Fatalf("%+v", l)
	}
	if strings.Join(l.Args, " ") != "--root "+root+" jobs scheduler" {
		t.Fatal(l.Args)
	}
	if _, err := ParseLaunch("<plist></plist>"); err == nil {
		t.Fatal("parsed an empty plist")
	}
	if shellQuote("/tmp/it's") != `'/tmp/it'\''s'` {
		t.Fatal(shellQuote("/tmp/it's"))
	}
	if strings.Contains(h.RenderPlist(Scheduler, "/x/zdx", "/p"), "ExitTimeOut") {
		t.Fatal("only the bot has ExitTimeOut")
	}
}

func TestOutdatedDefinitions(t *testing.T) {
	t.Parallel()
	h := fixtureHost()
	root := "/Users/x/projects/zdx"
	current := h.RenderPlist(Bot, "/Users/x/.local/bin/zdx-go", root)
	parse := func(p string) *Launch {
		l, err := ParseLaunch(p)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	if parse(current).IsOutdated(Bot) {
		t.Fatal("current is outdated")
	}
	// Another program path with the same arguments (`install --program`).
	if parse(h.RenderPlist(Bot, "/tmp/build/zdx-go", root)).IsOutdated(Bot) {
		t.Fatal("--program is outdated")
	}
	legacy := strings.Replace(current, "exec '/Users/x/.local/bin/zdx-go' 'gateway' '--root'", "exec '/Users/x/.local/bin/zdx-gateway' '--root'", 1)
	if legacy == current || !parse(legacy).IsOutdated(Bot) {
		t.Fatal("legacy bot is current")
	}
	if parse(h.RenderPlist(Scheduler, "/Users/x/.local/bin/zdx", root)).IsOutdated(Scheduler) {
		t.Fatal("scheduler is outdated")
	}
}

func TestCheckProgram(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	zdx := filepath.Join(dir, "zdx")
	write(t, zdx, "")
	if err := CheckProgram(Bot, zdx); err == nil || !strings.Contains(err.Error(), "runs the Go gateway") {
		t.Fatal(err)
	}
	if err := CheckProgram(Scheduler, zdx); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "zdx-go")
	if err := CheckProgram(Bot, missing); err == nil || !strings.Contains(err.Error(), "just go-install") {
		t.Fatal(err)
	}
	if err := CheckProgram(Engine, filepath.Join(dir, "nope")); err == nil || !strings.Contains(err.Error(), "run `just install` first") {
		t.Fatal(err)
	}
}

func TestLivenessTellsZombiesFromLiveProcesses(t *testing.T) {
	t.Parallel()
	if !Alive(os.Getpid()) || !Alive(liveChild(t)) {
		t.Fatal("a live process is not alive")
	}
	if Alive(deadPID(t)) || Alive(0) || Alive(-1) {
		t.Fatal("a dead PID is alive")
	}
	child := exec.Command("true")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && Alive(pid) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := exec.Command("kill", "-0", strconv.Itoa(pid)).Run(); err != nil {
		t.Fatalf("kill -0 fails for the unreaped child, so this is not the zombie case: %v", err)
	}
	if Alive(pid) {
		t.Fatal("an unreaped zombie is alive")
	}
	_ = child.Wait()
	if b, ok := Birth(os.Getpid()); !ok || b == 0 {
		t.Fatal("no birth for this process")
	}
}

func TestRunningRemovesAStalePIDFileUnlessObserving(t *testing.T) {
	t.Parallel()
	h, _ := testHost(t)
	writePID(t, h, "bot", deadPID(t))
	h.Observe = true
	if h.Running("bot") != nil || !isFile(h.runPath("bot.pid")) {
		t.Fatal("observe changed the PID file")
	}
	h.Observe = false
	if h.Running("bot") != nil || isFile(h.runPath("bot.pid")) {
		t.Fatal("stale PID file kept")
	}
	writePID(t, h, "bot", os.Getpid())
	if p := h.Running("bot"); p == nil || p.PID != os.Getpid() || p.Started == nil {
		t.Fatalf("%+v", p)
	}
}

func marker(t *testing.T, h *Host, name string, fields map[string]any) string {
	t.Helper()
	b, _ := json.Marshal(fields)
	path := h.runPath(filepath.Join("agents", name+".json"))
	write(t, path, string(b))
	return path
}

// A marker counts while the process that wrote it runs: same PID and start
// time, or (without birth_id) a process not started after the marker.
func TestActiveRunsUseProcessIdentity(t *testing.T) {
	t.Parallel()
	h, _ := testHost(t)
	me := os.Getpid()
	birth, ok := Birth(me)
	if !ok {
		t.Skip("no process start times here")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	live := marker(t, h, "live", map[string]any{"pid": me, "birth_id": birth, "started_at": now, "thread_id": "t1"})
	legacy := marker(t, h, "legacy", map[string]any{"pid": me, "started_at": now, "thread_id": nil, "surface": nil, "model": nil})
	reused := marker(t, h, "reused", map[string]any{"pid": me, "birth_id": birth + 1, "started_at": now})
	gone := marker(t, h, "gone", map[string]any{"pid": deadPID(t), "started_at": now})
	corrupt := h.runPath("agents/corrupt.json")
	write(t, corrupt, "{")
	old := marker(t, h, "old", map[string]any{"pid": me, "started_at": "2020-01-01T00:00:00Z"})

	h.Observe = true
	if n := len(h.ActiveRuns()); n != 2 && !(n == 3 && !birthIsWallClock) {
		t.Fatalf("observe: %d runs", n)
	}
	for _, p := range []string{reused, gone, corrupt, old} {
		if !isFile(p) {
			t.Fatalf("observe removed %s", p)
		}
	}
	h.Observe = false
	runs := h.ActiveRuns()
	if birthIsWallClock && len(runs) != 2 {
		t.Fatalf("%+v", runs)
	}
	for _, p := range []string{live, legacy} {
		if !isFile(p) {
			t.Fatalf("removed live %s", p)
		}
	}
	for _, p := range []string{reused, gone, corrupt} {
		if isFile(p) {
			t.Fatalf("kept stale %s", p)
		}
	}
	if birthIsWallClock && isFile(old) {
		t.Fatal("kept a marker older than its process")
	}
}

func activeRun(t *testing.T, h *Host) {
	t.Helper()
	marker(t, h, "active", map[string]any{"pid": os.Getpid(), "started_at": time.Now().UTC().Format(time.RFC3339Nano), "thread_id": "test-thread", "surface": "test", "model": "m"})
}

func TestTheGuardBlocksActiveRunsUnlessForced(t *testing.T) {
	t.Parallel()
	h, _ := testHost(t)
	if err := h.guard("restart", All, false); err != nil {
		t.Fatal(err)
	}
	activeRun(t, h)
	err := h.guard("restart", All, false)
	var b *Blocked
	if !errors.As(err, &b) || b.ActiveRuns != 1 || err.Error() != "restart blocked: 1 active agent run is still running" {
		t.Fatal(err)
	}
	if h.guard("restart", All, true) != nil {
		t.Fatal("force did not bypass")
	}
	b = &Blocked{Action: "stop", ActiveRuns: 2, Engine: "thread t (running, 0 queued)"}
	if b.Error() != "stop blocked: 2 active agent runs are still running; the engine service would lose thread t (running, 0 queued)" {
		t.Fatal(b.Error())
	}
}

// fakeEngine answers the engine socket of h with status and workers.
type fakeEngine struct {
	mu      sync.Mutex
	status  string
	workers string
}

func (f *fakeEngine) set(status, workers string) {
	f.mu.Lock()
	f.status, f.workers = status, workers
	f.mu.Unlock()
}

func startEngine(t *testing.T, h *Host) *fakeEngine {
	t.Helper()
	f := &fakeEngine{status: `{"reply":"status","report":{"settled":true,"threads":[]}}`, workers: `{"reply":"workers","workers":[]}`}
	ln, err := net.Listen("unix", protocol.SocketPath(h.ZdxHome))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				var req struct{ Op string }
				_ = json.Unmarshal([]byte(line), &req)
				f.mu.Lock()
				reply := f.status
				if req.Op == "workers" {
					reply = f.workers
				}
				f.mu.Unlock()
				fmt.Fprintln(conn, reply)
			}()
		}
	}()
	return f
}

// The guard asks a running engine service what it would lose: busy threads
// and workers block a restart or stop of that service, not of the others;
// force overrides; a settled service allows it; one that does not answer
// counts as busy.
func TestTheGuardAsksTheEngine(t *testing.T) {
	t.Parallel()
	h, _ := testHost(t)
	writePID(t, h, "engine", os.Getpid())
	if err := h.guard("restart", []Service{Engine}, false); err == nil || !strings.HasPrefix(err.Error(), "restart blocked: the engine service would lose unknown work (status unavailable:") {
		t.Fatal(err)
	}
	f := startEngine(t, h)
	if err := h.guard("restart", []Service{Engine}, false); err != nil {
		t.Fatal(err)
	}
	f.set(`{"reply":"status","report":{"settled":false,"threads":[{"thread_id":"t1","state":"running","queued_inputs":1,"settled":false,"workers":[]},{"thread_id":"t2","state":"idle","queued_inputs":0,"settled":true,"workers":[]}]}}`,
		`{"reply":"workers","workers":[{"thread_id":"w1","status":"running","queue_depth":0},{"thread_id":"w2","status":"completed","queue_depth":0},{"thread_id":"w3","status":"queued","queue_depth":2}]}`)
	err := h.guard("restart", []Service{Engine}, false)
	if err == nil || err.Error() != "restart blocked: the engine service would lose thread t1 (running, 1 queued), worker w1 (running, 0 queued), worker w3 (queued, 2 queued)" {
		t.Fatal(err)
	}
	if err := h.guard("stop", []Service{Engine}, false); err == nil || !strings.HasPrefix(err.Error(), "stop blocked:") {
		t.Fatal(err)
	}
	if h.guard("restart", []Service{Scheduler}, false) != nil || h.guard("restart", []Service{Engine}, true) != nil {
		t.Fatal("blocked a scheduler restart or a forced one")
	}
	f.set(`{"reply":"status","report":{"settled":false,"threads":[]}}`, `{"reply":"error","message":"x"}`)
	if err := h.guard("restart", All, false); err == nil || !strings.HasSuffix(err.Error(), "would lose a worker result not yet delivered") {
		t.Fatal(err)
	}
	f.set(`{"reply":"error","message":"no"}`, "")
	if err := h.guard("restart", All, false); err == nil || !strings.HasSuffix(err.Error(), "would lose unknown work (unexpected status reply)") {
		t.Fatal(err)
	}
}

func TestRestartChecksEveryInstallFirst(t *testing.T) {
	t.Parallel()
	h, l := testHost(t)
	install(t, h, Engine)
	_, err := h.Restart(All, true)
	if err == nil || err.Error() != "bot is not installed — run `zdx service install bot` first" {
		t.Fatal(err)
	}
	if len(l.Calls()) != 0 {
		t.Fatal(l.Calls())
	}
	activeRun(t, h)
	if _, err := h.Restart([]Service{Bot}, false); err == nil || !strings.HasPrefix(err.Error(), "restart blocked") {
		t.Fatal("the guard runs before the install check:", err)
	}
}

// A loaded service is kickstarted and its new PID reported; an unloaded one
// is bootstrapped; a restarted engine is waited for until a new process
// answers, before the next service restarts.
func TestRestartKickstartsOrBootstrapsInOrder(t *testing.T) {
	t.Parallel()
	h, l := testHost(t)
	for _, s := range All {
		install(t, h, s)
	}
	old := liveChild(t)
	writePID(t, h, "scheduler", old)
	writePID(t, h, "engine", old)
	l.loaded[h.serviceTarget(Scheduler)] = true
	l.loaded[h.serviceTarget(Engine)] = true
	newPID := liveChild(t)
	// Settled, so the guard allows it; it also answers for the new process.
	startEngine(t, h)
	l.onKickstart = func(target string) {
		writePID(t, h, strings.TrimPrefix(filepath.Base(target), "dev.zdx."), newPID)
	}
	lines, err := h.Restart(All, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		fmt.Sprintf("Restarted engine (PID %d → %d)", old, newPID),
		fmt.Sprintf("Restarted scheduler (PID %d → %d)", old, newPID),
		"Started bot",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatal(lines)
	}
	calls := strings.Join(l.Calls(), "\n")
	wantCalls := "kickstart -k gui/501/dev.zdx.engine\nkickstart -k gui/501/dev.zdx.scheduler\nbootstrap gui/501 " + h.PlistPath(Bot)
	if calls != wantCalls {
		t.Fatal(calls)
	}
}

func TestARestartedEngineThatDoesNotAnswerIsReported(t *testing.T) {
	t.Parallel()
	h, l := testHost(t)
	h.Timing.EngineReady = 300 * time.Millisecond
	install(t, h, Engine)
	l.loaded[h.serviceTarget(Engine)] = true
	lines, err := h.Restart([]Service{Engine}, false)
	if err != nil || len(lines) != 1 || lines[0] != "Started engine; it did not answer on its socket within 0s" {
		t.Fatal(lines, err)
	}
}

func preflightProgram(t *testing.T, path, report string) {
	t.Helper()
	exe(t, path, `[ "$1" = gateway ] && [ "$2" = preflight ] && [ "$3" = --root ] && [ "$5" = --json ] || exit 3
echo '`+report+`'`)
}

// An outdated definition is installed again with the default program and
// the installed root, not kickstarted; another ZDX_HOME refuses.
func TestRestartReinstallsAnOutdatedDefinition(t *testing.T) {
	t.Parallel()
	h, l := testHost(t)
	root := t.TempDir()
	root, _ = filepath.EvalSymlinks(root)
	current := h.RenderPlist(Bot, h.DefaultGoProgram(), root)
	legacy := strings.Replace(current, "'gateway' '--root'", "'--root'", 1)
	legacy = strings.Replace(legacy, "zdx-go'", "zdx-gateway'", 1)
	write(t, h.PlistPath(Bot), legacy)
	preflightProgram(t, h.DefaultGoProgram(), `{"service":"bot","ready":true,"problems":[],"warnings":[]}`)
	l.loaded[h.serviceTarget(Bot)] = true

	lines, err := h.Restart([]Service{Bot}, false)
	if err != nil || len(lines) != 1 || lines[0] != "Restarted bot with its updated service definition" {
		t.Fatal(lines, err)
	}
	if b, _ := os.ReadFile(h.PlistPath(Bot)); string(b) != current {
		t.Fatal(string(b))
	}
	if got := strings.Join(l.Calls(), "\n"); got != "bootout gui/501/dev.zdx.bot\nbootstrap gui/501 "+h.PlistPath(Bot) {
		t.Fatal(got)
	}

	other := strings.Replace(legacy, "<string>"+h.ZdxHome+"</string>", "<string>/elsewhere/.zdx</string>", 1)
	write(t, h.PlistPath(Bot), other)
	if _, err := h.Restart([]Service{Bot}, false); err == nil || err.Error() != "bot runs with ZDX_HOME /elsewhere/.zdx, not "+h.ZdxHome+"; restart it from that home" {
		t.Fatal(err)
	}
}

func TestInstallWritesThePlistAndBootstraps(t *testing.T) {
	t.Parallel()
	h, l := testHost(t)
	root := t.TempDir()
	program := filepath.Join(h.Home, "bin", "zdx")
	write(t, program, "")
	msg, err := h.Install(Scheduler, program, root)
	if err != nil || msg != "Installed and started scheduler ("+h.PlistPath(Scheduler)+")" {
		t.Fatal(msg, err)
	}
	resolved, _ := filepath.EvalSymlinks(root)
	if b, _ := os.ReadFile(h.PlistPath(Scheduler)); string(b) != h.RenderPlist(Scheduler, program, resolved) {
		t.Fatal(string(b))
	}
	if !isFile(h.PlistPath(Scheduler)) || !dirExists(h.logsDir()) {
		t.Fatal("no plist or log dir")
	}
	// Installing again boots the loaded job out first.
	if _, err := h.Install(Scheduler, program, root); err != nil {
		t.Fatal(err)
	}
	want := "bootstrap gui/501 " + h.PlistPath(Scheduler) + "\nbootout gui/501/dev.zdx.scheduler\nbootstrap gui/501 " + h.PlistPath(Scheduler)
	if got := strings.Join(l.Calls(), "\n"); got != want {
		t.Fatal(got)
	}

	_ = os.Remove(h.PlistPath(Scheduler))
	writePID(t, h, "scheduler", os.Getpid())
	if _, err := h.Install(Scheduler, program, root); err == nil || !strings.Contains(err.Error(), "already running (PID") || !strings.Contains(err.Error(), "outside launchd") {
		t.Fatal(err)
	}
	if _, err := h.Install(Engine, program, filepath.Join(root, "missing")); err == nil || !strings.HasPrefix(err.Error(), "resolve root ") {
		t.Fatal(err)
	}
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// The bot program must pass its read-only preflight before its plist is
// written; every refusal leaves launchd and the plist alone.
func TestInstallBotNeedsAReadyPreflight(t *testing.T) {
	t.Parallel()
	h, l := testHost(t)
	root := t.TempDir()
	program := filepath.Join(h.Home, "zdx-go-stub")
	cases := map[string]string{
		`echo '{"service":"bot","ready":false,"problems":["missing feature"],"warnings":[]}'`: "is not ready to run the bot service; nothing was changed:\n- missing feature",
		`echo '{"ready":false}'`:   "nothing was changed:\n- no reason given",
		"exit 2":                   "preflight failed (exit status: 2); the bot service was not changed",
		"echo hello":               "preflight printed no valid report",
		`echo '{"service":"bot"}'`: "preflight printed no valid report",
		`[ "${ZDX_BIN##*/}" = zdx ] && [ "${PATH%%:*}" = "$HOME/.cargo/bin" ] || exit 3; echo '{"service":"scheduler","ready":true}'`: `reports service Some("scheduler"), not bot`,
	}
	for script, want := range cases {
		exe(t, program, "HOME="+h.Home+"\n"+script)
		_, err := h.Install(Bot, program, root)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", script, err)
		}
	}
	h.Timing.Preflight = 200 * time.Millisecond
	exe(t, program, "exec sleep 5")
	if _, err := h.Install(Bot, program, root); err == nil || !strings.Contains(err.Error(), "preflight did not finish in 0s") {
		t.Fatal(err)
	}
	if isFile(h.PlistPath(Bot)) || len(l.Calls()) != 0 {
		t.Fatal("a refused install changed something", l.Calls())
	}
	var warn strings.Builder
	h.Warn = &warn
	h.Timing.Preflight = 5 * time.Second
	exe(t, program, `echo '{"service":"bot","ready":true,"warnings":["slow disk"]}'`)
	if _, err := h.Install(Bot, program, root); err != nil || !strings.Contains(warn.String(), "slow disk") {
		t.Fatal(err, warn.String())
	}
}

func TestStartStopUninstall(t *testing.T) {
	t.Parallel()
	h, l := testHost(t)
	if _, err := h.Start(Bot); err == nil || !strings.Contains(err.Error(), "run `zdx service install bot` first") {
		t.Fatal(err)
	}
	if msg, _ := h.Uninstall(Bot); msg != "bot is not installed" {
		t.Fatal(msg)
	}
	install(t, h, Scheduler)
	if msg, err := h.Start(Scheduler); err != nil || msg != "Started scheduler" {
		t.Fatal(msg, err)
	}
	if msg, _ := h.Start(Scheduler); msg != "Started scheduler" {
		t.Fatal("a loaded job is kickstarted:", msg)
	}
	writePID(t, h, "scheduler", os.Getpid())
	if msg, _ := h.Start(Scheduler); msg != fmt.Sprintf("scheduler is already running (PID %d)", os.Getpid()) {
		t.Fatal(msg)
	}
	activeRun(t, h)
	if _, err := h.Stop(Scheduler, false); err == nil || !strings.HasPrefix(err.Error(), "stop blocked:") {
		t.Fatal(err)
	}
	if msg, err := h.Stop(Scheduler, true); err != nil || msg != "Stopped scheduler" {
		t.Fatal(msg, err)
	}
	if msg, err := h.Uninstall(Scheduler); err != nil || msg != "Uninstalled scheduler" || isFile(h.PlistPath(Scheduler)) {
		t.Fatal(msg, err)
	}
	want := "bootstrap gui/501 " + h.PlistPath(Scheduler) + "\nkickstart gui/501/dev.zdx.scheduler\nbootout gui/501/dev.zdx.scheduler\nbootout gui/501/dev.zdx.scheduler"
	if got := strings.Join(l.Calls(), "\n"); got != want {
		t.Fatal(got)
	}
	l.fail["bootout"] = errors.New("launchctl bootout gui/501/dev.zdx.engine failed: boom")
	install(t, h, Engine)
	if _, err := h.Stop(Engine, true); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatal(err)
	}
}

func supervisedBot(t *testing.T, h *Host) {
	t.Helper()
	writePID(t, h, "bot", os.Getpid())
	write(t, h.runPath("bot.supervised"), strconv.Itoa(os.Getpid()))
}

func ptr(s string) *string { return &s }

func TestQueueNeedsASupervisedBotAndMerges(t *testing.T) {
	t.Parallel()
	h, _ := testHost(t)
	if _, err := h.Queue(All, nil); err == nil || !strings.Contains(err.Error(), "bot service is not running under a supervisor") {
		t.Fatal(err)
	}
	if isFile(h.queuePath()) {
		t.Fatal("a refused queue wrote a request")
	}
	supervisedBot(t, h)
	first, err := h.Queue([]Service{Scheduler}, ptr("telegram--100-topic-1"))
	if err != nil || first.AlreadyPending || names(first.Request.Services) != "scheduler" {
		t.Fatal(first, err)
	}
	second, err := h.Queue([]Service{Bot}, nil)
	if err != nil || !second.AlreadyPending || names(second.Request.Services) != "bot, scheduler" || *second.Request.ThreadID != "telegram--100-topic-1" {
		t.Fatal(second, err)
	}
	if time.Time(second.Request.RequestedAt).Before(time.Time(first.Request.RequestedAt)) {
		t.Fatal("requested_at moved back")
	}
	got, err := h.ReadQueue()
	if err != nil || names(got.Services) != "bot, scheduler" {
		t.Fatal(got, err)
	}
	// The scheduler is not running, so the request is still owed.
	if h.fulfilled(got) || h.PendingRestart() == nil {
		t.Fatal("fulfilled")
	}
	b, _ := os.ReadFile(h.queuePath())
	want := fmt.Sprintf("{\n  \"services\": [\n    \"bot\",\n    \"scheduler\"\n  ],\n  \"requested_at\": %q,\n  \"thread_id\": \"telegram--100-topic-1\"\n}", second.Request.RequestedAt.String())
	if string(b) != want {
		t.Fatal(string(b))
	}
	h.ClearQueue()
	if q, _ := h.ReadQueue(); q != nil {
		t.Fatal(q)
	}
}

func TestAQueuedRestartIsFulfilledByANewerProcess(t *testing.T) {
	t.Parallel()
	h, _ := testHost(t)
	q := &QueuedRestart{Services: []Service{Bot}, RequestedAt: Timestamp(time.Now().Add(-time.Hour))}
	if h.fulfilled(q) {
		t.Fatal("fulfilled without a process")
	}
	writePID(t, h, "bot", os.Getpid())
	if !h.fulfilled(q) {
		t.Fatal("not fulfilled by a newer process")
	}
}

func TestTimestampsAreWrittenAsChronoWritesThem(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.FixedZone("x", -3*3600))
	for ns, want := range map[int]string{0: "2026-11-27T15:00:00Z", 5e8: "2026-11-27T15:00:00.500Z", 123456000: "2026-11-27T15:00:00.123456Z", 1: "2026-11-27T15:00:00.000000001Z"} {
		if got := Timestamp(base.Add(time.Duration(ns))).String(); got != want {
			t.Fatalf("%d: %s", ns, got)
		}
	}
	var ts Timestamp
	if err := json.Unmarshal([]byte(`"2026-11-27T12:00:00.5-03:00"`), &ts); err != nil || ts.String() != "2026-11-27T15:00:00.500Z" {
		t.Fatal(err, ts)
	}
}

func writeQueue(t *testing.T, h *Host, services string, thread *string) {
	t.Helper()
	// Later than any PID file written here, so the request is unfulfilled.
	at := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	th := "null"
	if thread != nil {
		th = strconv.Quote(*thread)
	}
	write(t, h.queuePath(), fmt.Sprintf(`{"services":%s,"requested_at":%q,"thread_id":%s}`, services, at, th))
}

// The queued-restart step: nothing pending, waiting behind an agent run,
// the bot target reported as RestartBot (never restarted here), an
// outdated bot kept running, dropped without a supervisor, a failed peer
// restart, an unreadable request, and a done peer restart.
func TestRunQueuedOutcomes(t *testing.T) {
	t.Parallel()
	h, l := testHost(t)
	if r := h.RunQueued(); r.Status != QueuedNone {
		t.Fatal(r)
	}
	supervisedBot(t, h)
	writeQueue(t, h, `["bot"]`, ptr("telegram--100-topic-7"))
	activeRun(t, h)
	if r := h.RunQueued(); r.Status != QueuedWaiting || r.RestartBot || !isFile(h.queuePath()) {
		t.Fatal(r)
	}
	os.RemoveAll(h.runPath("agents"))

	r := h.RunQueued()
	if r.Status != QueuedDone || !r.RestartBot || *r.ThreadID != "telegram--100-topic-7" || !strings.Contains(*r.Message, "exiting bot") || isFile(h.queuePath()) {
		t.Fatal(r)
	}

	write(t, h.PlistPath(Bot), "<plist><dict><key>ProgramArguments</key><array><string>/bin/zsh</string><string>-c</string>"+
		"<string>exec '/x/.local/bin/zdx-gateway' '--root' '/r' 'bot'</string></array>"+
		"<key>WorkingDirectory</key><string>/r</string></dict></plist>")
	writeQueue(t, h, `["bot"]`, nil)
	if r := h.RunQueued(); r.Status != QueuedDone || r.RestartBot || !strings.Contains(*r.Message, "zdx service restart bot") || isFile(h.queuePath()) {
		t.Fatal(r)
	}
	os.Remove(h.PlistPath(Bot))

	os.Remove(h.runPath("bot.supervised"))
	writeQueue(t, h, `["bot"]`, nil)
	if r := h.RunQueued(); r.Status != QueuedDropped || r.RestartBot || !strings.Contains(*r.Message, "no active supervisor") || isFile(h.queuePath()) {
		t.Fatal(r)
	}

	writeQueue(t, h, `["scheduler"]`, nil)
	if r := h.RunQueued(); r.Status != QueuedFailed || r.RestartBot || !strings.Contains(*r.Message, "not installed") || isFile(h.queuePath()) {
		t.Fatal(r)
	}

	write(t, h.queuePath(), "not json")
	if r := h.RunQueued(); r.Status != QueuedDropped || isFile(h.queuePath()) {
		t.Fatal(r)
	}

	// `all` without an installed engine restarts the scheduler only.
	install(t, h, Scheduler)
	writeQueue(t, h, `["scheduler","engine"]`, nil)
	r = h.RunQueued()
	if r.Status != QueuedDone || r.RestartBot || len(r.Restarted) != 1 || *r.Message != "🔄 Started scheduler.\n✅ Queued restart done: no agent run was active." {
		t.Fatal(r, *r.Message)
	}
	if got := strings.Join(l.Calls(), "\n"); got != "bootstrap gui/501 "+h.PlistPath(Scheduler) {
		t.Fatal(got)
	}
	b, _ := EncodeJSON(quiet(QueuedNone), false)
	if string(b) != `{"status":"none","restart_bot":false,"restarted":[],"thread_id":null,"message":null}` {
		t.Fatal(string(b))
	}
}

func TestStatusJSONAndText(t *testing.T) {
	t.Parallel()
	h, _ := testHost(t)
	now := time.Now()
	h.Now = func() time.Time { return now }
	install(t, h, Bot)
	writePID(t, h, "bot", os.Getpid())
	started := now.Add(-90 * time.Second)
	if err := os.Chtimes(h.runPath("bot.pid"), started, started); err != nil {
		t.Fatal(err)
	}
	writePID(t, h, "engine", deadPID(t))
	var out strings.Builder
	if err := h.WriteStatus(&out, true); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`{
  "queued_restart": null,
  "services": [
    {
      "installed": true,
      "label": "dev.zdx.bot",
      "pid": %d,
      "service": "bot",
      "status": "running",
      "uptime_secs": 90
    },
    {
      "installed": false,
      "label": "dev.zdx.scheduler",
      "pid": null,
      "service": "scheduler",
      "status": "stopped",
      "uptime_secs": null
    },
    {
      "installed": false,
      "label": "dev.zdx.engine",
      "pid": null,
      "service": "engine",
      "status": "stopped",
      "uptime_secs": null
    }
  ]
}
`, os.Getpid())
	if out.String() != want {
		t.Fatal(out.String())
	}
	if isFile(h.runPath("engine.pid")) {
		t.Fatal("status kept a stale PID file")
	}

	write(t, h.runPath("bot.supervised"), strconv.Itoa(os.Getpid()))
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	write(t, h.queuePath(), `{"services":["bot","scheduler"],"requested_at":"2030-01-02T03:04:05Z","thread_id":"t<1>"}`)
	out.Reset()
	_ = h.WriteStatus(&out, true)
	if !strings.HasPrefix(out.String(), "{\n  \"queued_restart\": {\n    \"requested_at\": \"2030-01-02T03:04:05Z\",\n    \"services\": [\n      \"bot\",\n      \"scheduler\"\n    ],\n    \"thread_id\": \"t<1>\"\n  },") {
		t.Fatal(out.String())
	}
	out.Reset()
	_ = h.WriteStatus(&out, false)
	wantText := fmt.Sprintf("Services\n  bot       running · PID %d · up 1m  [launchd]\n  scheduler stopped  [not installed]\n  engine    stopped  [not installed]\nQueued restart: bot, scheduler · requested %s · waits for agent runs to finish\n",
		os.Getpid(), at.Local().Format("2006-01-02 15:04:05"))
	if out.String() != wantText {
		t.Fatal(out.String())
	}
}

func TestLogsTail(t *testing.T) {
	t.Parallel()
	h, _ := testHost(t)
	write(t, h.LogPath(Bot, true), "a\r\nb\nc\n")
	var out strings.Builder
	if err := h.WriteLogs(&out, []Service{Bot, Engine}, 2, true); err != nil {
		t.Fatal(err)
	}
	want := "── " + h.LogPath(Bot, true) + " ──\nb\nc\n── " + h.LogPath(Engine, true) + " ──\n(no log yet)\n"
	if out.String() != want {
		t.Fatal(out.String())
	}
	write(t, h.LogPath(Bot, false), "\xff")
	if err := h.WriteLogs(&out, []Service{Bot}, 2, false); err == nil || !strings.Contains(err.Error(), "valid UTF-8") {
		t.Fatal(err)
	}
}

// Inputs Rust rejects are rejected here too, where accepting them would
// change what happens: keys match exactly and once, required fields are
// present, PIDs parse as Rust's u32, and text must be UTF-8.
func TestInputsAreReadAsRustReadsThem(t *testing.T) {
	t.Parallel()
	h, l := testHost(t)
	for _, q := range []string{
		`{"SERVICES":["scheduler"],"requested_at":"2030-01-01T00:00:00Z"}`,
		`{"services":["scheduler"],"services":["bot"],"requested_at":"2030-01-01T00:00:00Z"}`,
		`{"services":null,"requested_at":"2030-01-01T00:00:00Z"}`,
		`{"services":["monitor"],"requested_at":"2030-01-01T00:00:00Z"}`,
		"{\"services\":[\"scheduler\"],\"requested_at\":\"2030-01-01T00:00:00Z\",\"thread_id\":\"\xff\"}",
	} {
		write(t, h.queuePath(), q)
		if r := h.RunQueued(); r.Status != QueuedDropped || isFile(h.queuePath()) {
			t.Fatalf("%s: %+v", q, r)
		}
	}

	writePID(t, h, "bot", os.Getpid())
	write(t, h.runPath("bot.pid"), "+"+strconv.Itoa(os.Getpid())+"\n")
	if h.Running("bot") == nil {
		t.Fatal("a +PID is a PID")
	}
	write(t, h.runPath("bot.supervised"), "\xff")
	if h.Supervised("bot") || !isFile(h.runPath("bot.supervised")) {
		t.Fatal("a marker Rust cannot read was used or removed")
	}
	bad := h.runPath("agents/bad.json")
	write(t, bad, "\xff")
	if len(h.ActiveRuns()) != 0 || !isFile(bad) {
		t.Fatal("a non-UTF-8 run marker was counted or removed")
	}
	for _, m := range []string{
		`{"PID":1,"started_at":"x"}`,
		`{"pid":1,"pid":2,"started_at":"x"}`,
		`{"pid":1,"started_at":null}`,
	} {
		if _, ok := parseMarker([]byte(m)); ok {
			t.Fatalf("parsed %s", m)
		}
	}

	install(t, h, Scheduler)
	b, _ := os.ReadFile(h.PlistPath(Scheduler))
	write(t, h.PlistPath(Scheduler), string(b)+"<!-- \xff -->")
	l.loaded[h.serviceTarget(Scheduler)] = true
	if _, err := h.Restart([]Service{Scheduler}, true); err == nil || !strings.Contains(err.Error(), "valid UTF-8") || len(l.Calls()) != 0 {
		t.Fatal(err, l.Calls())
	}

	for report, want := range map[string]string{
		`{"READY":true}`:                     "missing field `ready`",
		`{"ready":true,"ready":false}`:       "duplicate field `ready`",
		`{"ready":true,"problems":null}`:     "field `problems`: null",
		`{"ready":true} {"ready":true}`:      "trailing characters",
		`{"ready":true,"service":"bot"}`:     "",
		`{"ready":false,"other":1,"x":null}`: "",
	} {
		_, err := parsePreflight([]byte(report))
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Fatalf("%s: %v", report, err)
		}
	}
}

// A status reply Rust could not decode is not trusted as settled, before a
// restart or as a restarted engine's readiness.
func TestAMalformedEngineStatusIsBusy(t *testing.T) {
	t.Parallel()
	h, l := testHost(t)
	writePID(t, h, "engine", os.Getpid())
	f := startEngine(t, h)
	for _, status := range []string{
		`{"reply":"status","report":{"settled":true}}`,
		`{"reply":"status","report":{"settled":true,"threads":null}}`,
		`{"reply":"status","report":{"settled":true,"threads":[{"thread_id":"t","state":"lost","queued_inputs":0,"settled":true,"workers":[]}]}}`,
		`{"reply":"status","report":{"Settled":true,"threads":[]}}`,
	} {
		f.set(status, `{"reply":"workers","workers":[]}`)
		if err := h.guard("restart", []Service{Engine}, false); err == nil || !strings.Contains(err.Error(), "status unavailable") {
			t.Fatalf("%s: %v", status, err)
		}
	}
	f.set(`{"reply":"status","report":{"settled":true,"threads":[{"thread_id":"t","state":"idle","queued_inputs":0,"settled":true,"workers":[]}]}}`, "")
	if err := h.guard("restart", []Service{Engine}, false); err != nil {
		t.Fatal(err)
	}
	f.set(`{"reply":"status","report":{"settled":true}}`, "")
	if h.waitForEngine(0, false, 200*time.Millisecond) {
		t.Fatal("a malformed status counted as ready")
	}
	if len(l.Calls()) != 0 {
		t.Fatal(l.Calls())
	}
}

func TestPathsCompareAsRustPaths(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"/a/b", "/a/b/", true}, {"/a//b", "/a/b", true}, {"/a/./b", "/a/b", true},
		{"/a/x/../b", "/a/b", false}, {"a/b", "/a/b", false}, {"/a/b", "/a/c", false},
	} {
		if samePath(c.a, c.b) != c.same {
			t.Fatalf("%q %q", c.a, c.b)
		}
	}
}

func TestAnEmptyZdxHomeIsAHome(t *testing.T) {
	t.Setenv("ZDX_HOME", "")
	if h := FromEnv(); h.ZdxHome != "" || h.runPath("x") != "run/x" {
		t.Fatal(h.ZdxHome)
	}
}

// A bare program name is looked up on the PATH the service gets, as
// launchd will run it, not on the caller's PATH.
func TestPreflightOfABareNameUsesTheServicePath(t *testing.T) {
	h, _ := testHost(t)
	cwd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	exe(t, filepath.Join(dir, "zdx-go-x"), `echo '{"ready":false,"problems":["the caller copy ran"]}'`)
	exe(t, filepath.Join(h.Home, ".local", "bin", "zdx-go-x"), `echo '{"ready":true}'`)
	if _, err := h.preflight("zdx-go-x", dir); err != nil {
		t.Fatal(err)
	}
}
