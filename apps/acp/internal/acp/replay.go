package acp

import (
	"encoding/json"

	"github.com/tallesborges/zdx/apps/shared/transcript"
)

// replayUpdates is a saved thread's history as session updates, in thread
// order, for session/load. It shows what the engine stored and runs
// nothing: user and assistant messages, readable reasoning, and each tool
// call once with its final status and content, rendered as the live turn
// renders it. A call with no stored result (an interrupted turn) shows as
// failed. Usage, notices, and interruption markers are left out.
//
// A successful todo_write call is no card, as live; the list the last one
// set comes once, as the plan, after the history (none when it was
// cleared, or no call succeeded).
func replayUpdates(root string, items []transcript.Activity) []any {
	results := map[string]transcript.Activity{}
	for _, item := range items {
		if item.Type == "tool_result" && item.ToolUseID != "" {
			results[item.ToolUseID] = item
		}
	}
	var out []any
	var plan *planUpdate
	for _, item := range items {
		switch item.Type {
		case "message":
			kind := map[string]string{"user": "user_message_chunk", "assistant": "agent_message_chunk"}[item.Role]
			if kind != "" && item.Text != "" {
				out = append(out, chunkUpdate{SessionUpdate: kind, Content: textBlock(item.Text)})
			}
		case "reasoning":
			if !item.Redacted && item.Text != "" {
				out = append(out, chunkUpdate{SessionUpdate: "agent_thought_chunk", Content: textBlock(item.Text)})
			}
		case "tool_use":
			if isTodoTool(item.Name) {
				if p, ok := replayedPlan(results[item.ID]); ok {
					plan = &p
					continue
				}
			}
			out = append(out, replayToolCall(root, item, results))
		}
	}
	if plan != nil && len(plan.Entries) > 0 {
		out = append(out, *plan)
	}
	return out
}

// replayedPlan is the plan a stored successful todo_write result set.
func replayedPlan(result transcript.Activity) (planUpdate, bool) {
	if result.Type == "" || (result.OK != nil && !*result.OK) {
		return planUpdate{}, false
	}
	var envelope struct {
		OK   bool            `json:"ok"`
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(result.Output, &envelope) != nil || !envelope.OK {
		return planUpdate{}, false
	}
	return todoPlan(envelope.Data)
}

func replayToolCall(root string, use transcript.Activity, results map[string]transcript.Activity) toolCall {
	t := &toolState{name: use.Name}
	t.setInput(use.Input)
	call := toolCall{
		SessionUpdate: "tool_call", ToolCallID: use.ID, Title: toolTitle(t.name, t.input),
		Kind: toolKind(t.name), Locations: toolLocations(t.name, root, t.input), RawInput: rawInput(use.Input),
	}
	result, ok := results[use.ID]
	if !ok {
		call.Status = statusFailed
		call.Content = []any{textContent("Interrupted")}
		return call
	}
	var envelope struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(result.Output, &envelope)
	if result.OK != nil {
		envelope.OK = *result.OK
	}
	code, message := "", ""
	if envelope.Error != nil {
		code, message = envelope.Error.Code, envelope.Error.Message
	}
	call.Content, call.Status = toolResult(t.name, root, t.input, envelope.OK, envelope.Data, code, message)
	return call
}
