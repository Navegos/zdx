package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tallesborges/zdx/apps/monitor/internal/data"
	"github.com/tallesborges/zdx/apps/monitor/internal/source"
	"github.com/tallesborges/zdx/apps/monitor/internal/wire"
)

// localFake answers views as `zdx views --local` does while the socket
// does not: a local origin, and the config parts of a root whose config did
// not load marked unavailable.
type localFake struct {
	*fake
	snapshot data.Snapshot
	usage    data.Usage
}

func (f *localFake) ActiveAgents(ctx context.Context) ([]data.Agent, source.Origin, error) {
	a, _, err := f.fake.ActiveAgents(ctx)
	return a, source.OriginLocal, err
}

func (f *localFake) Snapshot(context.Context) (data.Snapshot, source.Origin, error) {
	return f.snapshot, source.OriginLocal, nil
}

// Workspaces fails as the view does when the root's config does not load
// in time.
func (f *localFake) Workspaces(context.Context) (data.Workspaces, source.Origin, error) {
	return data.Workspaces{}, source.OriginLocal, errors.New("internal: Workspaces unavailable: workspace " + blockedReason)
}

func (f *localFake) Usage(context.Context, uint32) (data.Usage, source.Origin, error) {
	return f.usage, source.OriginLocal, nil
}

const blockedReason = "config of /r is unavailable: its read did not return within 2s"

func localModel(t *testing.T, status func(context.Context) (*wire.StatusReport, error)) *Model {
	t.Helper()
	reason := blockedReason
	f := &localFake{
		fake: &fake{status: status, agents: func(context.Context) ([]data.Agent, error) {
			return []data.Agent{agent("thread-a", 1, "bash: ls")}, nil
		}},
		snapshot: data.Snapshot{ConfigError: &reason, BackgroundProcesses: []data.BackgroundProcess{{ID: "bg-1", PID: 9, Command: "sleep 60", Uptime: "1m"}}},
		usage: data.Usage{Days: 30, Requests: 3, Tokens: 1200, ConfigError: &reason,
			ByProvider: []data.UsageRow{{Provider: "", Requests: 3, Tokens: 1200}}},
	}
	m, _ := newModel(t, f.fake)
	m.backend = f
	pump(m, m.Init())
	return m
}

func notRunning(context.Context) (*wire.StatusReport, error) { return nil, wire.ErrNotRunning }

// With no engine, the Agents tab shows the local read and says so, and the
// Services tab says live engine work is unavailable instead of "nothing".
func TestLocalReadsAreLabeledAndLiveStatusIsUnavailable(t *testing.T) {
	t.Parallel()
	m := localModel(t, notRunning)
	out := plain(m)
	if !strings.Contains(out, "bash: ls") || !strings.Contains(out, "1 run marker on disk · live state unavailable") ||
		!strings.Contains(lastLine(out), "local read") || !strings.Contains(lastLine(out), "disconnected") {
		t.Fatalf("agents:\n%s", out)
	}
	pump(m, m.switchTab(tabServices))
	if out := plain(m); !strings.Contains(out, "Live status unavailable") || strings.Contains(out, "Nothing in flight") {
		t.Fatalf("services:\n%s", out)
	}
}

// A root whose config did not load: Background still lists its processes,
// Config names the reason instead of showing defaults, and Usage marks
// unattributed usage.
func TestConfigUnavailableIsReportedNotDefaulted(t *testing.T) {
	t.Parallel()
	m := localModel(t, notRunning)
	pump(m, m.switchTab(tabBackground))
	if out := plain(m); !strings.Contains(out, "sleep 60") {
		t.Fatalf("background:\n%s", out)
	}
	pump(m, m.switchTab(tabConfig))
	out := plain(m)
	if !strings.Contains(out, "Could not load workspaces") || !strings.Contains(out, blockedReason) || strings.Contains(out, "THINK") {
		t.Fatalf("config:\n%s", out)
	}
	m.Update(tea.WindowSizeMsg{Width: 160, Height: 50})
	pump(m, m.switchTab(tabUsage))
	out = plain(m)
	for _, want := range []string{"Older usage with no recorded model is unattributed", "did not return within 2s", "unattributed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("usage lacks %q:\n%s", want, out)
		}
	}
}

// A local read answers for --root, so the "! scope" mark (the service's
// views root differs) does not apply to it.
func TestLocalAnswersHaveNoScopeMark(t *testing.T) {
	t.Parallel()
	other := "/elsewhere"
	m := localModel(t, func(context.Context) (*wire.StatusReport, error) {
		st := modernStatus()
		st.ViewsRoot = &other
		return st, nil
	})
	pump(m, m.switchTab(tabUsage))
	if out := plain(m); strings.Contains(lastLine(out), "! scope") {
		t.Fatalf("usage footer:\n%s", lastLine(out))
	}
}

// localThreads answers the thread list from a local read.
type localThreads struct{ *fake }

func (f *localThreads) Threads(ctx context.Context, kind string) (data.ThreadList, source.Origin, error) {
	l, _, err := f.fake.Threads(ctx, kind)
	return l, source.OriginLocal, err
}

// A local thread list says it is the index as last updated, not live.
func TestLocalThreadListSaysItIsTheIndexAsLastUpdated(t *testing.T) {
	t.Parallel()
	f := &localThreads{&fake{status: notRunning, threads: func(context.Context, string) (data.ThreadList, error) {
		return data.ThreadList{Threads: []data.ThreadListItem{{ID: "t-1", Title: "One", Age: ptr("2m")}}}, nil
	}}}
	m, _ := newModel(t, f.fake)
	m.backend = f
	pump(m, m.Init())
	pump(m, m.switchTab(tabThreads))
	if out := plain(m); !strings.Contains(out, "Local read: the thread index as the engine last updated it") || !strings.Contains(out, "One") {
		t.Fatalf("threads:\n%s", out)
	}
}

// A local usage read repeats every 5 minutes, not every minute.
func TestLocalUsageRefreshesLessOften(t *testing.T) {
	t.Parallel()
	f := &localFake{fake: &fake{status: notRunning}}
	m, c := newModel(t, f.fake)
	m.backend = f
	pump(m, m.Init())
	pump(m, m.switchTab(tabUsage))
	c.add(2 * time.Minute)
	for _, k := range m.due(c.now()) {
		if k == keyUsage {
			t.Fatal("a local usage read must not repeat after 2 minutes")
		}
	}
	c.add(4 * time.Minute)
	due := false
	for _, k := range m.due(c.now()) {
		due = due || k == keyUsage
	}
	if !due {
		t.Fatal("a local usage read must repeat after 5 minutes")
	}
}

// With only local evidence, an empty list never claims nothing runs.
func TestLocalEmptyListsAreNotAuthoritative(t *testing.T) {
	t.Parallel()
	f := &localFake{fake: &fake{status: notRunning}}
	m, _ := newModel(t, f.fake)
	m.backend = f
	pump(m, m.Init())
	out := plain(m)
	if strings.Contains(out, "No agent is running") || !strings.Contains(out, "runs it holds are not known") {
		t.Fatalf("agents:\n%s", out)
	}
	pump(m, m.switchTab(tabBackground))
	out = plain(m)
	if strings.Contains(out, "No background process is running") || !strings.Contains(out, "No running background record on disk") {
		t.Fatalf("background:\n%s", out)
	}
}
