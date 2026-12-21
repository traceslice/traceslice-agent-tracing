package claudecode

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
	AgentName      = "claude-code"
	hookSubcommand = "hook claude-code"
)

// Adapter implements agent.Adapter for Claude Code CLI.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests.
	HomeDir string
}

// New returns a Claude Code adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Name() string     { return AgentName }
func (a *Adapter) Mode() agent.Mode { return agent.ModeHookTranscript }

func (a *Adapter) settingsPath(opts agent.InstallOptions) (string, error) {
	if opts.Scope == "project" && opts.ProjectDir != "" {
		return filepath.Join(opts.ProjectDir, ".claude", "settings.json"), nil
	}
	home := a.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
	}
	return filepath.Join(home, ".claude", "settings.json"), nil
}

// Install registers a Stop command hook in ~/.claude/settings.json without altering other settings.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	path, err := a.settingsPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return agent.InstallResult{}, fmt.Errorf("create claude dir: %w", err)
	}

	cmd := fmt.Sprintf("%s %s", opts.BinaryPath, hookSubcommand)
	if err := upsertStopHook(path, cmd); err != nil {
		return agent.InstallResult{}, err
	}

	return agent.InstallResult{
		ConfigPath: path,
		Notes: []string{
			"Registered Stop hook in " + path,
		},
	}, nil
}

// Uninstall removes our Stop command hook from settings.json.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	path, err := a.settingsPath(opts)
	if err != nil {
		return err
	}
	return removeStopHook(path)
}

// Check verifies whether settings.json contains our Stop hook.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	path, err := a.settingsPath(opts)
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	ok, err := hasStopHook(path)
	if err != nil {
		return agent.CheckResult{ConfigPath: path, Detail: err.Error()}
	}
	if !ok {
		return agent.CheckResult{ConfigPath: path, Detail: "Stop hook not registered"}
	}
	return agent.CheckResult{Installed: true, ConfigPath: path, Detail: "Stop hook registered"}
}

