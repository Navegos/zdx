package acp

import "encoding/json"

// ACP v1 wire types for the subset this agent uses
// (https://agentclientprotocol.com/protocol/v1, schema/v1/schema.json).
// Only the fields read or written here are declared; unknown fields of
// incoming messages are ignored.

// protocolVersion is the ACP version this agent speaks.
const protocolVersion = 1

type initializeParams struct {
	ProtocolVersion int `json:"protocolVersion"`
}

type implementation struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

type promptCapabilities struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio"`
	EmbeddedContext bool `json:"embeddedContext"`
}

type mcpCapabilities struct {
	HTTP bool `json:"http"`
	SSE  bool `json:"sse"`
}

type agentCapabilities struct {
	LoadSession         bool               `json:"loadSession"`
	PromptCapabilities  promptCapabilities `json:"promptCapabilities"`
	MCPCapabilities     mcpCapabilities    `json:"mcpCapabilities"`
	SessionCapabilities struct{}           `json:"sessionCapabilities"`
}

type initializeResult struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities agentCapabilities `json:"agentCapabilities"`
	AuthMethods       []struct{}        `json:"authMethods"`
	AgentInfo         implementation    `json:"agentInfo"`
}

type newSessionParams struct {
	CWD        string            `json:"cwd"`
	MCPServers []json.RawMessage `json:"mcpServers"`
}

type loadSessionParams struct {
	SessionID  string            `json:"sessionId"`
	CWD        string            `json:"cwd"`
	MCPServers []json.RawMessage `json:"mcpServers"`
}

type loadSessionResult struct {
	ConfigOptions []configOption `json:"configOptions,omitempty"`
}

type promptParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []contentBlock `json:"prompt"`
}

type promptResult struct {
	StopReason string `json:"stopReason"`
}

// Stop reasons.
const (
	stopEndTurn   = "end_turn"
	stopMaxTokens = "max_tokens"
	stopRefusal   = "refusal"
	stopCancelled = "cancelled"
)

type cancelParams struct {
	SessionID string `json:"sessionId"`
}

// contentBlock is a prompt or message content block. Incoming blocks may be
// text, resource_link, or resource (embedded context, read only as text).
type contentBlock struct {
	Type     string            `json:"type"`
	Text     string            `json:"text,omitempty"`
	URI      string            `json:"uri,omitempty"`
	Name     string            `json:"name,omitempty"`
	Resource *embeddedResource `json:"resource,omitempty"`
}

type embeddedResource struct {
	URI  string  `json:"uri"`
	Text *string `json:"text,omitempty"`
}

func textBlock(text string) contentBlock { return contentBlock{Type: "text", Text: text} }

type sessionNotification struct {
	SessionID string `json:"sessionId"`
	Update    any    `json:"update"`
}

type chunkUpdate struct {
	SessionUpdate string       `json:"sessionUpdate"`
	Content       contentBlock `json:"content"`
}

// Tool call kinds and statuses.
const (
	kindRead    = "read"
	kindEdit    = "edit"
	kindSearch  = "search"
	kindExecute = "execute"
	kindFetch   = "fetch"
	kindThink   = "think"
	kindOther   = "other"

	statusPending    = "pending"
	statusInProgress = "in_progress"
	statusCompleted  = "completed"
	statusFailed     = "failed"
)

type toolCallLocation struct {
	Path string  `json:"path"`
	Line *uint32 `json:"line,omitempty"`
}

// contentItem is a tool call content item holding one text block.
type contentItem struct {
	Type    string       `json:"type"`
	Content contentBlock `json:"content"`
}

func textContent(text string) contentItem {
	return contentItem{Type: "content", Content: textBlock(text)}
}

// diffContent is a diff; a nil old text means a new file. ACP's newText is
// required, oldText is nullable, so a new file sends oldText: null.
type diffContent struct {
	Type    string  `json:"type"`
	Path    string  `json:"path"`
	OldText *string `json:"oldText"`
	NewText string  `json:"newText"`
}

type toolCall struct {
	SessionUpdate string             `json:"sessionUpdate"`
	ToolCallID    string             `json:"toolCallId"`
	Title         string             `json:"title"`
	Kind          string             `json:"kind"`
	Status        string             `json:"status"`
	Locations     []toolCallLocation `json:"locations,omitempty"`
	RawInput      json.RawMessage    `json:"rawInput,omitempty"`
	Content       []any              `json:"content,omitempty"`
}

// toolCallUpdate changes only the fields it sets; content replaces the
// call's whole content list.
type toolCallUpdate struct {
	SessionUpdate string             `json:"sessionUpdate"`
	ToolCallID    string             `json:"toolCallId"`
	Title         string             `json:"title,omitempty"`
	Kind          string             `json:"kind,omitempty"`
	Status        string             `json:"status,omitempty"`
	Locations     []toolCallLocation `json:"locations,omitempty"`
	RawInput      json.RawMessage    `json:"rawInput,omitempty"`
	Content       []any              `json:"content,omitempty"`
}

type newSessionResult struct {
	SessionID     string         `json:"sessionId"`
	ConfigOptions []configOption `json:"configOptions,omitempty"`
}

// configOption is a select config option (the only kind sent: boolean
// options need a client capability). Options are grouped.
type configOption struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Description  string        `json:"description,omitempty"`
	Category     string        `json:"category,omitempty"`
	Type         string        `json:"type"`
	CurrentValue string        `json:"currentValue"`
	Options      []configGroup `json:"options"`
}

type configGroup struct {
	Group   string        `json:"group"`
	Name    string        `json:"name"`
	Options []configValue `json:"options"`
}

type configValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type setConfigOptionParams struct {
	SessionID string          `json:"sessionId"`
	ConfigID  string          `json:"configId"`
	Type      string          `json:"type,omitempty"`
	Value     json.RawMessage `json:"value"`
}

type setConfigOptionResult struct {
	ConfigOptions []configOption `json:"configOptions"`
}

type sessionInfoUpdate struct {
	SessionUpdate string `json:"sessionUpdate"`
	Title         string `json:"title"`
}

// usageUpdate is the context window: tokens in context now and the
// model's window. Cost is left out.
type usageUpdate struct {
	SessionUpdate string `json:"sessionUpdate"`
	Used          uint64 `json:"used"`
	Size          uint64 `json:"size"`
}
