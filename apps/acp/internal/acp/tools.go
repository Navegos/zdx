package acp

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
)

// How the adapter shows ZDX tool calls in an ACP client. It reads only what
// the engine's events carry (tool name, input, output envelope); the engine
// decides what each tool does.

const (
	// maxOutputText is the tail of command output a tool call shows.
	maxOutputText = 32 << 10
	// maxDataText is the head of other tool output a tool call shows.
	maxDataText = 8 << 10
	// maxRawInput bounds rawInput; a larger input (a big write) is left out.
	maxRawInput = 64 << 10
)

func toolKind(name string) string {
	switch strings.ToLower(name) {
	case "read", "read_thread", "skill":
		return kindRead
	case "edit", "write", "apply_patch":
		return kindEdit
	case "grep", "glob", "thread_search", "memory_search":
		return kindSearch
	case "bash", "skill_exec":
		return kindExecute
	case "web_search", "fetch_webpage", "gh_api":
		return kindFetch
	case "todo_write":
		return kindThink
	}
	return kindOther
}

func inputString(input map[string]any, key string) string {
	s, _ := input[key].(string)
	return s
}

func inputPath(input map[string]any) string {
	if p := inputString(input, "file_path"); p != "" {
		return p
	}
	return inputString(input, "path")
}

func firstLine(s string, limit int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit]) + "…"
	}
	return s
}

func toolTitle(name string, input map[string]any) string {
	lower := strings.ToLower(name)
	switch lower {
	case "bash":
		if cmd := commandTitle(inputString(input, "command")); cmd != "" {
			return cmd
		}
	case "read", "write", "edit":
		if p := inputPath(input); p != "" {
			verb := map[string]string{"read": "Read", "write": "Write", "edit": "Edit"}[lower]
			return verb + " " + p
		}
	case "apply_patch":
		return "Apply patch"
	case "grep", "glob":
		if p := firstLine(inputString(input, "pattern"), 80); p != "" {
			return strings.ToUpper(lower[:1]) + lower[1:] + " " + p
		}
	case "fetch_webpage":
		if u := inputString(input, "url"); u != "" {
			return "Fetch " + firstLine(u, 120)
		}
	case "invoke_subagent":
		if a := inputString(input, "subagent"); a != "" {
			return "Subagent " + a
		}
	}
	return name
}

// absPath resolves a tool path against the session root the way a plain
// path resolves in the tool. Paths with `$VAR` or `~` are left out: the
// engine expands them with its own environment.
func absPath(root, p string) string {
	if p == "" || strings.HasPrefix(p, "$") || strings.HasPrefix(p, "~") {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(root, p)
}

func toolLocations(name, root string, input map[string]any) []toolCallLocation {
	switch strings.ToLower(name) {
	case "read", "write", "edit":
	default:
		return nil
	}
	path := absPath(root, inputPath(input))
	if path == "" {
		return nil
	}
	loc := toolCallLocation{Path: path}
	if off, ok := input["offset"].(float64); ok && off >= 1 {
		line := uint32(off)
		loc.Line = &line
	}
	return []toolCallLocation{loc}
}

func rawInput(input json.RawMessage) json.RawMessage {
	if len(input) == 0 || len(input) > maxRawInput || string(input) == "null" {
		return nil
	}
	return input
}

// fenced puts text in a code block whose fence is longer than any backtick
// run inside it.
func fenced(lang, text string) string {
	fence := "```"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	return fence + lang + "\n" + strings.TrimRight(text, "\n") + "\n" + fence
}

func tail(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := len(s) - limit
	for cut < len(s) && (s[cut]&0xC0) == 0x80 {
		cut++
	}
	return "…" + s[cut:]
}

func head(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

// commandTitle is a command as an execute card's title: the whole
// command, unchanged but for surrounding blank space. Zed shows an execute
// title as plain text (no Markdown, line breaks kept), its copy button
// copies it, and an execute card has no other place that shows the
// command, so a shortened title would leave no way to read or copy it.
func commandTitle(command string) string { return strings.TrimSpace(command) }

// commandOutput is what a running or finished command printed.
func commandOutput(output string) []any {
	if strings.TrimSpace(output) == "" {
		return nil
	}
	return []any{textContent(fenced("", tail(output, maxOutputText)))}
}

// toolResult is the content and status of a finished call.
func toolResult(name, root string, input map[string]any, ok bool, data json.RawMessage, errCode, errMessage string) ([]any, string) {
	if !ok {
		if errCode == "canceled" {
			return []any{textContent("Canceled")}, statusFailed
		}
		msg := errMessage
		if msg == "" {
			msg = errCode
		}
		return []any{textContent(msg)}, statusFailed
	}
	var fields map[string]any
	_ = json.Unmarshal(data, &fields)
	switch strings.ToLower(name) {
	case "bash":
		if id, _ := fields["bg_id"].(string); id != "" {
			return []any{textContent("Running in the background as `" + id + "`")}, statusCompleted
		}
		out := inputString(fields, "stdout")
		if errText := inputString(fields, "stderr"); errText != "" {
			if out != "" && !strings.HasSuffix(out, "\n") {
				out += "\n"
			}
			out += errText
		}
		content := commandOutput(out)
		status := statusCompleted
		if code, isNum := fields["exit_code"].(float64); isNum && code != 0 {
			status = statusFailed
			content = append(content, textContent(fmt.Sprintf("exit %d", int(code))))
		}
		if timedOut, _ := fields["timed_out"].(bool); timedOut {
			status = statusFailed
			content = append(content, textContent("timed out"))
		}
		return content, status
	case "edit":
		if path := absPath(root, inputPath(input)); path != "" {
			old := inputString(input, "old_string")
			return []any{diffContent{Type: "diff", Path: path, OldText: &old, NewText: inputString(input, "new_string")}}, statusCompleted
		}
	case "write":
		path := absPath(root, inputPath(input))
		if created, _ := fields["created"].(bool); created && path != "" {
			return []any{diffContent{Type: "diff", Path: path, NewText: inputString(input, "content")}}, statusCompleted
		}
		if bytes, isNum := fields["bytes"].(float64); isNum {
			return []any{textContent(fmt.Sprintf("Wrote %d bytes", int(bytes)))}, statusCompleted
		}
		return nil, statusCompleted
	case "apply_patch":
		if patch := inputString(input, "patch"); patch != "" {
			return []any{textContent(fenced("diff", head(patch, maxDataText)))}, statusCompleted
		}
	case "read":
		// The location points at the file; its text stays out of the card.
		return nil, statusCompleted
	}
	return dataContent(data), statusCompleted
}

func dataContent(data json.RawMessage) []any {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	var s string
	if json.Unmarshal(data, &s) == nil {
		return []any{textContent(head(s, maxDataText))}
	}
	var pretty strings.Builder
	enc := json.NewEncoder(&pretty)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	var v any
	if json.Unmarshal(data, &v) != nil || enc.Encode(v) != nil {
		return nil
	}
	return []any{textContent(fenced("json", head(pretty.String(), maxDataText)))}
}
