package source_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/monitor/internal/source"
)

func TestJobHistoryDecodesTheRuns(t *testing.T) {
	home := tempDir(t, "h")
	bin, record := fakeZdx(t, `[{"run_id":"r1","trigger":"scheduler","outcome":"succeeded","attempts":1,"scheduled_for":"2026-11-26T10:30:00+00:00","started_at":"2026-11-26T10:30:00.26+00:00","finished_at":"2026-11-26T10:31:34.08+00:00","thread_id":"job-a-1","posts":[{"ts":"2026-11-26T10:31:23.968Z","target_thread_id":"chat-1","chat_id":-100,"topic_id":313,"message_id":314,"url":"https://t.me/c/1/313/314","user_messages_after":0}]},{"run_id":"r0","trigger":"scheduler","outcome":"missed","attempts":0,"started_at":"2026-11-25T11:44:55+00:00","finished_at":"2026-11-25T11:44:55+00:00","error":"1 occurrence(s) did not start within grace","posts":[]}]`, 0)
	s := source.New(source.Config{Root: "/r", Home: home, Zdx: bin})
	runs, err := s.JobHistory(context.Background(), "a", 5)
	if err != nil {
		t.Fatal(err)
	}
	if rec := readRecord(t, record); !strings.Contains(rec, "args: jobs history a --limit 5 --json") || !strings.Contains(rec, "home: "+home) {
		t.Fatalf("record: %s", rec)
	}
	if len(runs) != 2 || runs[0].Outcome != "succeeded" || *runs[0].ThreadID != "job-a-1" || len(runs[0].Posts) != 1 ||
		*runs[0].Posts[0].URL != "https://t.me/c/1/313/314" || *runs[0].Posts[0].UserMessagesAfter != 0 ||
		runs[1].ThreadID != nil || runs[1].Attempts != 0 || *runs[1].Error == "" {
		t.Fatalf("runs: %+v", runs)
	}
}

// A run starts in the scheduler's directory with its root, in its own
// session, with stdin closed and output in a log file, and reports its exit
// code and the log's last line.
func TestStartJobRunIsDetachedInTheSchedulerRoot(t *testing.T) {
	home, dir := tempDir(t, "h"), tempDir(t, "d")
	dir, _ = filepath.EvalSymlinks(dir)
	bin := filepath.Join(tempDir(t, "z"), "zdx")
	script := "#!/bin/sh\necho \"args: $*\"\necho \"pwd: $(pwd -P)\"\necho \"home: $ZDX_HOME\"\necho \"pgid: $(ps -o pgid= -p $$ | tr -d ' ')\"\necho \"stdin: $(cat)\"\necho \"job 'a' is already running\" >&2\nexit 3\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := source.New(source.Config{Root: "/r", Home: home, Zdx: bin})
	l, err := s.StartJobRun(source.JobRunRequest{Name: "a", Root: "/sched-root", Dir: dir, Keep: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(l.Log) })
	var exit source.JobExit
	select {
	case exit = <-l.Done:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not end")
	}
	if exit.Code != 3 || exit.Last != "job 'a' is already running" {
		t.Fatalf("exit: %+v", exit)
	}
	b, err := os.ReadFile(l.Log)
	if err != nil {
		t.Fatal(err)
	}
	log := string(b)
	for _, want := range []string{
		"args: --root /sched-root jobs run a --keep\n",
		"pwd: " + dir + "\n",
		"home: " + home + "\n",
		"pgid: " + strconv.Itoa(l.PID) + "\n",
		"stdin: \n",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %q:\n%s", want, log)
		}
	}
}

func TestStartJobRunRefusesBadRequests(t *testing.T) {
	s := source.New(source.Config{Root: "/r", Home: "/h", Zdx: "/bin/false"})
	for _, req := range []source.JobRunRequest{
		{Name: "--help", Root: "/w", Dir: "/w"},
		{Name: "../x", Root: "/w", Dir: "/w"},
		{Name: "a", Root: "", Dir: "/w"},
	} {
		if _, err := s.StartJobRun(req); err == nil {
			t.Fatalf("%+v: no error", req)
		}
	}
	if _, err := s.JobHistory(context.Background(), "-x", 1); err == nil {
		t.Fatal("history took a flag as a name")
	}
}