// ParseHookStdin decodes Claude Code's Stop hook JSON payload from stdin.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw struct {
		SessionID      string `json:"session_id"`
		TranscriptPath string `json:"transcript_path"`
		CWD            string `json:"cwd"`
		HookEventName  string `json:"hook_event_name"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse claude-code hook stdin: %w", err)
	}
	return agent.HookEvent{
		SessionID:      raw.SessionID,
		TranscriptPath: raw.TranscriptPath,
		CWD:            raw.CWD,
		EventName:      raw.HookEventName,
	}, nil
}

// ResolveTranscript locates the Claude Code session JSONL file.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}
	home := a.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", err
		}
	}
	root := filepath.Join(home, ".claude", "projects")
	var candidates []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
			return nil
		}
		if strings.Contains(p, string(filepath.Separator)+"subagents"+string(filepath.Separator)) {
			return nil
		}
		if ev.SessionID == "" || strings.Contains(filepath.Base(p), ev.SessionID) {
			candidates = append(candidates, p)
		}
		return nil
	})
	if len(candidates) == 0 {
		return "", fmt.Errorf("no claude-code session jsonl found for session %q", ev.SessionID)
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

// ParseTranscript parses a Claude Code session JSONL file into normalized IR turns.
// Multiple streamed assistant entries sharing the same message.id are merged into one LLMCall,
// and Anthropic's additive input_tokens are converted to OTel GenAI inclusive semantics.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open claude transcript %s: %w", path, err)
	}
	defer f.Close()

	var (
		turns        []ir.Turn
		cur          *ir.Turn
		turnIdx      int
		llmByMsgID   = map[string]int{} // message.id -> index in cur.LLMCalls
		toolByCallID = map[string]int{} // tool_use.id -> index in cur.ToolCalls
		history      []ir.Message
		lineNo       int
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
		llmByMsgID = map[string]int{}
		toolByCallID = map[string]int{}
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var rec claudeRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec.IsSidechain {
			continue
		}
		ts := parseTimestamp(rec.Timestamp)

		switch rec.Type {
		case "user":
			if rec.IsMeta || rec.Message == nil {
				continue
			}
			text, toolResults := parseUserContent(rec.Message.Content)
			if len(toolResults) > 0 && cur != nil {
				for _, tr := range toolResults {
					if idx, ok := toolByCallID[tr.ToolUseID]; ok {
						cur.ToolCalls[idx].Result = tr.Content
						cur.ToolCalls[idx].IsError = tr.IsError
						if !ts.IsZero() {
							cur.ToolCalls[idx].EndTime = ts
						}
					}
					history = append(history, ir.Message{
						Role:       "tool",
						ToolCallID: tr.ToolUseID,
						Content:    tr.Content,
					})
				}
				if !ts.IsZero() {
					cur.EndTime = ts
				}
				cur.LastSourceLine = lineNo
				continue
			}

			if strings.TrimSpace(text) == "" {
				continue
			}

			flushTurn()
			turnIdx++
			turnID := rec.UUID
			if turnID == "" {
				turnID = fmt.Sprintf("turn-%d", turnIdx)
			}
			sid := rec.SessionID
			if sid == "" {
				sid = rec.SessionIDSnake
			}
			cur = &ir.Turn{
				AgentName:      AgentName,
				AgentVersion:   rec.Version,
				SessionID:      sid,
				TurnID:         turnID,
				Name:           "claude-code.turn",
				CWD:            rec.CWD,
				GitBranch:      rec.GitBranch,
				StartTime:      ts,
				EndTime:        ts,
				UserInput:      text,
				LastSourceLine: lineNo,
			}
			history = append(history, ir.Message{Role: "user", Content: text})

		case "assistant":
			if rec.Message == nil {
				continue
			}
			if cur == nil {
				turnIdx++
				sid := rec.SessionID
				if sid == "" {
					sid = rec.SessionIDSnake
				}
				cur = &ir.Turn{
					AgentName:    AgentName,
					AgentVersion: rec.Version,
					SessionID:    sid,
					TurnID:       fmt.Sprintf("turn-%d", turnIdx),
					Name:         "claude-code.turn",
					CWD:          rec.CWD,
					GitBranch:    rec.GitBranch,
					StartTime:    ts,
					EndTime:      ts,
				}
			}

			text, thinking, toolUses := parseAssistantContent(rec.Message.Content)
			msgID := rec.Message.ID
			if msgID == "" {
				msgID = rec.RequestID
			}
			if msgID == "" {
				msgID = fmt.Sprintf("msg-%d", lineNo)
			}

			callIdx, exists := llmByMsgID[msgID]
			if !exists {
				cur.LLMCalls = append(cur.LLMCalls, ir.LLMCall{
					ID:        msgID,
					Provider:  "anthropic",
					Model:     rec.Message.Model,
					StartTime: ts,
					EndTime:   ts,
					Input:     cloneMessages(history),
				})
				callIdx = len(cur.LLMCalls) - 1
				llmByMsgID[msgID] = callIdx
			}

			call := &cur.LLMCalls[callIdx]
			if rec.Message.Model != "" {
				call.Model = rec.Message.Model
			}
			if !ts.IsZero() {
				if call.StartTime.IsZero() || ts.Before(call.StartTime) {
					call.StartTime = ts
				}
				if ts.After(call.EndTime) {
					call.EndTime = ts
				}
			}
			if rec.Message.StopReason != "" {
				call.FinishReason = normalizeStopReason(rec.Message.StopReason)
			}
			if rec.Message.Usage != nil {
				u := rec.Message.Usage
				// Anthropic usage.input_tokens is additive (excludes cache read/write).
				// Convert to OTel GenAI inclusive semantics for TraceSlice.
				inclusiveIn := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
				call.Usage = ir.TokenUsage{
					Input:      inclusiveIn,
					Output:     u.OutputTokens,
					Total:      inclusiveIn + u.OutputTokens,
					CacheRead:  u.CacheReadInputTokens,
					CacheWrite: u.CacheCreationInputTokens,
				}
			}

			if len(call.Output) == 0 {
				call.Output = []ir.Message{{Role: "assistant"}}
			}
			outMsg := &call.Output[0]
			if text != "" {
				if outMsg.Content != "" {
					outMsg.Content += "\n"
				}
				outMsg.Content += text
				cur.FinalOutput = outMsg.Content
			}
			if thinking != "" {
				if outMsg.Reasoning != "" {
					outMsg.Reasoning += "\n"
				}
				outMsg.Reasoning += thinking
			}
			for _, tu := range toolUses {
				outMsg.ToolCalls = append(outMsg.ToolCalls, ir.MessageToolCall{
					ID:        tu.ID,
					Name:      tu.Name,
					Arguments: tu.Arguments,
				})
				if _, seen := toolByCallID[tu.ID]; !seen {
					skillName := ""
					if tu.Name == "Skill" {
						skillName = extractSkillName(tu.Arguments)
					}
					cur.ToolCalls = append(cur.ToolCalls, ir.ToolCall{
						CallID:    tu.ID,
						Name:      tu.Name,
						SkillName: skillName,
						Arguments: tu.Arguments,
						StartTime: ts,
						EndTime:   ts,
					})
					if tu.ID != "" {
						toolByCallID[tu.ID] = len(cur.ToolCalls) - 1
					}
				}
			}

			if !exists {
				history = append(history, *outMsg)
			} else if len(history) > 0 && history[len(history)-1].Role == "assistant" {
				history[len(history)-1] = *outMsg
			}

			if !ts.IsZero() {
				cur.EndTime = ts
			}
			cur.LastSourceLine = lineNo
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan claude transcript %s: %w", path, err)
	}
	flushTurn()
	return turns, nil
}

// --- JSONL schema types ---

type claudeRecord struct {
	Type           string         `json:"type"`
	UUID           string         `json:"uuid"`
	SessionID      string         `json:"sessionId"`
	SessionIDSnake string         `json:"session_id"`
	Timestamp      string         `json:"timestamp"`
	CWD            string         `json:"cwd"`
	GitBranch      string         `json:"gitBranch"`
	Version        string         `json:"version"`
	RequestID      string         `json:"requestId"`
	IsMeta         bool           `json:"isMeta"`
	IsSidechain    bool           `json:"isSidechain"`
	Message        *claudeMessage `json:"message"`
}

type claudeMessage struct {
	ID         string          `json:"id"`
	Model      string          `json:"model"`
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	StopReason string          `json:"stop_reason"`
	Usage      *claudeUsage    `json:"usage"`
}

type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

type parsedToolResult struct {
	ToolUseID string
	Content   string
	IsError   bool
}

type parsedToolUse struct {
	ID        string
	Name      string
	Arguments string
}

func parseUserContent(raw json.RawMessage) (string, []parsedToolResult) {
	if len(raw) == 0 {
		return "", nil
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return asStr, nil
	}
	var blocks []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
		IsError   bool            `json:"is_error"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return "", nil
	}
	var texts []string
	var results []parsedToolResult
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				texts = append(texts, b.Text)
			}
		case "tool_result":
			results = append(results, parsedToolResult{
				ToolUseID: b.ToolUseID,
				Content:   flattenRawContent(b.Content),
				IsError:   b.IsError,
			})
		}
	}
	return strings.Join(texts, "\n"), results
}

