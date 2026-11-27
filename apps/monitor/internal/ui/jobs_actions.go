package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tallesborges/zdx/apps/monitor/internal/data"
	"github.com/tallesborges/zdx/apps/monitor/internal/source"
)

// JobActions is what the Jobs tab actions need from the backend (optional).
// The jobs program owns every rule: history comes from `zdx jobs history`,
// and a run is `zdx jobs run`.
type JobActions interface {
	JobHistory(ctx context.Context, name string, limit int) ([]data.JobRun, error)
	StartJobRun(req source.JobRunRequest) (source.JobLaunch, error)
}

// jobHistoryLimit is how many runs the history view asks for.
const jobHistoryLimit = 20

// jobRunsView is the open run history of one job.
type jobRunsView struct {
	name    string
	gen     uint64
	runs    []data.JobRun
	loaded  bool
	loading bool
	err     error
	// lastRunID is the job's last run when the history was asked for; a
	// new one loads it again.
	lastRunID string
	list      listState
}

// jobConfirm is a run-now request waiting for the user.
type jobConfirm struct {
	job      data.JobOverview
	root     string
	dir      string
	starting bool
	err      error
}

type jobHistoryMsg struct {
	gen  uint64
	name string
	runs []data.JobRun
	err  error
}

type jobStartedMsg struct {
	req    source.JobRunRequest
	launch source.JobLaunch
	err    error
}

type jobExitMsg struct {
	name string
	pid  int
	log  string
	exit source.JobExit
}

func (m *Model) jobActions() JobActions {
	a, _ := m.backend.(JobActions)
	return a
}

func (t *jobsTab) selectedJob() *data.JobOverview {
	if t.data == nil || t.list.selected >= len(t.data.Jobs) {
		return nil
	}
	return &t.data.Jobs[t.list.selected]
}

// job finds a job by name in the last list.
func (t *jobsTab) job(name string) *data.JobOverview {
	if t.data == nil {
		return nil
	}
	for i := range t.data.Jobs {
		if t.data.Jobs[i].Name == name {
			return &t.data.Jobs[i]
		}
	}
	return nil
}

func (t *jobsTab) setNotice(text string, isBad bool) {
	t.notice, t.noticeBad = text, isBad
}

func lastRunID(j *data.JobOverview) string {
	if j == nil || j.LastRun == nil {
		return ""
	}
	return j.LastRun.RunID
}

// openJobRuns shows the run history of the selected job.
func (m *Model) openJobRuns() tea.Cmd {
	j := m.jobs.selectedJob()
	if j == nil {
		return nil
	}
	if m.jobActions() == nil {
		m.jobs.setNotice("this backend cannot read job history", true)
		return nil
	}
	m.jobs.runs = &jobRunsView{name: j.Name}
	return m.loadJobRuns()
}

func (m *Model) loadJobRuns() tea.Cmd {
	v, a := m.jobs.runs, m.jobActions()
	if v == nil || a == nil {
		return nil
	}
	m.jobs.historyGen++
	v.gen, v.loading, v.lastRunID = m.jobs.historyGen, true, lastRunID(m.jobs.job(v.name))
	ctx, gen, name := m.ctx, v.gen, v.name
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, source.CLITimeout)
		defer cancel()
		runs, err := a.JobHistory(ctx, name, jobHistoryLimit)
		return jobHistoryMsg{gen: gen, name: name, runs: runs, err: err}
	}
}

func (m *Model) applyJobHistory(msg jobHistoryMsg) {
	v := m.jobs.runs
	if v == nil || v.gen != msg.gen || v.name != msg.name {
		return
	}
	v.loading = false
	if msg.err != nil {
		v.err = msg.err
		return
	}
	v.err, v.loaded, v.runs = nil, true, msg.runs
	v.list.sync(jobRunIDs(v.runs))
}

// jobsChanged reloads the open history when the job has a new last run.
func (m *Model) jobsChanged() tea.Cmd {
	v := m.jobs.runs
	if v == nil || v.loading {
		return nil
	}
	if id := lastRunID(m.jobs.job(v.name)); id != v.lastRunID {
		return m.loadJobRuns()
	}
	return nil
}

func jobRunIDs(runs []data.JobRun) []string {
	ids := make([]string, len(runs))
	for i, r := range runs {
		ids[i] = str(r.RunID) + "|" + r.FinishedAt
	}
	return ids
}

