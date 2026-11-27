package ui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	tea "charm.land/bubbletea/v2"

	"github.com/tallesborges/zdx/apps/monitor/internal/source"
)

const defaultLogLines = 2000

var logLevels = []string{"TRACE", "DEBUG", "INFO", "WARN", "ERROR"}

var (
	levelStyles = []lipgloss.Style{
		dim,
		lipgloss.NewStyle().Foreground(lipgloss.Blue),
		ok,
		warn,
		bad.Bold(true),
	}
	logSource = lipgloss.NewStyle().Foreground(lipgloss.Cyan)
)

// logEntry is one log record: a `tracing` line and the lines under it
// that do not start a record (multi-line messages, backtraces).
type logEntry struct {
	start, end int // lines[start:end]
	level      int // index in logLevels; -1 when the first line is not a record
	time       time.Time
	spans      []string
	target     string
	message    string // the first line after the target
}

type logsTab struct {
	files     []string
	fileIndex int
	file      string
	lines     []string
	entries   []logEntry
	visible   []int // entry indexes
	list      listState
	follow    bool
	minLevel  int // 0 = all
	query     string
	editing   bool
	editBuf   string
	stamp     source.LogStamp
	maxLines  int
	truncated bool
	loaded    bool
	// open shows the selected entry in full; resume turns following back
	// on when it closes, if it was on when it opened.
	open   bool
	resume bool
	scroll scrollState
}

// lineLevel reads the level of a `tracing` compact line
// (`2026-11-14T03:15:27.743524Z  INFO target: message`), or -1.
func lineLevel(line string) int {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return -1
	}
	for i, l := range logLevels {
		if fields[1] == l {
			return i
		}
	}
	return -1
}

// parseRecord reads a record's first line: time, level, spans, target,
// and message. ok is false for a line that does not start a record.
func parseRecord(line string) (e logEntry, ok bool) {
	e.level = lineLevel(line)
	if e.level < 0 {
		return logEntry{level: -1}, false
	}
	s := strings.TrimLeft(line, " ")
	stamp := strings.Fields(s)[0]
	if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
		e.time = t
	}
	s = strings.TrimLeft(s[len(stamp):], " ")
	s = strings.TrimLeft(s[len(logLevels[e.level]):], " ")
	e.spans, e.target, e.message = splitSource(s)
	return e, true
}

// splitSource splits `span: span: target: message`. The target is the
// last leading `word:` with a `::` path, else the first one.
func splitSource(s string) (spans []string, target, message string) {
	var heads []string
	var ends []int
	rest, at := s, 0
	for {
		i := strings.Index(rest, ": ")
		if i <= 0 || strings.ContainsAny(rest[:i], " \"") {
			break
		}
		heads = append(heads, rest[:i])
		at += i + 2
		ends = append(ends, at)
		rest = rest[i+2:]
	}
	t := -1
	for i, h := range heads {
		if strings.Contains(h, "::") {
			t = i
		}
	}
	if t < 0 && len(heads) > 0 {
		t = 0
	}
	if t < 0 {
		return nil, "", s
	}
	return heads[:t], heads[t], s[ends[t]:]
}

// logField is one `key=value` of a message.
type logField struct{ key, value string }

// splitFields splits a message into its text and the `key=value` fields
// `tracing` writes after it. Values may hold spaces; a field ends where
// the next ` key=` starts, outside quotes.
func splitFields(s string) (text string, fields []logField) {
	var starts []int
	quoted := false
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '"' && (i == 0 || s[i-1] != '\\'):
			quoted = !quoted
		case !quoted && (i == 0 || s[i-1] == ' ') && fieldKeyAt(s, i) > 0:
			starts = append(starts, i)
		}
	}
	if len(starts) == 0 {
		return s, nil
	}
	text = strings.TrimSpace(s[:starts[0]])
	for n, st := range starts {
		end := len(s)
		if n+1 < len(starts) {
			end = starts[n+1]
		}
		k := fieldKeyAt(s, st)
		fields = append(fields, logField{key: s[st : st+k], value: strings.TrimSpace(s[st+k+1 : end])})
	}
	return text, fields
}

