package acp

import (
	"encoding/json"
	"strings"
)

// ZDX's todo list as an ACP plan. The todo_write tool's own result is the
// one source: every successful call returns the complete, validated list
// (`data.todos`), and that list replaces the plan. A failed call changes
// nothing; its error shows on its tool call card instead. The plan goes out
// as the v1 `plan` update, the one every client takes (`plan_update` needs
// the client's `plan` capability, which Zed 1.29.3 sends only behind a beta
// flag).

// isTodoTool reports the tool whose successful results are the plan.
func isTodoTool(name string) bool { return strings.EqualFold(name, "todo_write") }

type planEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

type planUpdate struct {
	SessionUpdate string      `json:"sessionUpdate"`
	Entries       []planEntry `json:"entries"`
}

// todoPlan is the plan a successful todo_write result sets, or false when
// the data holds no list. An empty list clears the plan.
//
// ZDX todos have no priority, so every entry is `medium`. ACP v1 has no
// status for a dropped item: an `abandoned` todo is closed (`completed`)
// with its label struck through and marked "(abandoned)", so it never
// reads as done.
func todoPlan(data json.RawMessage) (planUpdate, bool) {
	var result struct {
		Todos *[]struct {
			Content string `json:"content"`
			Status  string `json:"status"`
		} `json:"todos"`
	}
	if json.Unmarshal(data, &result) != nil || result.Todos == nil {
		return planUpdate{}, false
	}
	plan := planUpdate{SessionUpdate: "plan", Entries: []planEntry{}}
	for _, todo := range *result.Todos {
		entry := planEntry{Content: todo.Content, Priority: "medium", Status: todo.Status}
		switch todo.Status {
		case "pending", "in_progress", "completed":
		case "abandoned":
			entry.Content = "~~" + todo.Content + "~~ (abandoned)"
			entry.Status = statusCompleted
		default:
			entry.Status = "pending"
		}
		plan.Entries = append(plan.Entries, entry)
	}
	return plan, true
}
