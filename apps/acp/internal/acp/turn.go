package acp

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
)

// outputEvery is how often a running command's output is sent again.
const outputEvery = 250 * time.Millisecond

// turnView turns one engine turn's agent events into ACP session updates.
type turnView struct {
	root   string
	update func(any)
	now    func() time.Time

	// The text of the assistant message being streamed, all of it sent.
	text string

	tools map[string]*toolState

	status        string // turn_finished status: completed, interrupted, failed
	failure       string
	outputLimited bool
	refused       bool
}

type toolState struct {
	name     string
	input    map[string]any
	output   strings.Builder
	lastSent time.Time
	// hidden: a todo_write call has no card while it runs; a success shows
	// as the plan, anything else as a card then.
	hidden bool
	rawIn  json.RawMessage
}

func newTurnView(root string, update func(any)) *turnView {
	return &turnView{root: root, update: update, now: time.Now, tools: map[string]*toolState{}}
}

func (v *turnView) chunk(kind, text string) {
	if text != "" {
		v.update(chunkUpdate{SessionUpdate: kind, Content: textBlock(text)})
	}
}

// completeText sends what the completed message adds to the streamed
// text (all of it when nothing streamed), and starts the next message.
func (v *turnView) completeText(final string) {
	if rest, ok := strings.CutPrefix(final, v.text); ok {
		v.chunk("agent_message_chunk", rest)
	}
	v.text = ""
}

func (v *turnView) tool(id, name string, input json.RawMessage) *toolState {
	t := v.tools[id]
	if t == nil {
		t = &toolState{name: name, hidden: isTodoTool(name), rawIn: input}
		v.tools[id] = t
		t.setInput(input)
		if t.hidden {
			return t
		}
		v.update(toolCall{
			SessionUpdate: "tool_call", ToolCallID: id, Title: toolTitle(name, t.input),
			Kind: toolKind(name), Status: statusPending,
			Locations: toolLocations(name, v.root, t.input), RawInput: rawInput(input),
		})
	}
	return t
}

func (t *toolState) setInput(raw json.RawMessage) {
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil && m != nil {
		t.input = m
	} else if t.input == nil {
		t.input = map[string]any{}
	}
}

// handle applies one agent event.
func (v *turnView) handle(ev chat.AgentEvent) {
	switch ev.Type {
	case "assistant_delta":
		v.text += ev.Text
		v.chunk("agent_message_chunk", ev.Text)
	case "assistant_completed":
		v.completeText(ev.Text)
	case "reasoning_delta":
		v.chunk("agent_thought_chunk", ev.Text)
	case "tool_requested":
		v.tool(ev.ID, ev.Name, ev.Input)
	case "tool_input_completed":
		t := v.tool(ev.ID, ev.Name, ev.Input)
		t.setInput(ev.Input)
		t.rawIn = ev.Input
		if t.hidden {
			return
		}
		v.update(toolCallUpdate{
			SessionUpdate: "tool_call_update", ToolCallID: ev.ID, Title: toolTitle(t.name, t.input),
			Locations: toolLocations(t.name, v.root, t.input), RawInput: rawInput(ev.Input),
		})
	case "tool_started":
		if v.tool(ev.ID, ev.Name, nil).hidden {
			return
		}
		v.update(toolCallUpdate{SessionUpdate: "tool_call_update", ToolCallID: ev.ID, Status: statusInProgress})
	case "tool_output_delta":
		t := v.tools[ev.ID]
		if t == nil {
			return
		}
		t.output.WriteString(ev.Chunk)
		if now := v.now(); now.Sub(t.lastSent) >= outputEvery {
			t.lastSent = now
			if content := commandOutput(t.output.String()); content != nil {
				v.update(toolCallUpdate{SessionUpdate: "tool_call_update", ToolCallID: ev.ID, Content: content})
			}
		}
	case "tool_completed":
		t := v.tools[ev.ID]
		if t == nil {
			t = v.tool(ev.ID, "tool", nil)
		}
		ok, data, code, msg := false, json.RawMessage(nil), "", ""
		if ev.Result != nil {
			ok, data = ev.Result.OK, ev.Result.Data
			if ev.Result.Error != nil {
				code, msg = ev.Result.Error.Code, ev.Result.Error.Message
			}
		}
		if t.hidden {
			if plan, isPlan := todoPlan(data); ok && isPlan {
				v.update(plan)
				return
			}
			// No list came back: show the call and why, as any other.
			content, status := toolResult(t.name, v.root, t.input, ok, data, code, msg)
			v.update(toolCall{
				SessionUpdate: "tool_call", ToolCallID: ev.ID, Title: toolTitle(t.name, t.input),
				Kind: toolKind(t.name), Status: status, RawInput: rawInput(t.rawIn), Content: content,
			})
			return
		}
		content, status := toolResult(t.name, v.root, t.input, ok, data, code, msg)
		v.update(toolCallUpdate{SessionUpdate: "tool_call_update", ToolCallID: ev.ID, Status: status, Content: content})
	case "notice":
		switch ev.Kind {
		case "output_limit":
			v.outputLimited = true
		case "refusal":
			v.refused = true
		}
	case "error":
		if v.failure == "" {
			v.failure = ev.Message
		}
	case "turn_finished":
		if ev.Status != nil {
			v.status = ev.Status.Status
			if ev.Status.Status == "failed" && ev.Status.Message != "" {
				v.failure = ev.Status.Message
			}
		}
	}
}

// stopReason is how the turn ended for ACP, or a failure message.
func (v *turnView) stopReason(cancelRequested bool) (string, string) {
	switch {
	case cancelRequested || v.status == "interrupted":
		return stopCancelled, ""
	case v.status == "failed":
		msg := v.failure
		if msg == "" {
			msg = "the turn failed"
		}
		return "", msg
	case v.refused:
		return stopRefusal, ""
	case v.outputLimited:
		return stopMaxTokens, ""
	}
	return stopEndTurn, ""
}