// askJobRun opens the run-now confirmation for a job, or says why it
// cannot run from here.
func (m *Model) askJobRun(j *data.JobOverview) {
	t := &m.jobs
	if j == nil {
		return
	}
	switch {
	case m.jobActions() == nil:
		t.setNotice("this backend cannot run jobs", true)
		return
	case j.Status == "invalid" || j.Schedule == nil:
		t.setNotice(fmt.Sprintf("%s is invalid: fix its file first", j.Name), true)
		return
	case j.Status == "running":
		t.setNotice(fmt.Sprintf("%s is already running", j.Name), true)
		return
	}
	if l, ok := t.launches[j.Name]; ok {
		t.setNotice(fmt.Sprintf("%s is already running from here (pid %d)", j.Name, l.PID), true)
		return
	}
	ctx := t.data.Scheduler.Context
	if ctx == nil {
		reason := "scheduler settings are unavailable"
		if r := t.data.Scheduler.Reason; r != nil {
			reason = *r
		}
		t.setNotice(fmt.Sprintf("cannot run as the scheduler does (%s); use `zdx jobs run %s`", reason, j.Name), true)
		return
	}
	t.confirm = &jobConfirm{job: *j, root: ctx.Root, dir: ctx.ConfigDir}
}

func (c *jobConfirm) request(keep bool) source.JobRunRequest {
	return source.JobRunRequest{Name: c.job.Name, Root: c.root, Dir: c.dir, Keep: keep}
}

func (c *jobConfirm) once() bool { return c.job.Schedule != nil && c.job.Schedule.Kind == "once" }

// jobConfirmKey handles every key while the confirmation is open.
func (m *Model) jobConfirmKey(msg tea.KeyPressMsg) tea.Cmd {
	t := &m.jobs
	c := t.confirm
	switch msg.String() {
	case "esc", "n", "q":
		if !c.starting {
			t.confirm = nil
		}
		return nil
	case "y", "enter":
		return m.startJobRun(c.request(false))
	case "k":
		if c.once() {
			return m.startJobRun(c.request(true))
		}
	}
	return nil
}

func (m *Model) startJobRun(req source.JobRunRequest) tea.Cmd {
	c, a := m.jobs.confirm, m.jobActions()
	if c == nil || c.starting || c.err != nil || a == nil {
		return nil
	}
	c.starting = true
	return func() tea.Msg {
		l, err := a.StartJobRun(req)
		return jobStartedMsg{req: req, launch: l, err: err}
	}
}

func (m *Model) applyJobStarted(msg jobStartedMsg) tea.Cmd {
	t := &m.jobs
	if c := t.confirm; c != nil && c.job.Name == msg.req.Name {
		if msg.err != nil {
			c.starting, c.err = false, msg.err
			return nil
		}
		t.confirm = nil
	}
	if msg.err != nil {
		t.setNotice(oneLine(msg.err.Error()), true)
		return nil
	}
	if t.launches == nil {
		t.launches = map[string]source.JobLaunch{}
	}
	t.launches[msg.req.Name] = msg.launch
	t.setNotice(fmt.Sprintf("started %s (pid %d) · log %s", msg.req.Name, msg.launch.PID, tildePath(msg.launch.Log)), false)
	m.fetch[keyJobs].force = true
	return tea.Batch(m.refresh(m.now()), waitJobExit(m.ctx, msg.req.Name, msg.launch))
}

// waitJobExit reports the run's end while the monitor runs.
func waitJobExit(ctx context.Context, name string, l source.JobLaunch) tea.Cmd {
	return func() tea.Msg {
		select {
		case e := <-l.Done:
			return jobExitMsg{name: name, pid: l.PID, log: l.Log, exit: e}
		case <-ctx.Done():
			return nil
		}
	}
}

func (m *Model) applyJobExit(msg jobExitMsg) tea.Cmd {
	t := &m.jobs
	if l, ok := t.launches[msg.name]; ok && l.PID == msg.pid {
		delete(t.launches, msg.name)
	}
	if msg.exit.Code == 0 {
		t.setNotice(fmt.Sprintf("%s run ended (exit 0) · log %s", msg.name, tildePath(msg.log)), false)
	} else {
		text := fmt.Sprintf("%s run failed (exit %d)", msg.name, msg.exit.Code)
		if msg.exit.Last != "" {
			text += ": " + msg.exit.Last
		}
		t.setNotice(text+" · log "+tildePath(msg.log), true)
	}
	m.fetch[keyJobs].force = true
	cmds := []tea.Cmd{m.refresh(m.now())}
	if v := t.runs; v != nil && v.name == msg.name && !v.loading {
		cmds = append(cmds, m.loadJobRuns())
	}
	return tea.Batch(cmds...)
}

