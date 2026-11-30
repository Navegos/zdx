package source_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/monitor/internal/fakesvc"
	"github.com/tallesborges/zdx/apps/monitor/internal/sandbox"
	"github.com/tallesborges/zdx/apps/monitor/internal/source"
	"github.com/tallesborges/zdx/apps/monitor/internal/wire"
	"github.com/tallesborges/zdx/apps/shared/socket"
)

func TestMain(m *testing.M) { os.Exit(sandbox.Main(m.Run)) }

func tempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// fakeZdx writes a script that records its argv, stdin, and ZDX_HOME, then
// prints out (or fails with code and stderr).
func fakeZdx(t *testing.T, out string, code int) (bin, record string) {
	t.Helper()
	dir := tempDir(t, "z")
	record = filepath.Join(dir, "record")
	script := fmt.Sprintf(`#!/bin/sh
{ echo "args: $*"; echo "home: $ZDX_HOME"; echo "stdin: $(cat)"; } > %q
cat <<'EOF'
%s
EOF
if [ %d -ne 0 ]; then echo "Error: something failed" >&2; exit %d; fi
`, record, out, code, code)
	bin = filepath.Join(dir, "zdx")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, record
}

func readRecord(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Services reads the service state in process, as `zdx service status
// --json --observe`: no zdx child, and a stale PID file stays in place.
func TestServicesReadsTheStateWithoutZdx(t *testing.T) {
	home := tempDir(t, "h")
	run := filepath.Join(home, "run")
	if err := os.MkdirAll(run, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, "bot.pid"), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, "engine.pid"), []byte("999999"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := source.New(source.Config{Root: home, Home: home}).Services(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Services) != 3 || got.Services[0].Service != "bot" || got.Services[0].Status != "running" ||
		*got.Services[0].PID != uint32(os.Getpid()) || got.Services[2].Status != "stopped" || string(got.QueuedRestart) != "null" {
		t.Fatalf("got %+v", got)
	}
	if _, err := os.Stat(filepath.Join(run, "engine.pid")); err != nil {
		t.Fatal("the stale PID file was removed")
	}
}

func TestJobsDecodesTheSchedulerView(t *testing.T) {
	home := tempDir(t, "h")
	bin, record := fakeZdx(t, `{"scheduler":{"status":"unavailable","reason":"scheduler is not running"},"jobs":[{"name":"daily-report","path":"/j/daily-report.md","schedule":{"kind":"recurring","cron":"0 8 * * *"},"grace_secs":600,"status":"scheduled","next_run_at":"2026-11-14T11:00:00Z","last_run":null,"declared_root":null,"declared_model":"m","subagent":null,"timeout_secs":null,"max_retries":0,"settings":null,"error":"scheduler settings unavailable"}],"error":null}`, 0)
	got, err := source.New(source.Config{Root: home, Home: home, Zdx: bin}).Jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Scheduler.Status != "unavailable" || len(got.Jobs) != 1 || *got.Jobs[0].Schedule.Cron != "0 8 * * *" {
		t.Fatalf("got %+v", got)
	}
	if !strings.Contains(readRecord(t, record), "args: jobs list --scheduler --json --observe\n") {
		t.Fatal("wrong command")
	}
}

func TestCLIFailureCarriesItsMessage(t *testing.T) {
	home := tempDir(t, "h")
	bin, _ := fakeZdx(t, ``, 3)
	_, err := source.New(source.Config{Root: home, Home: home, Zdx: bin}).Jobs(context.Background())
	if err == nil || !strings.Contains(err.Error(), "something failed") {
		t.Fatalf("got %v", err)
	}
}

func TestMissingBinaryIsAnError(t *testing.T) {
	home := tempDir(t, "h")
	_, err := source.New(source.Config{Root: home, Home: home}).Jobs(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no zdx binary") {
		t.Fatalf("got %v", err)
	}
}

func TestViewsUseTheSocket(t *testing.T) {
	home := tempDir(t, "h")
	svc := fakesvc.Start(t, home, wire.CapMonitorViews)
	svc.HandleBody(wire.ViewActiveAgents, []any{map[string]any{"pid": 7, "uptime": "3m", "run": map[string]any{"state": "tool", "label": "bash: ls"}}})
	bin, record := fakeZdx(t, `{}`, 0)
	agents, origin, err := source.New(source.Config{Root: home, Home: home, Zdx: bin}).ActiveAgents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if origin != source.OriginSocket || len(agents) != 1 || agents[0].Run.Label != "bash: ls" {
		t.Fatalf("got %v %+v", origin, agents)
	}
	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the CLI must not run while the socket answers")
	}
}

