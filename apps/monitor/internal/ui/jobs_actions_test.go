package ui

import (
	"context"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tallesborges/zdx/apps/monitor/internal/data"
	"github.com/tallesborges/zdx/apps/monitor/internal/source"
)

// jobsFake lists jobs, answers their history, and records run requests
// without running anything.
type jobsFake struct {
	*fake
	list    data.SchedulerJobs
	history []data.JobRun
	exit    source.JobExit

	mu     sync.Mutex
	starts []source.JobRunRequest
}

func (f *jobsFake) Jobs(context.Context) (data.SchedulerJobs, error) {
	f.count("jobs")
	return f.list, nil
}

func (f *jobsFake) JobHistory(_ context.Context, name string, limit int) ([]data.JobRun, error) {
	f.count("history:" + name)
	return f.history, nil
}

func (f *jobsFake) StartJobRun(req source.JobRunRequest) (source.JobLaunch, error) {
	f.mu.Lock()
	f.starts = append(f.starts, req)
	f.mu.Unlock()
	done := make(chan source.JobExit, 1)
	done <- f.exit
	return source.JobLaunch{PID: 4242, Log: "/tmp/zdx-monitor-job-" + req.Name + "-1.log", Done: done}, nil
}

func (f *jobsFake) started() []source.JobRunRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]source.JobRunRequest(nil), f.starts...)
}

func sampleJobs() data.SchedulerJobs {
	settings := &data.JobRunSettings{Root: data.ResolvedRoot{Path: "/w/coach", Origin: "job"}, Model: data.ResolvedModel{Spec: "p:m@high", Origin: "config"}}
	return data.SchedulerJobs{
		Scheduler: data.SchedulerContextState{Status: "available", Context: &data.SchedulerContext{Source: "running", Root: "/w", ConfigDir: "/w/cfg"}},
		Jobs: []data.JobOverview{
			{Name: "coach", Path: "/h/jobs/coach.md", Schedule: &data.JobSchedule{Kind: "recurring", Cron: ptr("30 7 * * *")}, Status: "scheduled",
				LastRun: &data.LastRun{RunID: "r2", Outcome: "missed", Trigger: "scheduler", FinishedAt: "2026-11-14T11:00:00Z"}, Settings: settings},
			{Name: "busy", Schedule: &data.JobSchedule{Kind: "manual"}, Status: "running", Settings: settings},
			{Name: "later", Schedule: &data.JobSchedule{Kind: "once", RunAt: ptr("2026-11-20T09:00:00Z")}, Status: "pending", Settings: settings},
			{Name: "broken", Status: "invalid", Error: ptr("bad cron")},
		},
	}
}

func jobsModel(t *testing.T) (*Model, *jobsFake) {
	t.Helper()
	f := &jobsFake{fake: &fake{}, list: sampleJobs()}
	m, _ := newModel(t, f.fake)
	m.backend = f
	pump(m, m.switchTab(tabJobs))
	if m.jobs.count() != 4 {
		t.Fatalf("jobs not loaded: %d", m.jobs.count())
	}
	return m, f
}

func selectJob(t *testing.T, m *Model, name string) {
	t.Helper()
	for i, id := range m.jobs.ids() {
		if id == name {
			m.jobs.list.selected = i
			return
		}
	}
	t.Fatalf("no job %q", name)
}

// R asks first, then runs `zdx jobs run` in the scheduler's root and
// directory; esc and other keys start nothing.
func TestJobRunAsksFirstAndRunsAsTheScheduler(t *testing.T) {
	t.Parallel()
	m, f := jobsModel(t)
	if !strings.Contains(plain(m), "R run now") {
		t.Fatalf("no run-now hint:\n%s", plain(m))
	}
	press(m, key("R"))
	out := plain(m)
	if m.jobs.confirm == nil || !strings.Contains(out, "Run coach now?") || !strings.Contains(out, "zdx --root /w jobs run coach") {
		t.Fatalf("no confirmation:\n%s", out)
	}
	press(m, key("1"))
	if m.tab != tabJobs || len(f.started()) != 0 {
		t.Fatalf("a key other than y left the confirmation or started a run")
	}
	press(m, special(tea.KeyEscape))
	if m.jobs.confirm != nil || len(f.started()) != 0 {
		t.Fatalf("esc did not cancel")
	}
	jobsBefore := f.n("jobs")
	press(m, key("R"))
	press(m, key("y"))
	got := f.started()
	want := source.JobRunRequest{Name: "coach", Root: "/w", Dir: "/w/cfg"}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("started %+v, want %+v", got, want)
	}
	if m.jobs.confirm != nil || f.n("jobs") <= jobsBefore {
		t.Fatalf("after the start the confirmation stays or the list was not refreshed")
	}
	// The fake run has already ended: the notice says so.
	if out := plain(m); !strings.Contains(out, "coach run ended (exit 0)") {
		t.Fatalf("no end notice:\n%s", out)
	}
	if _, ok := m.jobs.launches["coach"]; ok {
		t.Fatalf("an ended run is still tracked")
	}
}