// fieldKeyAt is the length of a `key` followed by `=` at i, or 0.
func fieldKeyAt(s string, i int) int {
	j := i
	for j < len(s) {
		ch := s[j]
		letter := ch == '_' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		if !letter && (j == i || !(ch == '.' || (ch >= '0' && ch <= '9'))) {
			break
		}
		j++
	}
	if j == i || j >= len(s) || s[j] != '=' {
		return 0
	}
	return j - i
}

func (t *logsTab) apply(v source.LogTail) {
	t.loaded = true
	t.files = v.Files
	t.file = v.File
	if v.Unchanged {
		return
	}
	keep := ""
	if e := t.selected(); e != nil {
		keep = t.lines[e.start]
	}
	t.stamp = v.Stamp
	t.lines = v.Lines
	t.truncated = v.Truncated
	t.entries = t.entries[:0]
	for i, l := range v.Lines {
		e, ok := parseRecord(l)
		if ok || len(t.entries) == 0 {
			e.start, e.end = i, i+1
			t.entries = append(t.entries, e)
			continue
		}
		t.entries[len(t.entries)-1].end = i + 1
	}
	t.recompute(keep)
}

// selected is the selected entry, or nil.
func (t *logsTab) selected() *logEntry {
	if t.list.selected < 0 || t.list.selected >= len(t.visible) {
		return nil
	}
	return &t.entries[t.visible[t.list.selected]]
}

// recompute filters entries by level and query. The selection stays on
// the entry whose first line is keep (or the bottom, while following).
func (t *logsTab) recompute(keep string) {
	t.visible = t.visible[:0]
	q := strings.ToLower(t.query)
	for i, e := range t.entries {
		if t.minLevel > 0 && e.level < t.minLevel {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(strings.Join(t.lines[e.start:e.end], "\n")), q) {
			continue
		}
		t.visible = append(t.visible, i)
	}
	if t.follow || keep == "" {
		if t.follow {
			t.list.selected = max(len(t.visible)-1, 0)
		}
		return
	}
	for j := len(t.visible) - 1; j >= 0; j-- {
		if t.lines[t.entries[t.visible[j]].start] == keep {
			t.list.selected = j
			return
		}
	}
	t.list.selected = min(t.list.selected, max(len(t.visible)-1, 0))
}

func (t *logsTab) refilter() {
	keep := ""
	if e := t.selected(); e != nil {
		keep = t.lines[e.start]
	}
	t.recompute(keep)
}

func (m *Model) logsKey(key string) tea.Cmd {
	t := &m.logs
	if t.open {
		t.entryKey(key, m.bodyHeight()-1)
		return nil
	}
	switch key {
	case "enter":
		if t.selected() != nil {
			t.open, t.resume, t.follow = true, t.follow, false
			t.scroll = scrollState{}
		}
		return nil
	case "l":
		t.minLevel = (t.minLevel + 1) % len(logLevels)
		t.refilter()
		return nil
	case "/":
		t.editing, t.editBuf = true, t.query
		return nil
	case "esc":
		t.minLevel, t.query = 0, ""
		t.refilter()
		return nil
	case "[", "]":
		next := t.fileIndex + 1 // older
		if key == "]" {
			next = t.fileIndex - 1
		}
		if next < 0 || next >= len(t.files) {
			return nil
		}
		t.fileIndex, t.stamp, t.follow = next, source.LogStamp{}, true
		m.invalidate(keyLogs)
		return m.refresh(m.now())
	case "end", "G":
		t.follow = true
		t.list.selected = max(len(t.visible)-1, 0)
		return nil
	}
	if t.list.key(key, len(t.visible), t.list.pageSize()) {
		t.follow = t.list.selected == len(t.visible)-1
	}
	return nil
}

// entryKey handles keys while one entry is open: scroll, step to the
// next or previous entry, close.
func (t *logsTab) entryKey(key string, h int) {
	switch key {
	case "esc", "enter", "backspace":
		t.open = false
		if t.resume {
			t.follow = true
			t.list.selected = max(len(t.visible)-1, 0)
		}
	case "n", "p":
		next := t.list.selected + 1
		if key == "p" {
			next = t.list.selected - 1
		}
		if next >= 0 && next < len(t.visible) {
			t.list.selected, t.resume = next, false
			t.scroll = scrollState{}
		}
	default:
		// The view clamps the offset to its line count when it renders.
		t.scroll.key(key, 1<<30, h)
	}
}