const localThreads = `{"reply":"view","body":{"threads":[{"id":"t-1","title":"One","root_path":null,"project":null,"age":"2m","telegram_link":null,"workers":null,"is_worker":false,"run":null}]}}`

// With nothing listening on the socket, a view is read locally at once:
// `zdx --root ROOT views --local` with the request on stdin.
func TestAStoppedServiceReadsViewsLocally(t *testing.T) {
	home, root := tempDir(t, "h"), tempDir(t, "r")
	// "At once": the view goes local without waiting for a status probe.
	// Timed without a zdx binary, so the local read fails before it starts
	// a process: a loaded machine can take seconds to start one.
	started := time.Now()
	_, origin, err := source.New(source.Config{Root: root, Home: home}).Threads(context.Background(), "workers")
	if d := time.Since(started); d >= wire.ProbeTimeout {
		t.Fatalf("going local took %v, a status probe is %v", d, wire.ProbeTimeout)
	}
	if origin != source.OriginLocal || err == nil || !strings.Contains(err.Error(), "no zdx binary") {
		t.Fatalf("without a zdx binary: %v %v", origin, err)
	}

	bin, record := fakeZdx(t, localThreads, 0)
	list, origin, err := source.New(source.Config{Root: root, Home: home, Zdx: bin}).Threads(context.Background(), "workers")
	if err != nil {
		t.Fatal(err)
	}
	if origin != source.OriginLocal || len(list.Threads) != 1 || list.Threads[0].Title != "One" {
		t.Fatalf("got %v %+v", origin, list)
	}
	rec := readRecord(t, record)
	for _, want := range []string{"args: --root " + root + " views --local --file -", `"op":"threads_list"`, `"kind":"workers"`, "home: " + home} {
		if !strings.Contains(rec, want) {
			t.Fatalf("record %q lacks %q", rec, want)
		}
	}
}

// stalledSocket listens on the home's socket path, accepts, and never
// answers, as a hung engine does.
func stalledSocket(t *testing.T, home string) {
	t.Helper()
	path := source.SocketPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
		for _, c := range conns {
			c.Close()
		}
	})
}

// A socket that accepts and stays silent costs one status probe, not the
// 30 s reply budget: the view is read locally, and while the socket stays
// down later views skip it.
func TestAStalledSocketReadsViewsLocallyAfterOneProbe(t *testing.T) {
	home := tempDir(t, "h")
	stalledSocket(t, home)
	// Timed without a zdx binary, so the local read fails before it starts
	// a process: a loaded machine can take seconds to start one.
	s := source.New(source.Config{Root: home, Home: home})
	local := func(what string, bound time.Duration) {
		t.Helper()
		started := time.Now()
		_, origin, err := s.Threads(context.Background(), "all")
		if d := time.Since(started); d > bound {
			t.Fatalf("%s took %v", what, d)
		}
		if origin != source.OriginLocal || err == nil || !strings.Contains(err.Error(), "no zdx binary") {
			t.Fatalf("%s: %v %v", what, origin, err)
		}
	}
	local("the first view", wire.ProbeTimeout+3*time.Second)
	local("a view while the socket is known down", time.Second)

	bin, _ := fakeZdx(t, localThreads, 0)
	if _, origin, err := source.New(source.Config{Root: home, Home: home, Zdx: bin}).Threads(context.Background(), "all"); err != nil || origin != source.OriginLocal {
		t.Fatalf("got %v %v", origin, err)
	}
	if _, err := s.Status(context.Background()); !errors.Is(err, socket.ErrNoAnswer) {
		t.Fatalf("status: %v", err)
	}
}

