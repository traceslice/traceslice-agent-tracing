package ir

import "time"

// Turn is the agent-agnostic intermediate representation of one user turn.
// One Turn maps to one TraceSlice trace whose root span has observation_type=AGENT.
type Turn struct {
	AgentName      string // e.g. "codex", "claude-code"
	AgentVersion   string
	SessionID      string
	TurnID         string // stable deduplication key within the transcript file
	Name           string // root span name
	CWD            string
	GitBranch      string
	StartTime      time.Time
	EndTime        time.Time
	UserInput      string // user prompt text for this turn
	FinalOutput    string // final assistant output text for this turn
	SystemPrompt   string // optional base/system instructions
	LLMCalls       []LLMCall
	ToolCalls      []ToolCall
	Metadata       map[string]string
	LastSourceLine int
}

// LLMCall represents one model inference call inside a turn.
type LLMCall struct {
	ID            string
	Provider      string // e.g. "openai", "anthropic"
	Model         string
	ResponseModel string
	StartTime     time.Time
	EndTime       time.Time
	Input         []Message
	Output        []Message
	Usage         TokenUsage
	FinishReason  string
	Reasoning     string
}

// TokenUsage uses inclusive semantics for Input and Output, matching OTel GenAI flat attributes:
// Input includes CacheRead + CacheWrite; Output includes Reasoning.
type TokenUsage struct {
	Input      int64
	Output     int64
	Total      int64
	CacheRead  int64
	CacheWrite int64
	Reasoning  int64
}

// ToolCall represents one tool or skill execution inside a turn.
type ToolCall struct {
	CallID    string
	Name      string
	SkillName string
	Arguments string // JSON string or raw text
	Result    string
	IsError   bool
	StartTime time.Time
	EndTime   time.Time
}

// Message is a normalized chat message used for gen_ai.input.messages / gen_ai.output.messages.
type Message struct {
	Role       string            `json:"role"`
	Content    string            `json:"content,omitempty"`
	ToolCallID string            `json:"tool_call_id,omitempty"`
	ToolCalls  []MessageToolCall `json:"tool_calls,omitempty"`
	Reasoning  string            `json:"reasoning,omitempty"`
}

// MessageToolCall describes a tool call emitted by an assistant message.
type MessageToolCall struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}