func (t *logsTab) editKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "enter":
		t.editing, t.query = false, t.editBuf
		t.refilter()
	case "esc":
		t.editing = false
	case "backspace":
		if r := []rune(t.editBuf); len(r) > 0 {
			t.editBuf = string(r[:len(r)-1])
		}
	default:
		if msg.Text != "" {
			t.editBuf += msg.Text
		}
	}
	return nil
}

func levelName(level int) string {
	if level < 0 {
		return ""
	}
	return logLevels[level]
}

func levelStyle(level int) lipgloss.Style {
	if level < 0 {
		return plainStyle
	}
	return levelStyles[level]
}

// messageStyle colors a warning or error message like its level, so they
// stand out while scanning.
func messageStyle(level int) lipgloss.Style {
	if level >= 3 {
		return levelStyles[level]
	}
	return plainStyle
}

// shortTarget fits a target path to w cells: leading path segments go
// first (`zdx_engine::core::agent` → `core::agent`), then the start.
func shortTarget(s string, w int) string {
	for ansi.StringWidth(s) > w {
		i := strings.Index(s, "::")
		if i < 0 {
			break
		}
		s = s[i+2:]
	}
	if n := ansi.StringWidth(s); n > w {
		return ansi.TruncateLeft(s, n-w+1, "…")
	}
	return s
}

// logTable is the list of entries from start to end, sized to width.
func (t *logsTab) logTable(start, end, width int) table {
	srcMax := min(30, max(8, width/5))
	srcW := ansi.StringWidth("SOURCE")
	for _, e := range t.entries {
		srcW = max(srcW, ansi.StringWidth(e.target))
	}
	srcW = min(srcW, srcMax)
	tb := table{cols: []col{{title: "TIME"}, {title: "LEVEL"}, {title: "SOURCE"}, {title: "MESSAGE"}}}
	tb.widths = []int{8, 5, srcW, max(width-2-8-5-srcW-3*colGap, 1)}
	for j := start; j < end; j++ {
		e := t.entries[t.visible[j]]
		ts := ""
		if !e.time.IsZero() {
			ts = e.time.Local().Format("15:04:05")
		}
		msg := e.message
		if e.level < 0 {
			msg = strings.TrimSpace(t.lines[e.start])
		}
		if extra := e.end - e.start - 1; extra > 0 {
			msg += dim.Render(fmt.Sprintf("  +%s", count(extra, "line", "lines")))
		}
		target := e.target
		tb.rows = append(tb.rows, []cell{
			c(ts),
			cs(levelName(e.level), levelStyle(e.level)),
			{text: target, style: logSource, shorten: func(w int) string { return shortTarget(target, w) }},
			cs(msg, messageStyle(e.level)),
		})
	}
	return tb
}

// entryLines show an entry in full: when, level, source, spans, the
// message, each field on its own line, and the lines under it. full adds
// the raw lines, since fields are read from free text.
func (t *logsTab) entryLines(e *logEntry, width int, now time.Time, full bool) []string {
	var out []string
	if e.level < 0 {
		for _, l := range t.lines[e.start:e.end] {
			for _, w := range wrapText(l, width-2) {
				out = append(out, "  "+w)
			}
		}
		return out
	}
	text, fields := splitFields(e.message)
	labelW := 9
	for _, f := range fields {
		labelW = max(labelW, min(ansi.StringWidth(f.key)+2, 20))
	}
	valueW := max(width-2-labelW, 10)
	add := func(label string, style lipgloss.Style, value string, valueStyle lipgloss.Style) {
		for i, w := range wrapText(value, valueW) {
			head := strings.Repeat(" ", labelW)
			if i == 0 {
				head = style.Render(pad(label, labelW))
			}
			out = append(out, "  "+head+valueStyle.Render(w))
		}
	}
	if !e.time.IsZero() {
		local := e.time.Local()
		out = append(out, "  "+dim.Render(pad("time", labelW))+local.Format("Mon 2 Jan 15:04:05.000")+dim.Render(" ("+relative(e.time, now)+")"))
	}
	out = append(out, "  "+dim.Render(pad("level", labelW))+levelStyle(e.level).Render(levelName(e.level)))
	if e.target != "" {
		add("source", dim, e.target, logSource)
	}
	if len(e.spans) > 0 {
		add("span", dim, strings.Join(e.spans, " › "), plainStyle)
	}
	if text != "" {
		add("message", dim, text, messageStyle(e.level))
	}
	for _, f := range fields {
		add(f.key, logSource, f.value, plainStyle)
	}
	if e.end-e.start > 1 {
		out = append(out, "")
		for _, l := range t.lines[e.start+1 : e.end] {
			for _, w := range wrapText(strings.TrimLeft(l, " "), width-4) {
				out = append(out, "    "+messageStyle(e.level).Render(w))
			}
		}
	}
	if full {
		out = append(out, "", rule("Raw", width))
		for _, l := range t.lines[e.start:e.end] {
			for _, w := range strings.Split(ansi.Hardwrap(l, max(width-2, 10), true), "\n") {
				out = append(out, "  "+dim.Render(w))
			}
		}
	}
	return out
}