func parseAssistantContent(raw json.RawMessage) (string, string, []parsedToolUse) {
	if len(raw) == 0 {
		return "", "", nil
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return asStr, "", nil
	}
	var blocks []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Thinking string          `json:"thinking"`
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return "", "", nil
	}
	var texts, thinkings []string
	var toolUses []parsedToolUse
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				texts = append(texts, b.Text)
			}
		case "thinking":
			if strings.TrimSpace(b.Thinking) != "" {
				thinkings = append(thinkings, b.Thinking)
			}
		case "tool_use":
			args := strings.TrimSpace(string(b.Input))
			if args == "null" {
				args = ""
			}
			toolUses = append(toolUses, parsedToolUse{
				ID:        b.ID,
				Name:      b.Name,
				Arguments: args,
			})
		}
	}
	return strings.Join(texts, "\n"), strings.Join(thinkings, "\n"), toolUses
}

func flattenRawContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil && len(blocks) > 0 {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return strings.TrimSpace(string(raw))
}

func extractSkillName(argsJSON string) string {
	var m map[string]any
	if json.Unmarshal([]byte(argsJSON), &m) != nil {
		return ""
	}
	for _, k := range []string{"skill", "name"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func normalizeStopReason(r string) string {
	switch r {
	case "end_turn":
		return "stop"
	case "tool_use":
		return "tool_calls"
	default:
		return r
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

// --- settings.json helpers ---

type hookCommand struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

type hookGroup struct {
	Matcher string        `json:"matcher,omitempty"`
	Hooks   []hookCommand `json:"hooks"`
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

func upsertStopHook(settingsPath, cmd string) error {
	root, err := readJSONMap(settingsPath)
	if err != nil {
		return err
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		hooksMap = map[string]any{}
	}

	groups := decodeHookGroups(hooksMap["Stop"])
	updated := false
	for i := range groups {
		for j := range groups[i].Hooks {
			if strings.Contains(groups[i].Hooks[j].Command, hookSubcommand) {
				groups[i].Hooks[j].Command = cmd
				updated = true
			}
		}
	}
	if !updated {
		groups = append(groups, hookGroup{
			Hooks: []hookCommand{{Type: "command", Command: cmd}},
		})
	}
	hooksMap["Stop"] = groups
	root["hooks"] = hooksMap
	return writeJSONMap(settingsPath, root)
}

func removeStopHook(settingsPath string) error {
	root, err := readJSONMap(settingsPath)
	if err != nil {
		return err
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		return nil
	}
	groups := decodeHookGroups(hooksMap["Stop"])
	var kept []hookGroup
	for _, g := range groups {
		var hkept []hookCommand
		for _, h := range g.Hooks {
			if !strings.Contains(h.Command, hookSubcommand) {
				hkept = append(hkept, h)
			}
		}
		if len(hkept) > 0 {
			g.Hooks = hkept
			kept = append(kept, g)
		}
	}
	if len(kept) == 0 {
		delete(hooksMap, "Stop")
	} else {
		hooksMap["Stop"] = kept
	}
	if len(hooksMap) == 0 {
		delete(root, "hooks")
	} else {
		root["hooks"] = hooksMap
	}
	return writeJSONMap(settingsPath, root)
}

func hasStopHook(settingsPath string) (bool, error) {
	root, err := readJSONMap(settingsPath)
	if err != nil {
		return false, err
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		return false, nil
	}
	for _, g := range decodeHookGroups(hooksMap["Stop"]) {
		for _, h := range g.Hooks {
			if strings.Contains(h.Command, hookSubcommand) {
				return true, nil
			}
		}
	}
	return false, nil
}

func decodeHookGroups(v any) []hookGroup {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var groups []hookGroup
	if err := json.Unmarshal(b, &groups); err != nil {
		return nil
	}
	return groups
}
