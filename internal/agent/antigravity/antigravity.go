package antigravity

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName      = "antigravity"
	hookSubcommand = "hook antigravity"
	hookGroupKey   = "traceslice-agent-tracing"
)

// Adapter implements agent.TranscriptAdapter for Google Antigravity (App / CLI).
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests.
	HomeDir string
}

// New returns an Antigravity adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Name() string     { return AgentName }
func (a *Adapter) Mode() agent.Mode { return agent.ModeHookTranscript }

func (a *Adapter) homeDir() (string, error) {
	if a.HomeDir != "" {
		return a.HomeDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return home, nil
}

func (a *Adapter) hooksPath(opts agent.InstallOptions) (string, error) {
	if opts.Scope == "project" && opts.ProjectDir != "" {
		return filepath.Join(opts.ProjectDir, ".agents", "hooks.json"), nil
	}
	home, err := a.homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "config", "hooks.json"), nil
}

// Install registers PostInvocation and Stop command hooks in ~/.gemini/config/hooks.json
// (or <project>/.agents/hooks.json) while preserving all other hook definitions.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	path, err := a.hooksPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return agent.InstallResult{}, fmt.Errorf("create antigravity hooks dir: %w", err)
	}

	root, err := readJSONMap(path)
	if err != nil {
		return agent.InstallResult{}, err
	}

	cmd := fmt.Sprintf("%s %s", opts.BinaryPath, hookSubcommand)
	entry := map[string]any{
		"PostInvocation": []map[string]any{{
			"type":    "command",
			"command": cmd,
			"timeout": 5,
		}},
		"Stop": []map[string]any{{
			"type":    "command",
			"command": cmd,
			"timeout": 5,
		}},
	}
	root[hookGroupKey] = entry

	if err := writeJSONMap(path, root); err != nil {
		return agent.InstallResult{}, err
	}
	return agent.InstallResult{
		ConfigPath: path,
		Notes: []string{
			"Registered PostInvocation & Stop hooks in " + path,
			"You can also backfill any recent conversation immediately via: traceslice-agent-tracing sync antigravity",
		},
	}, nil
}

// Uninstall removes our hook group from hooks.json.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	path, err := a.hooksPath(opts)
	if err != nil {
		return err
	}
	root, err := readJSONMap(path)
	if err != nil {
		return err
	}
	delete(root, hookGroupKey)
	return writeJSONMap(path, root)
}

// Check verifies whether our hook group is registered in hooks.json.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	path, err := a.hooksPath(opts)
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	root, err := readJSONMap(path)
	if err != nil {
		return agent.CheckResult{ConfigPath: path, Detail: err.Error()}
	}
	if _, ok := root[hookGroupKey]; !ok {
		return agent.CheckResult{ConfigPath: path, Detail: "PostInvocation/Stop hooks not registered"}
	}
	return agent.CheckResult{Installed: true, ConfigPath: path, Detail: "PostInvocation/Stop hooks registered"}
}