func (m *Model) renderLogs(width, h int) []string {
	t := &m.logs
	if t.open {
		if e := t.selected(); e != nil {
			return m.renderLogEntry(e, width, h)
		}
		t.open = false
	}
	var meta []string
	if t.file != "" {
		meta = append(meta, t.file)
		if len(t.files) > 1 {
			meta[0] += fmt.Sprintf(" (%d of %d)", t.fileIndex+1, len(t.files))
		}
	}
	filter := "all levels"
	if t.minLevel > 0 {
		filter = logLevels[t.minLevel] + " and above"
	}
	meta = append(meta, filter)
	if t.query != "" {
		meta = append(meta, fmt.Sprintf("matching %q", t.query))
	}
	meta = append(meta, fmt.Sprintf("%d of %s", len(t.visible), count(len(t.entries), "entry", "entries")))
	if t.truncated {
		meta = append(meta, fmt.Sprintf("last %d lines only", t.maxLines))
	}
	title := sectionTitle("Logs", strings.Join(meta, " · "))
	if t.follow && t.loaded {
		title += "  " + ok.Render("● following")
	}
	out := []string{title}
	if t.editing {
		out = append(out, "  "+accent.Render("/"+t.editBuf+"▏")+dim.Render("  enter apply · esc cancel"))
	}
	if !t.loaded {
		return append(out, m.pending(keyLogs, "logs")...)
	}
	if len(t.files) == 0 {
		return append(out, emptyState("No zdx.log files in "+tildePath(source.LogDir(m.opts.Home))+".")...)
	}
	if len(t.visible) == 0 {
		return append(out, emptyState("No entry matches the filter. esc clears it.")...)
	}
	e := t.selected()
	var detail []string
	if e != nil {
		detail = t.entryLines(e, width, m.now(), false)
	}
	listH, detailH := stack(h-len(out), len(t.visible)+1, len(detail))
	start, end := t.list.window(len(t.visible), max(listH-1, 1))
	tb := t.logTable(start, end, width)
	out = append(out, tb.header())
	for i := range tb.rows {
		out = append(out, tb.row(i, start+i == t.list.selected, width))
	}
	if detailH > 1 {
		out = append(out, "", rule("Selected entry", width))
		n := detailH - 1
		if len(detail) > n {
			more := len(detail) - n + 1
			detail = append(detail[:n-1:n-1], "  "+dim.Render(fmt.Sprintf("… %s · ↵ opens the full entry", count(more, "more line", "more lines"))))
		}
		out = append(out, detail...)
	}
	return out
}

// renderLogEntry is one entry in full, scrolled; the list keeps its
// place behind it.
func (m *Model) renderLogEntry(e *logEntry, width, h int) []string {
	t := &m.logs
	head := fmt.Sprintf("entry %d of %d", t.list.selected+1, len(t.visible))
	if t.file != "" {
		head += " · " + t.file
	}
	out := []string{sectionTitle("Log entry", head)}
	body := t.entryLines(e, width, m.now(), true)
	rows := max(h-len(out), 1)
	t.scroll.clamp(len(body), rows)
	return append(out, body[t.scroll.offset:min(t.scroll.offset+rows, len(body))]...)
}
