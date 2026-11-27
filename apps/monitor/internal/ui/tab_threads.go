package ui

import (
	"fmt"
	"strings"

	"github.com/tallesborges/zdx/apps/monitor/internal/data"
	"github.com/tallesborges/zdx/apps/monitor/internal/source"
)

type threadsTab struct {
	kind string // "all" or "workers"
	data *data.ThreadList
	list listState
	// ctxID is the thread ctx was asked for: the selected one. ctx is nil
	// until its first answer.
	ctxID string
	ctx   *data.ThreadContext
}

func (t *threadsTab) ids() []string {
	if t.data == nil {
		return nil
	}
	ids := make([]string, len(t.data.Threads))
	for i, th := range t.data.Threads {
		ids[i] = th.ID
	}
	return ids
}

func (t *threadsTab) set(v data.ThreadList) {
	t.data = &v
	t.list.sync(t.ids())
}

func (t *threadsTab) selectedThread() *data.ThreadListItem {
	if t.data != nil && t.list.selected < len(t.data.Threads) {
		return &t.data.Threads[t.list.selected]
	}
	return nil
}

// workersText is a thread's worker roll-up; unknown workers stay unknown.
func workersText(th data.ThreadListItem) cell {
	if th.IsWorker {
		return cs("worker", accent)
	}
	r := th.Workers
	if r == nil {
		return c("")
	}
	parts := []string{}
	for _, p := range []struct {
		n    int
		what string
	}{{r.Running, "running"}, {r.Queued, "queued"}, {r.Failed, "failed"}, {r.Unknown, "unknown"}} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
		}
	}
	text := count(r.Total, "worker", "workers")
	if len(parts) > 0 {
		text += ": " + strings.Join(parts, ", ")
	}
	style := dim
	switch {
	case r.Failed > 0:
		style = bad
	case r.Running > 0 || r.Queued > 0:
		style = ok
	}
	return cs(text, style)
}

// syncThreadContext points the context reading at the selected thread.
// again reads it again for the same thread (the list refreshed, so the
// thread may have run since). It only marks the fetch due: the caller's
// refresh starts it. Starting fetches here would hand back a command the
// caller could drop, which leaves a fetch in flight that never finishes.
func (m *Model) syncThreadContext(again bool) {
	t := &m.threads
	id := ""
	if th := t.selectedThread(); th != nil {
		id = th.ID
	}
	switch {
	case id != t.ctxID:
		t.ctxID, t.ctx = id, nil
		m.fetch[keyContext].err = nil
		m.invalidate(keyContext)
	case again:
		m.fetch[keyContext].force = true
	}
}

func (m *Model) renderThreads(width, h int) []string {
	t := &m.threads
	kind := "all threads"
	if t.kind == "workers" {
		kind = "workers only"
	}
	if t.data == nil {
		return append([]string{sectionTitle("Threads", kind)}, m.pending(keyThreads, "threads")...)
	}
	meta := kind
	if n := len(t.data.Threads); n > 0 {
		meta = fmt.Sprintf("%s · %d most recently updated", kind, n)
	}
	out := []string{sectionTitle("Threads", meta)}
	if m.fetch[keyThreads].origin == source.OriginLocal {
		out = append(out, "  "+warn.Render("Local read: ")+dim.Render("the thread index as the engine last updated it; newer threads and CTX readings are not shown. Transcripts are read from their files."))
	}
	if e := t.data.ContextError; e != nil {
		out = append(out, "  "+warn.Render("! CTX: "+oneLine(*e)))
	}
	if len(t.data.Threads) == 0 {
		return append(out, emptyState("No threads.")...)
	}
	// TITLE keeps the room: PROJECT and WORKERS show only on wide
	// terminals, and the detail pane has both in full.
	tb := table{cols: []col{
		{title: "", max: 1},
		{title: "UPDATED", max: 7, right: true},
		{title: "CTX", max: 5, right: true},
		{title: "PROJECT", max: 14, minWidth: 90},
		{title: "TITLE", flex: true, min: 16},
		{title: "WORKERS", max: 32, minWidth: 120},
	}}
	now := m.now()
	selected := t.selectedThread()
	for _, th := range t.data.Threads {
		reading := th.Context
		if selected != nil && th.ID == selected.ID && t.ctx != nil && th.ID == t.ctxID {
			// The selected row shows its detail's reading, read from the
			// file after the list's indexed one, so the two never disagree.
			reading = t.ctx.Context
		}
		mark := c(" ")
		if th.Run != nil {
			mark = cs(spinner(now), runStyle(th.Run.State).style)
		}
		title := c(th.Title)
		if th.Title == th.ID {
			title = cs(th.Title, dim)
		}
		tb.rows = append(tb.rows, []cell{mark, cs(orDash(compactAge(str(th.Age))), muted), ctxCell(reading), cs(orDash(str(th.Project)), muted), title, workersText(th)})
	}
	var detail []string
	if th := t.selectedThread(); th != nil {
		detail = m.threadDetail(*th, width)
	}
	return listWithDetail(out, width, h, &tb, &t.list, detail, "Selected thread")
}