// A refusal the service answered with is the answer: never retried locally.
func TestAServiceRefusalIsNotReadLocally(t *testing.T) {
	home := tempDir(t, "h")
	svc := fakesvc.Start(t, home, wire.CapThreadViews)
	svc.Handle(wire.ViewThreadView, func(map[string]any) any {
		return map[string]any{"reply": "error", "code": "not_found", "message": "Thread not found"}
	})
	bin, record := fakeZdx(t, `{}`, 0)
	_, origin, err := source.New(source.Config{Root: home, Home: home, Zdx: bin}).Thread(context.Background(), "nope", nil)
	var se *wire.ServiceError
	if !errors.As(err, &se) || se.Code != "not_found" || origin != source.OriginSocket {
		t.Fatalf("got %v %v", origin, err)
	}
	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refusal must not run a local read")
	}
}

// A service that lacks the view's capability (an older build) is read
// locally; nothing else is sent to it.
func TestAServiceWithoutTheViewReadsItLocally(t *testing.T) {
	home := tempDir(t, "h")
	svc := fakesvc.Start(t, home, wire.CapThreadViews)
	bin, record := fakeZdx(t, `{"reply":"view","body":[]}`, 0)
	_, origin, err := source.New(source.Config{Root: home, Home: home, Zdx: bin}).ActiveAgents(context.Background())
	if err != nil || origin != source.OriginLocal {
		t.Fatalf("got %v %v", origin, err)
	}
	if ops := svc.Ops(); len(ops) != 1 || ops[0] != "status" {
		t.Fatalf("ops %v", ops)
	}
	if !strings.Contains(readRecord(t, record), "views --local") {
		t.Fatal("no local read")
	}
}

// A service that has the thread views but not `thread_context` (built
// before it) answers that one view locally and stays in use for the rest:
// one missing view does not mark the socket down.
func TestAMissingViewDoesNotTakeTheSocketDown(t *testing.T) {
	home := tempDir(t, "h")
	svc := fakesvc.Start(t, home, wire.CapThreadViews)
	svc.HandleBody(wire.ViewThreadsList, map[string]any{"threads": []any{}})
	bin, record := fakeZdx(t, `{"reply":"view","body":{"source_id":"t1","context":{"input_tokens":1200,"model":null,"provider":null,"context_limit":null,"percent_used":null,"recorded_at":"2026-01-02T00:00:00Z","basis":"last_recorded_request_input"},"config_error":null}}`, 0)
	s := source.New(source.Config{Root: home, Home: home, Zdx: bin})
	got, origin, err := s.ThreadContext(context.Background(), "t1")
	if err != nil || origin != source.OriginLocal || got.Context == nil || got.Context.InputTokens != 1200 || got.Context.ContextLimit != nil {
		t.Fatalf("got %+v %v %v", got, origin, err)
	}
	if rec := readRecord(t, record); !strings.Contains(rec, "views --local") || !strings.Contains(rec, `"op":"thread_context"`) {
		t.Fatalf("record %q", rec)
	}
	if _, origin, err := s.Threads(context.Background(), "all"); err != nil || origin != source.OriginSocket {
		t.Fatalf("threads: %v %v", origin, err)
	}
}