// jobsKey routes a key on the Jobs tab (the confirmation has its own).
func (m *Model) jobsKey(key string) tea.Cmd {
	t := &m.jobs
	if v := t.runs; v != nil {
		switch key {
		case "esc", "backspace":
			t.runs = nil
			return nil
		case "R":
			m.askJobRun(t.job(v.name))
			return nil
		case "enter":
			if v.list.selected < len(v.runs) {
				r := v.runs[v.list.selected]
				if r.ThreadID == nil {
					t.setNotice("this run has no thread: nothing ran", true)
					return nil
				}
				return m.openTranscript(*r.ThreadID, v.name+" run")
			}
			return nil
		}
		v.list.key(key, len(v.runs), v.list.pageSize())
		v.list.remember(jobRunIDs(v.runs))
		return nil
	}
	switch key {
	case "enter":
		return m.openJobRuns()
	case "R":
		m.askJobRun(t.selectedJob())
		return nil
	case "t":
		j := t.selectedJob()
		if j == nil {
			return nil
		}
		if j.LastRun == nil || j.LastRun.ThreadID == nil {
			t.setNotice(fmt.Sprintf("%s has no last run thread", j.Name), true)
			return nil
		}
		return m.openTranscript(*j.LastRun.ThreadID, j.Name+" run")
	case "esc":
		t.notice = ""
		return nil
	}
	t.list.key(key, t.count(), t.list.pageSize())
	t.list.remember(t.ids())
	return nil
}

func (t *jobsTab) noticeLine() []string {
	if t.notice == "" {
		return nil
	}
	style := ok
	if t.noticeBad {
		style = bad
	}
	return []string{"  " + style.Render(oneLine(t.notice))}
}

// renderJobRuns is the history of one job: runs, newest first, and the
// selected run's detail.
func (m *Model) renderJobRuns(width, h int) []string {
	t := &m.jobs
	v := t.runs
	meta := "recent runs, newest first · esc back"
	if v.loading && v.loaded {
		meta = spinner(m.now()) + " refreshing · " + meta
	}
	out := []string{sectionTitle("Jobs › "+v.name, meta)}
	out = append(out, t.noticeLine()...)
	if j := t.job(v.name); j != nil {
		out = append(out, "  "+jobSummary(*j, m.now()))
	}
	switch {
	case v.err != nil && !v.loaded:
		return append(out, "", "  "+bad.Render("Could not read the history: "+oneLine(v.err.Error())), "  "+dim.Render("r tries again · esc back"))
	case !v.loaded:
		return append(out, "", "  "+dim.Render(spinner(m.now())+" reading `zdx jobs history "+v.name+"`…"))
	}
	if v.err != nil {
		out = append(out, "  "+warn.Render("! Could not refresh the history: "+oneLine(v.err.Error())))
	}
	if len(v.runs) == 0 {
		return append(out, emptyState("No recorded runs. R runs it now.")...)
	}
	now := m.now()
	tb := table{cols: []col{
		{title: "WHEN", max: 16},
		{title: "OUTCOME", max: 14},
		{title: "TRIGGER", max: 9, minWidth: 70},
		{title: "TOOK", max: 8},
		{title: "TRIES", max: 5, minWidth: 90},
		{title: "POSTS", max: 5, minWidth: 80},
		{title: "THREAD", flex: true, min: 12, minWidth: 100, cutLeft: true},
	}}
	for _, r := range v.runs {
		at := r.StartedAt
		if r.ScheduledFor != nil {
			at = *r.ScheduledFor
		}
		posts := cs("—", dim)
		if len(r.Posts) > 0 {
			posts = c(fmt.Sprint(len(r.Posts)))
		}
		tb.rows = append(tb.rows, []cell{c(localTime(at)), runOutcome(r.Outcome), cs(r.Trigger, dim), cs(runTook(r), dim),
			cs(fmt.Sprint(r.Attempts), dim), posts, cs(orDash(str(r.ThreadID)), dim)})
	}
	var detail []string
	if i := v.list.selected; i < len(v.runs) {
		detail = jobRunDetail(v.runs[i], width, now)
	}
	if c := t.confirm; c != nil {
		return listWithDetail(out, width, h, &tb, &v.list, jobConfirmLines(c, width), "Run "+c.job.Name+" now?")
	}
	return listWithDetail(out, width, h, &tb, &v.list, detail, "Selected run")
}