// field is a detail line with a readable label.
func field(label, value string) string {
	return "  " + muted.Render(pad(label, 11)) + value
}

func (m *Model) threadDetail(th data.ThreadListItem, width int) []string {
	var lines []string
	for i, l := range wrapText(th.Title, width-14) {
		if i == 2 {
			break
		}
		label := ""
		if i == 0 {
			label = "Title"
		}
		lines = append(lines, field(label, bold.Render(l)))
	}
	lines = append(lines, m.contextLines()...)
	if th.Age != nil {
		lines = append(lines, field("Updated", *th.Age+" ago"))
	}
	if th.Run != nil {
		lines = append(lines, field("Running", runStyle(th.Run.State).style.Render(th.Run.State)+"  "+th.Run.Label))
	}
	if w := workersText(th); w.text != "" {
		lines = append(lines, field("Workers", w.style.Render(w.text)))
	}
	if th.RootPath != nil {
		lines = append(lines, field("Root", tildePath(*th.RootPath)))
	}
	lines = append(lines, field("Thread", muted.Render(th.ID)))
	if th.TelegramLink != nil {
		lines = append(lines, field("Telegram", muted.Render(*th.TelegramLink)))
	}
	for i := range lines {
		lines[i] = fit(lines[i], width)
	}
	return lines
}

// contextLines are the selected thread's context reading (`thread_context`):
// the input tokens of its last request that recorded any, against that
// model's limit when it is known. Unknown parts stay unknown.
func (m *Model) contextLines() []string {
	if _, ok := m.backend.(ThreadContextReader); !ok {
		return nil
	}
	t := &m.threads
	st := m.fetch[keyContext]
	now := m.now()
	switch {
	case t.ctx == nil && st.err != nil:
		return []string{field("Context", warn.Render("unavailable: "+oneLine(st.err.Error())))}
	case t.ctx == nil:
		return []string{field("Context", dim.Render(spinner(now)+" reading"))}
	case t.ctx.Context == nil:
		return []string{field("Context", muted.Render("unknown: no recorded request input"))}
	}
	r := t.ctx.Context
	head := tokens(r.InputTokens) + muted.Render(" tokens · model limit unknown")
	if r.ContextLimit != nil && r.PercentUsed != nil {
		p := *r.PercentUsed
		head = meter(p, 10) + " " + quotaStyle(p)(percentText(p)) + "  " + tokens(r.InputTokens) + muted.Render(" of "+tokens(*r.ContextLimit)+" tokens")
	}
	model := muted.Render("model not recorded")
	if r.Model != nil {
		model = *r.Model
		if r.Provider != nil {
			model = *r.Provider + ":" + model
		}
	}
	lines := []string{
		field("Context", head),
		field("", muted.Render("last request ")+when(r.RecordedAt, now)+muted.Render(" · ")+model),
	}
	if t.ctx.ConfigError != nil && r.ContextLimit == nil {
		lines = append(lines, field("", warn.Render("! "+oneLine(*t.ctx.ConfigError))))
	}
	if st.err != nil {
		lines = append(lines, field("", warn.Render("! could not refresh: "+oneLine(st.err.Error()))))
	}
	return lines
}

// ctxCell is a row's context reading: the percent of the model's limit
// when it is known, else the input tokens (muted), else "—" for no reading.
func ctxCell(r *data.ContextReading) cell {
	switch {
	case r == nil:
		return cs("—", dim)
	case r.ContextLimit != nil && r.PercentUsed != nil:
		p := *r.PercentUsed
		return cell{text: percentText(p), style: quotaColor(p)}
	}
	return cs(shortTokens(r.InputTokens), muted)
}

// shortTokens is a token count in at most five cells: 950, 8.4k, 84k, 999k,
// 1.2M.
func shortTokens(n uint64) string {
	switch {
	case n >= 999_500:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

// percentText is a share of a limit in whole percent; a non-zero share
// below 1% is "<1%", never "0%".
func percentText(p float64) string {
	if p > 0 && p < 1 {
		return "<1%"
	}
	return fmt.Sprintf("%.0f%%", p)
}