func TestLogTailReadsNewestRollingFileOnly(t *testing.T) {
	home := tempDir(t, "h")
	dir := source.LogDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("zdx.log.2026-11-13", "old\n")
	write("zdx.log.2026-11-14", "a\nb\nc\nd\n")
	write("automations-daemon.log", "other\n")
	tail, err := source.ReadLog(home, 0, 3, source.LogStamp{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(tail.Files, ",") != "zdx.log.2026-11-14,zdx.log.2026-11-13" {
		t.Fatalf("files %v", tail.Files)
	}
	if strings.Join(tail.Lines, ",") != "b,c,d" || !tail.Truncated {
		t.Fatalf("lines %v truncated %v", tail.Lines, tail.Truncated)
	}
	again, err := source.ReadLog(home, 0, 3, tail.Stamp)
	if err != nil || !again.Unchanged || again.Lines != nil {
		t.Fatalf("an unchanged file must not be read again: %+v %v", again, err)
	}
	older, err := source.ReadLog(home, 1, 3, tail.Stamp)
	if err != nil || older.File != "zdx.log.2026-11-13" || strings.Join(older.Lines, ",") != "old" {
		t.Fatalf("older %+v %v", older, err)
	}
	// An append changes the stamp.
	time.Sleep(10 * time.Millisecond)
	write("zdx.log.2026-11-14", "a\nb\nc\nd\ne\n")
	grown, _ := source.ReadLog(home, 0, 3, tail.Stamp)
	if grown.Unchanged || strings.Join(grown.Lines, ",") != "c,d,e" {
		t.Fatalf("grown %+v", grown)
	}
}

func TestNoLogDirectoryIsEmptyNotAnError(t *testing.T) {
	tail, err := source.ReadLog(tempDir(t, "h"), 0, 10, source.LogStamp{})
	if err != nil || tail.File != "" || len(tail.Files) != 0 {
		t.Fatalf("got %+v %v", tail, err)
	}
}

// Cancelling a CLI call kills the binary's children too, not only the
// binary (a wrapper script that waits on a child).
func TestCancelKillsTheWholeProcessGroup(t *testing.T) {
	home := tempDir(t, "h")
	dir := tempDir(t, "z")
	pidFile := filepath.Join(dir, "child.pid")
	script := fmt.Sprintf("#!/bin/sh\nsleep 60 &\necho $! > %q\nwait\n", pidFile)
	bin := filepath.Join(dir, "zdx")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := source.New(source.Config{Root: home, Home: home, Zdx: bin}).Jobs(ctx)
		done <- err
	}()
	var pid int
	for deadline := time.Now().Add(5 * time.Second); pid == 0; {
		if b, err := os.ReadFile(pidFile); err == nil {
			fmt.Sscan(string(b), &pid)
		}
		if time.Now().After(deadline) {
			t.Fatal("the fake binary never started its child")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled call must fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not end the call")
	}
	for deadline := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d outlived the cancelled call", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const pickerReply = `{"reply":"catalog","body":{"models":[{"id":"p:a","name":"p:a","specs":{}}],"modes":[]}}`

// While the socket does not answer, the model picker is built here with
// `zdx helper --local` (never waiting on the service); while it answers,
// plain `zdx helper` asks the service.
func TestThePickerGoesLocalOnlyWhileTheSocketIsDown(t *testing.T) {
	home, root := tempDir(t, "h"), tempDir(t, "r")
	bin, record := fakeZdx(t, pickerReply, 0)
	s := source.New(source.Config{Root: root, Home: home, Zdx: bin})
	if _, err := s.Status(context.Background()); !errors.Is(err, wire.ErrNotRunning) {
		t.Fatalf("status: %v", err)
	}
	p, err := s.Picker(context.Background(), root)
	if err != nil || len(p.Models) != 1 {
		t.Fatalf("picker %+v %v", p, err)
	}
	if rec := readRecord(t, record); !strings.Contains(rec, "args: helper --local --file -") || !strings.Contains(rec, `"root":"`+root+`"`) {
		t.Fatalf("record %q", rec)
	}

	fakesvc.Start(t, home, wire.CapMonitorViews)
	if _, err := s.Status(context.Background()); err != nil {
		t.Fatalf("status: %v", err)
	}
	if _, err := s.Picker(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if rec := readRecord(t, record); !strings.Contains(rec, "args: helper --file -") {
		t.Fatalf("record %q", rec)
	}
}