func TestJobRunFailureShowsTheLastLogLine(t *testing.T) {
	t.Parallel()
	m, f := jobsModel(t)
	f.exit = source.JobExit{Code: 1, Last: "provider error: 529"}
	press(m, key("R"))
	press(m, key("y"))
	if out := plain(m); !strings.Contains(out, "coach run failed (exit 1): provider error: 529") {
		t.Fatalf("no failure notice:\n%s", out)
	}
}

// A running or invalid job, or no scheduler context, is refused with the
// reason; nothing asks or starts.
func TestJobRunRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		job, want string
		noCtx     bool
	}{
		{"busy", "busy is already running", false},
		{"broken", "broken is invalid", false},
		{"coach", "use `zdx jobs run coach`", true},
	} {
		m, f := jobsModel(t)
		if tc.noCtx {
			m.jobs.data.Scheduler = data.SchedulerContextState{Status: "unavailable", Reason: ptr("no scheduler")}
		}
		selectJob(t, m, tc.job)
		press(m, key("R"))
		press(m, key("y"))
		if m.jobs.confirm != nil || len(f.started()) != 0 {
			t.Fatalf("%s: asked or started", tc.job)
		}
		if out := plain(m); !strings.Contains(out, tc.want) {
			t.Fatalf("%s: no %q:\n%s", tc.job, tc.want, out)
		}
	}
}

// A once job warns that y consumes it and offers k, a --keep test run; k
// does nothing on a recurring job.
func TestOnceJobOffersATestRun(t *testing.T) {
	t.Parallel()
	m, f := jobsModel(t)
	press(m, key("R"))
	press(m, key("k"))
	if len(f.started()) != 0 || m.jobs.confirm == nil {
		t.Fatalf("k ran a recurring job")
	}
	press(m, special(tea.KeyEscape))
	selectJob(t, m, "later")
	press(m, key("R"))
	if out := plain(m); !strings.Contains(out, "y consumes this once job") || !strings.Contains(out, "k test run") {
		t.Fatalf("no once warning:\n%s", out)
	}
	press(m, key("k"))
	if got := f.started(); len(got) != 1 || !got[0].Keep || got[0].Name != "later" {
		t.Fatalf("started %+v, want a --keep run of later", got)
	}
}

// ↵ opens the history; ↵ on a run opens its thread, and a run that never
// ran says it has none. esc goes back to the list.
func TestJobHistoryOpensRunThreads(t *testing.T) {
	t.Parallel()
	m, f := jobsModel(t)
	f.history = []data.JobRun{
		{RunID: ptr("r2"), Trigger: "scheduler", Outcome: "missed", StartedAt: "2026-11-14T11:00:00Z", FinishedAt: "2026-11-14T11:00:00Z",
			Error: ptr("1 occurrence(s) did not start within grace")},
		{RunID: ptr("r1"), Trigger: "scheduler", Outcome: "succeeded", Attempts: 1, StartedAt: "2026-11-13T10:30:00Z", FinishedAt: "2026-11-13T10:31:34Z",
			ThreadID: ptr("job-coach-1"), Posts: []data.JobPost{{TS: "2026-11-13T10:31:00Z", TargetThreadID: "chat-1", URL: ptr("https://t.me/c/1/2/3")}}},
	}
	press(m, special(tea.KeyEnter))
	if f.n("history:coach") != 1 {
		t.Fatalf("history not asked")
	}
	out := plain(m)
	for _, want := range []string{"Jobs › coach", "✗ missed", "✓ succeeded", "1m 34s", "did not start within grace", "none: nothing ran"} {
		if !strings.Contains(out, want) {
			t.Fatalf("history lacks %q:\n%s", want, out)
		}
	}
	press(m, special(tea.KeyEnter))
	if m.transcript != nil || !strings.Contains(plain(m), "this run has no thread") {
		t.Fatalf("a missed run opened a transcript")
	}
	press(m, key("j"))
	if !strings.Contains(plain(m), "https://t.me/c/1/2/3") {
		t.Fatalf("no post link:\n%s", plain(m))
	}
	press(m, special(tea.KeyEnter))
	if m.transcript == nil || m.transcript.threadID != "job-coach-1" {
		t.Fatalf("run thread not opened")
	}
	press(m, special(tea.KeyEscape))
	if m.transcript != nil || m.jobs.runs == nil {
		t.Fatalf("esc did not return to the history")
	}
	press(m, key("r"))
	if f.n("history:coach") != 2 {
		t.Fatalf("r did not reload the history")
	}
	press(m, special(tea.KeyEscape))
	if m.jobs.runs != nil || !strings.Contains(plain(m), "Selected job") {
		t.Fatalf("esc did not return to the list")
	}
}