// jobSummary is the job's state in one line, above its history.
func jobSummary(j data.JobOverview, now time.Time) string {
	st := jobStatus(j)
	s := st.style.Render(st.text) + dim.Render(" · "+scheduleText(j.Schedule))
	if j.NextRunAt != nil {
		s += dim.Render(" · next ") + when(*j.NextRunAt, now)
	}
	return s
}

func runOutcome(outcome string) cell {
	if outcome == "succeeded" {
		return cs("✓ "+outcome, ok)
	}
	return cs("✗ "+outcome, bad)
}

// runTook is the run's wall time, or a dash when nothing ran.
func runTook(r data.JobRun) string {
	if r.Attempts == 0 {
		return "—"
	}
	start, err1 := time.Parse(time.RFC3339, r.StartedAt)
	end, err2 := time.Parse(time.RFC3339, r.FinishedAt)
	if err1 != nil || err2 != nil || end.Before(start) {
		return "—"
	}
	return span(end.Sub(start))
}

func jobRunDetail(r data.JobRun, width int, now time.Time) []string {
	o := runOutcome(r.Outcome)
	head := o.style.Render(r.Outcome) + dim.Render(" · "+r.Trigger+" · "+count(int(r.Attempts), "attempt", "attempts"))
	lines := []string{kv("Outcome", head)}
	if r.ScheduledFor != nil {
		lines = append(lines, kv("Scheduled", when(*r.ScheduledFor, now)))
	}
	if r.Attempts == 0 {
		lines = append(lines, kv("Recorded", when(r.FinishedAt, now)))
	} else {
		lines = append(lines, kv("Ran", when(r.StartedAt, now)+dim.Render(" · took "+runTook(r))))
	}
	if r.Error != nil {
		lines = append(lines, kv("Error", bad.Render(oneLine(*r.Error))))
	}
	if r.ThreadID != nil {
		lines = append(lines, kv("Thread", *r.ThreadID+dim.Render(" · ↵ opens it")))
	} else {
		lines = append(lines, kv("Thread", dim.Render("none: nothing ran")))
	}
	for i, p := range r.Posts {
		label := ""
		if i == 0 {
			label = "Posted"
		}
		where := p.TargetThreadID
		if p.URL != nil {
			where = *p.URL
		}
		text := localTime(p.TS) + " " + where
		if p.FileName != nil {
			text += dim.Render(" · file " + *p.FileName)
		}
		if n := p.UserMessagesAfter; n != nil {
			text += dim.Render(" · " + count(*n, "user message after", "user messages after"))
		}
		lines = append(lines, kv(label, text))
	}
	if r.RunID != nil {
		lines = append(lines, kv("Run id", dim.Render(*r.RunID)))
	}
	for i := range lines {
		lines[i] = fit(lines[i], width)
	}
	return lines
}

// jobConfirmLines say what a run now does before the user confirms it.
func jobConfirmLines(c *jobConfirm, width int) []string {
	j := c.job
	cmd := "zdx " + strings.Join(c.request(false).Args(), " ")
	lines := []string{
		kv("Command", cmd),
		kv("Runs in", tildePath(c.dir)+dim.Render(" (the scheduler's root)")),
	}
	if s := j.Settings; s != nil {
		lines = append(lines, kv("Agent", s.Model.Spec+dim.Render(" in ")+tildePath(s.Root.Path)))
	}
	lines = append(lines, kv("Effect", "starts the job's agent now; it may post to chats"))
	if c.once() {
		lines = append(lines,
			kv("", warn.Render("y consumes this once job: it will not run at run_at, and its file is archived")),
			kv("", dim.Render("k is a test run (--keep): the scheduled run stays")))
	} else {
		lines = append(lines, kv("", dim.Render("a manual run: the schedule does not change")))
	}
	lines = append(lines, kv("Output", dim.Render("a temp log file; the run goes on if you quit")))
	action := "y run now · esc cancel"
	if c.once() {
		action = "y run and consume · k test run · esc cancel"
	}
	switch {
	case c.err != nil:
		lines = append(lines, kv("Refused", bad.Render(oneLine(c.err.Error()))), "  "+dim.Render("esc back"))
	case c.starting:
		lines = append(lines, "  "+accent.Render("starting…"))
	default:
		lines = append(lines, "  "+accent.Render(action))
	}
	for i := range lines {
		lines[i] = fit(lines[i], width)
	}
	return lines
}