// ParseHookStdin decodes Antigravity hook stdin JSON payload.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw struct {
		ConversationID string `json:"conversation_id"`
		SessionID      string `json:"session_id"`
		TranscriptPath string `json:"transcript_path"`
		CWD            string `json:"cwd"`
		Event          string `json:"event"`
		HookEventName  string `json:"hook_event_name"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse antigravity hook stdin: %w", err)
	}
	sid := raw.ConversationID
	if sid == "" {
		sid = raw.SessionID
	}
	evName := raw.Event
	if evName == "" {
		evName = raw.HookEventName
	}
	return agent.HookEvent{
		SessionID:      sid,
		TranscriptPath: raw.TranscriptPath,
		CWD:            raw.CWD,
		EventName:      evName,
	}, nil
}

// ResolveTranscript locates transcript_full.jsonl under ~/.gemini/antigravity/brain/<id>/.system_generated/logs/.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}
	home, err := a.homeDir()
	if err != nil {
		return "", err
	}

	roots := []string{
		filepath.Join(home, ".gemini", "antigravity", "brain"),
		filepath.Join(home, ".gemini", "antigravity-cli", "brain"),
	}

	if ev.SessionID != "" {
		for _, r := range roots {
			for _, name := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
				p := filepath.Join(r, ev.SessionID, ".system_generated", "logs", name)
				if _, err := os.Stat(p); err == nil {
					return p, nil
				}
			}
		}
	}

	var candidates []string
	for _, r := range roots {
		matches, _ := filepath.Glob(filepath.Join(r, "*", ".system_generated", "logs", "transcript_full.jsonl"))
		candidates = append(candidates, matches...)
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no antigravity transcript_full.jsonl found for conversation %q", ev.SessionID)
	}
	sort.Slice(candidates, func(i, j int) bool {
		ii, err1 := os.Stat(candidates[i])
		jj, err2 := os.Stat(candidates[j])
		if err1 != nil || err2 != nil {
			return candidates[i] > candidates[j]
		}
		return ii.ModTime().After(jj.ModTime())
	})
	return candidates[0], nil
}

// ParseTranscript parses Antigravity's transcript_full.jsonl into normalized IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open antigravity transcript %s: %w", path, err)
	}
	defer f.Close()

	sessionID := inferConversationID(path)

	var (
		turns           []ir.Turn
		cur             *ir.Turn
		turnIdx         int
		history         []ir.Message
		pendingToolIdxs []int // FIFO queue of ToolCalls awaiting GENERIC results
		lineNo          int
	)

	flushTurn := func() {
		if cur == nil {
			return
		}
		if cur.EndTime.IsZero() {
			cur.EndTime = cur.StartTime
		}
		turns = append(turns, *cur)
		cur = nil
		pendingToolIdxs = nil
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var rec agRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		ts := parseTimestamp(rec.CreatedAt)

		switch rec.Type {
		case "USER_INPUT":
			text := strings.TrimSpace(rec.Content)
			if text == "" {
				continue
			}
			flushTurn()
			turnIdx++
			turnID := fmt.Sprintf("step-%d", rec.StepIndex)
			if rec.StepIndex == 0 {
				turnID = fmt.Sprintf("turn-%d", turnIdx)
			}
			cur = &ir.Turn{
				AgentName:      AgentName,
				SessionID:      sessionID,
				TurnID:         turnID,
				Name:           "antigravity.turn",
				StartTime:      ts,
				EndTime:        ts,
				UserInput:      text,
				LastSourceLine: lineNo,
			}
			history = append(history, ir.Message{Role: "user", Content: text})

		case "PLANNER_RESPONSE":
			if cur == nil {
				turnIdx++
				cur = &ir.Turn{
					AgentName: AgentName,
					SessionID: sessionID,
					TurnID:    fmt.Sprintf("turn-%d", turnIdx),
					Name:      "antigravity.turn",
					StartTime: ts,
					EndTime:   ts,
				}
			}

			outMsg := ir.Message{
				Role:      "assistant",
				Content:   rec.Content,
				Reasoning: rec.Thinking,
			}
			finishReason := "stop"
			if len(rec.ToolCalls) > 0 {
				finishReason = "tool_calls"
			}

			for idx, tc := range rec.ToolCalls {
				callID := fmt.Sprintf("step-%d-tc-%d", rec.StepIndex, idx)
				argsStr := strings.TrimSpace(string(tc.Args))
				if argsStr == "null" {
					argsStr = ""
				}
				outMsg.ToolCalls = append(outMsg.ToolCalls, ir.MessageToolCall{
					ID:        callID,
					Name:      tc.Name,
					Arguments: argsStr,
				})
				cur.ToolCalls = append(cur.ToolCalls, ir.ToolCall{
					CallID:    callID,
					Name:      tc.Name,
					Arguments: argsStr,
					StartTime: ts,
					EndTime:   ts,
				})
				pendingToolIdxs = append(pendingToolIdxs, len(cur.ToolCalls)-1)
			}

			usage := ir.TokenUsage{
				Input:     rec.InputTokens,
				Output:    rec.OutputTokens,
				Total:     rec.InputTokens + rec.OutputTokens,
				CacheRead: rec.CacheReadTokens,
			}

			cur.LLMCalls = append(cur.LLMCalls, ir.LLMCall{
				ID:           fmt.Sprintf("step-%d", rec.StepIndex),
				Provider:     inferProvider(rec.Model),
				Model:        rec.Model,
				StartTime:    ts,
				EndTime:      ts,
				Input:        cloneMessages(history),
				Output:       []ir.Message{outMsg},
				Usage:        usage,
				FinishReason: finishReason,
			})
			history = append(history, outMsg)

			if strings.TrimSpace(rec.Content) != "" {
				cur.FinalOutput = rec.Content
			}
			if !ts.IsZero() {
				cur.EndTime = ts
			}
			cur.LastSourceLine = lineNo

		case "GENERIC":
			if cur == nil {
				continue
			}
			isErr := rec.ExitCode != nil && *rec.ExitCode != 0
			var callID string
			if len(pendingToolIdxs) > 0 {
				idx := pendingToolIdxs[0]
				pendingToolIdxs = pendingToolIdxs[1:]
				cur.ToolCalls[idx].Result = rec.Content
				cur.ToolCalls[idx].IsError = isErr
				if !ts.IsZero() {
					cur.ToolCalls[idx].EndTime = ts
				}
				callID = cur.ToolCalls[idx].CallID
			}
			history = append(history, ir.Message{
				Role:       "tool",
				ToolCallID: callID,
				Content:    rec.Content,
			})
			if !ts.IsZero() {
				cur.EndTime = ts
			}
			cur.LastSourceLine = lineNo

		case "ERROR_MESSAGE":
			if cur != nil && len(pendingToolIdxs) > 0 {
				idx := pendingToolIdxs[0]
				pendingToolIdxs = pendingToolIdxs[1:]
				cur.ToolCalls[idx].Result = rec.Error
				cur.ToolCalls[idx].IsError = true
				if !ts.IsZero() {
					cur.ToolCalls[idx].EndTime = ts
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan antigravity transcript %s: %w", path, err)
	}
	flushTurn()
	return turns, nil
}

type agRecord struct {
	Type            string       `json:"type"`
	StepIndex       int          `json:"step_index"`
	CreatedAt       string       `json:"created_at"`
	Content         string       `json:"content"`
	Thinking        string       `json:"thinking"`
	Model           string       `json:"model"`
	InputTokens     int64        `json:"input_tokens"`
	OutputTokens    int64        `json:"output_tokens"`
	CacheReadTokens int64        `json:"cache_read_tokens"`
	ToolCalls       []agToolCall `json:"tool_calls"`
	ExitCode        *int         `json:"exit_code"`
	Error           string       `json:"error"`
}

type agToolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

func inferConversationID(path string) string {
	// Expected: .../brain/<conversation_id>/.system_generated/logs/transcript_full.jsonl
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i := 0; i < len(parts)-1; i++ {
		if parts[i] == "brain" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return filepath.Base(filepath.Dir(path))
}

func inferProvider(model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "gemini") || strings.Contains(m, "google"):
		return "google"
	case strings.Contains(m, "claude") || strings.Contains(m, "anthropic"):
		return "anthropic"
	case strings.Contains(m, "gpt") || strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4"):
		return "openai"
	case strings.Contains(m, "deepseek"):
		return "deepseek"
	default:
		return "google"
	}
}

func parseTimestamp(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func cloneMessages(in []ir.Message) []ir.Message {
	if len(in) == 0 {
		return nil
	}
	out := make([]ir.Message, len(in))
	copy(out, in)
	return out
}

func readJSONMap(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func writeJSONMap(path string, m map[string]any) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
