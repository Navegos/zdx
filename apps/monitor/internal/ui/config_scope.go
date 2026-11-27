package ui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// scopePicker is the Config tab's scope list with a typed filter (`/`):
// the global config and each workspace, matched by name, path, or the
// file an edit writes.
type scopePicker struct {
	filter string
	list   listState
}

// matches are the indexes of the scopes the filter keeps, in order.
func (t *configTab) scopeMatches() []int {
	f := strings.ToLower(strings.TrimSpace(t.pick.filter))
	var out []int
	for i, s := range t.scopes {
		text := strings.ToLower(s.name + " " + s.root + " " + s.file)
		if s.global {
			text += " global"
		}
		if f == "" || strings.Contains(text, f) {
			out = append(out, i)
		}
	}
	return out
}

func (t *configTab) openScopePicker() {
	if len(t.scopes) == 0 {
		return
	}
	t.pick = &scopePicker{}
	t.pick.list.selected = t.index
}

func (t *configTab) scopeKey(msg tea.KeyPressMsg) tea.Cmd {
	p := t.pick
	matches := t.scopeMatches()
	switch key := msg.String(); key {
	case "esc":
		t.pick = nil
	case "enter":
		if p.list.selected < len(matches) {
			if i := matches[p.list.selected]; i != t.index {
				t.index, t.list = i, listState{}
			}
			t.pick = nil
		}
	case "up", "down", "pgup", "pgdown", "home", "end", "ctrl+u", "ctrl+d":
		p.list.key(key, len(matches), p.list.pageSize())
	case "backspace":
		if r := []rune(p.filter); len(r) > 0 {
			p.filter = string(r[:len(r)-1])
			p.list = listState{}
		}
	default:
		if msg.Text != "" {
			p.filter += msg.Text
			p.list = listState{}
		}
	}
	return nil
}

// scopeBox is the scope finder: each scope with its path, whether it is
// shown, current, or broken, and how many settings its own file sets.
func (m *Model) scopeBox(width int) []string {
	t := &m.config
	bw := min(width-6, 78)
	iw := bw - 4
	lines := []string{
		dim.Render("find  ") + accent.Render("/"+t.pick.filter+"▏") + dim.Render("   name, path, or file"),
		ruleStyle.Render(strings.Repeat("─", iw)),
	}
	matches := t.scopeMatches()
	if len(matches) == 0 {
		lines = append(lines, dim.Render("no scope matches"))
	} else {
		lefts, rights := make([]string, len(matches)), make([]string, len(matches))
		pathW := max(iw-14-18, 8)
		for n, i := range matches {
			s := &t.scopes[i]
			name, path := bold.Render(s.name), tildePath(s.root)
			if s.global {
				name, path = globalStyle.Render("global"), tildePath(s.file)
			}
			if ansi.StringWidth(path) > pathW {
				path = ansi.TruncateLeft(path, ansi.StringWidth(path)-pathW+1, "…")
			}
			lefts[n] = pad(fit(name, 13), 14) + dim.Render(path)
			mark := ""
			switch {
			case i == t.index:
				mark = accent.Render("shown")
			case s.current:
				mark = ok.Render("current")
			case s.err != nil:
				mark = bad.Render("error")
			}
			set := ""
			if s.err != nil {
				set = bad.Render("!")
			} else if c, known := s.setHereCount(); known {
				set = dim.Render(fmt.Sprintf("%d set", c))
			}
			rights[n] = pad(mark, 8) + strings.Repeat(" ", max(6-ansi.StringWidth(set), 0)) + set
		}
		lines = append(lines, listLines(lefts, rights, &t.pick.list, 8, iw)...)
	}
	lines = append(lines, "", keyStyle.Render("↑↓")+dim.Render(" move  ")+keyStyle.Render("↵")+dim.Render(" switch  ")+keyStyle.Render("esc")+dim.Render(" cancel"))
	return box(bold.Render("Scopes"), lines, bw)
}
