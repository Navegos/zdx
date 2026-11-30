package ui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tallesborges/zdx/apps/monitor/internal/data"
	"github.com/tallesborges/zdx/apps/monitor/internal/source"
)

// ctxFake is a fake that also reads thread contexts.
type ctxFake struct{ *fake }

func (f ctxFake) ThreadContext(_ context.Context, id string) (data.ThreadContext, source.Origin, error) {
	f.count("context")
	return data.ThreadContext{SourceID: id, Context: &data.ContextReading{InputTokens: 1200, RecordedAt: "2026-11-14T14:00:00Z"}}, source.OriginSocket, nil
}

// threadLists answers `all` with two threads and `workers` with workers.
func threadLists(workers []data.ThreadListItem) func(ctx context.Context, kind string) (data.ThreadList, error) {
	return func(ctx context.Context, kind string) (data.ThreadList, error) {
		if err := ctx.Err(); err != nil {
			return data.ThreadList{}, err
		}
		if kind == "workers" {
			return data.ThreadList{Threads: workers}, nil
		}
		return data.ThreadList{Threads: []data.ThreadListItem{
			{ID: "orch-1", Title: "Orchestrator thread"},
			{ID: "plain-1", Title: "Plain thread"},
		}}, nil
	}
}

// newCtxModel is newModel over f that also reads thread contexts.
func newCtxModel(t *testing.T, f *fake) *Model {
	t.Helper()
	m, _ := newModel(t, f)
	m.backend = ctxFake{f}
	return m
}

// settled fails when a fetch is marked in flight after every command ran:
// that fetch has no command left to finish it, so its surface never loads.
func settled(t *testing.T, m *Model, when string) {
	t.Helper()
	for k := range m.fetch {
		if m.fetch[k].inflight {
			t.Fatalf("%s: %s is in flight with no command running", when, fetchKey(k))
		}
	}
}

// TestTogglingWorkersLoadsBothLists: `t` switches the list both ways and
// each list loads; none is left "Loading threads…".
func TestTogglingWorkersLoadsBothLists(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		backend func(*fake) Backend
	}{
		{"plain", func(f *fake) Backend { return f }},
		{"with context", func(f *fake) Backend { return ctxFake{f} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake{threads: threadLists([]data.ThreadListItem{{ID: "worker-1", Title: "Worker thread", IsWorker: true}})}
			m, _ := newModel(t, f)
			m.backend = tc.backend(f)
			pump(m, m.Init())
			press(m, key("2"))
			settled(t, m, "open")
			for i, want := range []string{"Worker thread", "Plain thread", "Worker thread"} {
				press(m, key("t"))
				settled(t, m, "toggle")
				out := plain(m)
				if strings.Contains(out, "Loading threads") || !strings.Contains(out, want) {
					t.Fatalf("toggle %d: want %q:\n%s", i+1, want, out)
				}
			}
		})
	}
}

// TestTogglingWhileAListLoads: `t` while the first list is still loading
// drops that answer and loads the other list.
func TestTogglingWhileAListLoads(t *testing.T) {
	t.Parallel()
	f := &fake{threads: threadLists([]data.ThreadListItem{{ID: "worker-1", Title: "Worker thread", IsWorker: true}})}
	m := newCtxModel(t, f)
	pump(m, m.Init())
	_, first := m.Update(key("2")) // the `all` fetch starts; its answer comes later
	_, second := m.Update(key("t"))
	pump(m, second)
	pump(m, first)
	settled(t, m, "after both answers")
	if out := plain(m); !strings.Contains(out, "workers only") || !strings.Contains(out, "Worker thread") || strings.Contains(out, "Plain thread") {
		t.Fatalf("the workers list must win:\n%s", out)
	}
}

// TestAnEmptyWorkersListIsShownAsEmpty: no workers is "No threads.", not a
// list that never loads.
func TestAnEmptyWorkersListIsShownAsEmpty(t *testing.T) {
	t.Parallel()
	f := &fake{threads: threadLists([]data.ThreadListItem{})}
	m := newCtxModel(t, f)
	pump(m, m.Init())
	press(m, key("2"))
	press(m, key("t"))
	settled(t, m, "empty workers")
	if out := plain(m); !strings.Contains(out, "No threads.") || strings.Contains(out, "Loading threads") {
		t.Fatalf("empty workers:\n%s", out)
	}
	press(m, key("t"))
	if out := plain(m); !strings.Contains(out, "Plain thread") {
		t.Fatalf("back to all:\n%s", out)
	}
}

// TestWheelMovesTheSelectionAndReadsItsContext: a wheel step on Threads
// moves the selection and reads the new thread's context, like `j`.
func TestWheelMovesTheSelectionAndReadsItsContext(t *testing.T) {
	t.Parallel()
	f := &fake{threads: threadLists(nil)}
	m := newCtxModel(t, f)
	pump(m, m.Init())
	press(m, key("2"))
	_, cmd := m.Update(tea.MouseWheelMsg(tea.Mouse{Button: tea.MouseWheelDown}))
	pump(m, cmd)
	settled(t, m, "wheel")
	if m.threads.ctxID != "plain-1" || m.threads.ctx == nil {
		t.Fatalf("context of the wheel's selection: id %q, reading %v", m.threads.ctxID, m.threads.ctx)
	}
	if out := plain(m); strings.Contains(out, "reading") {
		t.Fatalf("the detail still waits for its context:\n%s", out)
	}
}
