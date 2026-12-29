package claudecode

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName       = "claude-code"
	hookSubcommand  = "hook claude-code"
	maxHistoryChars = 128 * 1024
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

	cmd := agent.FormatShellCommand(opts.BinaryPath, "hook", AgentName)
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
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		return nil, err
	}
	return res.Turns, nil
}

// ParseTranscriptWithOptions parses a Claude Code session JSONL file with diagnostic logging.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("open claude transcript %s: %w", path, err)
	}
	defer f.Close()

	var (
		turns               []ir.Turn
		cur                 *ir.Turn
		curHasDuration      bool
		turnIdx             int
		llmByMsgID          = map[string]int{}             // message.id -> index in cur.LLMCalls
		toolByCallID        = map[string]int{}             // tool_use.id -> index in cur.ToolCalls
		msgToolSeen         = map[string]map[string]bool{} // message.id -> set of tool_use.id
		shapesByHash        = map[string]claudeRequestShape{}
		reqShapeByID        = map[string]string{}    // api-request.id -> shapeHash
		reqTimeByID         = map[string]time.Time{} // api-request.id -> request timestamp
		latestMainShapeHash string
		history             []ir.Message
		lastBoundaryTS      time.Time
		lineNo              int
		warnings            int
		skippedUnfinalized  int
	)

	warn := func(msg string, args ...any) {
		warnings++
		if opts.Logger != nil {
			opts.Logger.Warn(msg, args...)
		}
	}

	isTurnFinalized := func(t *ir.Turn, hasDuration bool) bool {
		if hasDuration {
			return true
		}
		if len(t.LLMCalls) == 0 && len(t.ToolCalls) == 0 && strings.TrimSpace(t.FinalOutput) == "" {
			return false
		}
		if len(t.LLMCalls) > 0 {
			last := t.LLMCalls[len(t.LLMCalls)-1]
			if last.FinishReason == "tool_calls" {
				return false
			}
		}
		return true
	}

	flushTurn := func(atEOF bool) {
		if cur == nil {
			return
		}
		if atEOF && !opts.IncludeUnfinalized && !isTurnFinalized(cur, curHasDuration) {
			skippedUnfinalized++
			cur = nil
			curHasDuration = false
			llmByMsgID = map[string]int{}
			toolByCallID = map[string]int{}
			msgToolSeen = map[string]map[string]bool{}
			return
		}
		if cur.EndTime.IsZero() {
			cur.EndTime = cur.StartTime
		}
		turns = append(turns, *cur)
		cur = nil
		curHasDuration = false
		llmByMsgID = map[string]int{}
		toolByCallID = map[string]int{}
		msgToolSeen = map[string]map[string]bool{}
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
			warn("claude-code: skipping malformed JSONL line", "file", filepath.Base(path), "line", lineNo, "err", err)
			continue
		}
		if rec.IsSidechain {
			continue
		}
		ts := parseTimestamp(rec.Timestamp)

		switch rec.Type {
		case "api-request-shape":
			if rec.ShapeHash != "" && rec.Shape != nil {
				shapesByHash[rec.ShapeHash] = claudeRequestShape{
					system: flattenRawContent(rec.Shape.System),
					tools:  extractToolDefinitions(rec.Shape.Tools),
				}
			}

		case "api-request":
			if rec.ID != "" {
				if rec.ShapeHash != "" {
					reqShapeByID[rec.ID] = rec.ShapeHash
				}
				if !ts.IsZero() {
					reqTimeByID[rec.ID] = ts
				}
			}
			if rec.ShapeHash != "" && (rec.QuerySource == "" || rec.QuerySource == "repl_main_thread") {
				latestMainShapeHash = rec.ShapeHash
			}

		case "system":
			if cur != nil && rec.Subtype == "turn_duration" {
				curHasDuration = true
				if !ts.IsZero() && ts.After(cur.EndTime) {
					cur.EndTime = ts
				} else if rec.DurationMs > 0 && !cur.StartTime.IsZero() {
					candidate := cur.StartTime.Add(time.Duration(rec.DurationMs) * time.Millisecond)
					if candidate.After(cur.EndTime) {
						cur.EndTime = candidate
					}
				}
				cur.LastSourceLine = lineNo
			}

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
						if tr.IsError && cur.ToolCalls[idx].ErrorMessage == "" {
							cur.ToolCalls[idx].ErrorMessage = tr.Content
						}
						if !ts.IsZero() {
							cur.ToolCalls[idx].EndTime = ts
						}
					}
					history = appendCappedHistory(history, ir.Message{
						Role:       "tool",
						ToolCallID: tr.ToolUseID,
						Content:    tr.Content,
					})
				}
				if !ts.IsZero() {
					cur.EndTime = ts
					lastBoundaryTS = ts
				}
				cur.LastSourceLine = lineNo
				continue
			}

			if strings.TrimSpace(text) == "" || isLocalCommandMessage(text) {
				continue
			}

			flushTurn(false)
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
				Name:           fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
				CWD:            rec.CWD,
				GitBranch:      rec.GitBranch,
				StartTime:      ts,
				EndTime:        ts,
				UserInput:      text,
				Metadata:       map[string]string{AgentName + ".turn_number": strconv.Itoa(turnIdx)},
				LastSourceLine: lineNo,
			}
			if !ts.IsZero() {
				lastBoundaryTS = ts
			}
			history = appendCappedHistory(history, ir.Message{Role: "user", Content: text})

		case "assistant":
			if rec.Message == nil || rec.IsApiErrorMessage || rec.Message.Model == "<synthetic>" {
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
					Name:         fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
					CWD:          rec.CWD,
					GitBranch:    rec.GitBranch,
					StartTime:    ts,
					EndTime:      ts,
					Metadata:     map[string]string{AgentName + ".turn_number": strconv.Itoa(turnIdx)},
				}
			}
			if cur.ReasoningEffort == "" {
				if eff := firstNonEmpty(rec.PerTurnEffort, rec.Effort); eff != "" {
					cur.ReasoningEffort = eff
				}
			}
			if rec.AttributionSkill != "" {
				appendUnique(&cur.PromptSkills, rec.AttributionSkill)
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
				startTS := ts
				timingEst := false
				if reqTS, ok := reqTimeByID[rec.RequestRef]; ok && !reqTS.IsZero() && (startTS.IsZero() || !reqTS.After(startTS)) {
					startTS = reqTS
					timingEst = false
				} else if !lastBoundaryTS.IsZero() && (startTS.IsZero() || lastBoundaryTS.Before(startTS)) {
					startTS = lastBoundaryTS
					timingEst = true
				}
				cur.LLMCalls = append(cur.LLMCalls, ir.LLMCall{
					ID:              msgID,
					Provider:        inferProvider(rec.Message.Model),
					Model:           rec.Message.Model,
					ResponseModel:   rec.Message.Model,
					StartTime:       startTS,
					EndTime:         ts,
					TimingEstimated: timingEst,
					Input:           cloneMessages(history),
				})
				callIdx = len(cur.LLMCalls) - 1
				llmByMsgID[msgID] = callIdx
			}

			call := &cur.LLMCalls[callIdx]
			if shape, ok := resolveRequestShape(rec.RequestRef, reqShapeByID, shapesByHash, latestMainShapeHash); ok {
				if cur.SystemPrompt == "" && shape.system != "" {
					cur.SystemPrompt = shape.system
				}
				if len(call.ToolDefinitions) == 0 && len(shape.tools) > 0 {
					call.ToolDefinitions = cloneToolDefinitions(shape.tools)
				}
				if len(shape.tools) > 0 {
					cur.ToolDefinitions = mergeToolDefinitions(cur.ToolDefinitions, shape.tools)
				}
			}
			if rec.Message.Model != "" {
				call.Model = rec.Message.Model
				call.ResponseModel = rec.Message.Model
				call.Provider = inferProvider(rec.Message.Model)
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
				var reasoningTokens int64
				if u.OutputTokensDetails != nil {
					reasoningTokens = u.OutputTokensDetails.ThinkingTokens
				}
				call.Usage = ir.TokenUsage{
					Input:      inclusiveIn,
					Output:     u.OutputTokens,
					Total:      inclusiveIn + u.OutputTokens,
					CacheRead:  u.CacheReadInputTokens,
					CacheWrite: u.CacheCreationInputTokens,
					Reasoning:  reasoningTokens,
				}
				if u.Credits != nil || u.ContextUsageRatio != nil {
					if call.Metadata == nil {
						call.Metadata = map[string]string{}
					}
					if u.Credits != nil {
						call.Metadata["credits"] = strconv.FormatFloat(*u.Credits, 'f', -1, 64)
					}
					if u.ContextUsageRatio != nil {
						call.Metadata["context_usage_ratio"] = strconv.FormatFloat(*u.ContextUsageRatio, 'f', -1, 64)
					}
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
			if msgToolSeen[msgID] == nil {
				msgToolSeen[msgID] = map[string]bool{}
			}
			for _, tu := range toolUses {
				if tu.ID == "" || !msgToolSeen[msgID][tu.ID] {
					if tu.ID != "" {
						msgToolSeen[msgID][tu.ID] = true
					}
					outMsg.ToolCalls = append(outMsg.ToolCalls, ir.MessageToolCall{
						ID:        tu.ID,
						Name:      tu.Name,
						Arguments: tu.Arguments,
					})
				}
				if _, seen := toolByCallID[tu.ID]; tu.ID == "" || !seen {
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
				history = appendCappedHistory(history, *outMsg)
			} else if len(history) > 0 && history[len(history)-1].Role == "assistant" {
				history[len(history)-1] = *outMsg
			}

			if !ts.IsZero() {
				cur.EndTime = ts
				lastBoundaryTS = ts
			}
			cur.LastSourceLine = lineNo
		}
	}
	if err := scanner.Err(); err != nil {
		return agent.ParseResult{}, fmt.Errorf("scan claude transcript %s: %w", path, err)
	}
	flushTurn(true)
	return agent.ParseResult{
		Turns:              turns,
		SkippedUnfinalized: skippedUnfinalized,
		Warnings:           warnings,
	}, nil
}

// --- JSONL schema types ---

type claudeRecord struct {
	Type              string               `json:"type"`
	Subtype           string               `json:"subtype"`
	ID                string               `json:"id"`
	UUID              string               `json:"uuid"`
	SessionID         string               `json:"sessionId"`
	SessionIDSnake    string               `json:"session_id"`
	Timestamp         string               `json:"timestamp"`
	CWD               string               `json:"cwd"`
	GitBranch         string               `json:"gitBranch"`
	Version           string               `json:"version"`
	RequestID         string               `json:"requestId"`
	RequestRef        string               `json:"requestRef"`
	ShapeHash         string               `json:"shapeHash"`
	QuerySource       string               `json:"querySource"`
	Shape             *claudeRawShape      `json:"shape"`
	Effort            string               `json:"effort"`
	PerTurnEffort     string               `json:"perTurnEffort"`
	AttributionSkill  string               `json:"attributionSkill"`
	DurationMs        int64                `json:"durationMs"`
	IsMeta            bool                 `json:"isMeta"`
	IsSidechain       bool                 `json:"isSidechain"`
	IsApiErrorMessage bool                 `json:"isApiErrorMessage"`
	Message           *claudeMessage       `json:"message"`
}

type claudeRawShape struct {
	System json.RawMessage   `json:"system"`
	Tools  []json.RawMessage `json:"tools"`
}

type claudeRequestShape struct {
	system string
	tools  []ir.ToolDefinition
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
	InputTokens              int64                     `json:"input_tokens"`
	OutputTokens             int64                     `json:"output_tokens"`
	CacheReadInputTokens     int64                     `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64                     `json:"cache_creation_input_tokens"`
	OutputTokensDetails      *claudeOutputTokenDetails `json:"output_tokens_details"`
	Credits                  *float64                  `json:"credits"`
	ContextUsageRatio        *float64                  `json:"context_usage_ratio"`
}

type claudeOutputTokenDetails struct {
	ThinkingTokens int64 `json:"thinking_tokens"`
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

func resolveRequestShape(
	requestRef string,
	reqShapeByID map[string]string,
	shapesByHash map[string]claudeRequestShape,
	latestMainShapeHash string,
) (claudeRequestShape, bool) {
	if requestRef != "" {
		if hash, ok := reqShapeByID[requestRef]; ok {
			if shape, ok := shapesByHash[hash]; ok {
				return shape, true
			}
		}
		return claudeRequestShape{}, false
	}
	if latestMainShapeHash != "" {
		if shape, ok := shapesByHash[latestMainShapeHash]; ok {
			return shape, true
		}
	}
	return claudeRequestShape{}, false
}

func extractToolDefinitions(rawTools []json.RawMessage) []ir.ToolDefinition {
	var out []ir.ToolDefinition
	for _, raw := range rawTools {
		var entry struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema any    `json:"input_schema"`
			Parameters  any    `json:"parameters"`
			Function    *struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				InputSchema any    `json:"input_schema"`
				Parameters  any    `json:"parameters"`
			} `json:"function"`
		}
		if json.Unmarshal(raw, &entry) != nil {
			continue
		}
		name := strings.TrimSpace(entry.Name)
		desc := entry.Description
		params := entry.Parameters
		if params == nil {
			params = entry.InputSchema
		}
		if entry.Function != nil {
			if name == "" {
				name = strings.TrimSpace(entry.Function.Name)
			}
			if desc == "" {
				desc = entry.Function.Description
			}
			if params == nil {
				params = entry.Function.Parameters
			}
			if params == nil {
				params = entry.Function.InputSchema
			}
		}
		if name == "" {
			continue
		}
		out = mergeToolDefinitions(out, []ir.ToolDefinition{{
			Name:        name,
			Description: desc,
			Parameters:  params,
		}})
	}
	return out
}

func mergeToolDefinitions(existing, incoming []ir.ToolDefinition) []ir.ToolDefinition {
	if len(incoming) == 0 {
		return existing
	}
	indexByName := make(map[string]int, len(existing))
	for i, td := range existing {
		indexByName[td.Name] = i
	}
	for _, td := range incoming {
		td.Name = strings.TrimSpace(td.Name)
		if td.Name == "" {
			continue
		}
		if idx, ok := indexByName[td.Name]; ok {
			if existing[idx].Description == "" && td.Description != "" {
				existing[idx].Description = td.Description
			}
			if existing[idx].Parameters == nil && td.Parameters != nil {
				existing[idx].Parameters = td.Parameters
			}
			continue
		}
		indexByName[td.Name] = len(existing)
		existing = append(existing, td)
	}
	return existing
}

func cloneToolDefinitions(defs []ir.ToolDefinition) []ir.ToolDefinition {
	if len(defs) == 0 {
		return nil
	}
	out := make([]ir.ToolDefinition, len(defs))
	copy(out, defs)
	return out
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

func appendCappedHistory(history []ir.Message, msg ir.Message) []ir.Message {
	history = append(history, msg)
	total := 0
	for _, m := range history {
		total += len(m.Content) + len(m.Reasoning)
	}
	for len(history) > 1 && total > maxHistoryChars {
		total -= len(history[0].Content) + len(history[0].Reasoning)
		history = history[1:]
	}
	return history
}

func isLocalCommandMessage(text string) bool {
	trimmed := strings.TrimSpace(text)
	for _, prefix := range []string{
		"<command-name>",
		"<command-message>",
		"<local-command-stdout>",
		"<local-command-stderr>",
		"<local-command-caveat>",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

func inferProvider(model string) string {
	m := strings.ToLower(model)
	switch {
	case m == "" || strings.Contains(m, "claude") || strings.Contains(m, "anthropic"):
		return "anthropic"
	case strings.Contains(m, "gpt") || strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4"):
		return "openai"
	case strings.Contains(m, "gemini"):
		return "google"
	case strings.Contains(m, "deepseek"):
		return "deepseek"
	case strings.Contains(m, "glm"):
		return "zhipu"
	case strings.Contains(m, "qwen"):
		return "alibaba"
	case strings.Contains(m, "kimi") || strings.Contains(m, "moonshot"):
		return "moonshot"
	case strings.Contains(m, "minimax"):
		return "minimax"
	default:
		return "anthropic"
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func appendUnique(dst *[]string, v string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return
	}
	for _, existing := range *dst {
		if existing == v {
			return
		}
	}
	*dst = append(*dst, v)
}

// --- settings.json helpers ---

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
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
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
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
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

	groups, _ := hooksMap["Stop"].([]any)
	updated := false
	newGroups := make([]any, 0, len(groups)+1)
	for _, rawGroup := range groups {
		groupMap, ok := rawGroup.(map[string]any)
		if !ok {
			newGroups = append(newGroups, rawGroup)
			continue
		}
		hooksSlice, ok := groupMap["hooks"].([]any)
		if !ok {
			newGroups = append(newGroups, groupMap)
			continue
		}
		newHooks := make([]any, 0, len(hooksSlice))
		matchedInGroup := false
		for _, rawHook := range hooksSlice {
			hookMap, ok := rawHook.(map[string]any)
			if !ok {
				newHooks = append(newHooks, rawHook)
				continue
			}
			existingCmd, _ := hookMap["command"].(string)
			if agent.MatchesHookCommand(existingCmd, hookSubcommand) {
				matchedInGroup = true
				if !updated {
					hookMap["type"] = "command"
					hookMap["command"] = cmd
					newHooks = append(newHooks, hookMap)
					updated = true
				}
				continue
			}
			newHooks = append(newHooks, hookMap)
		}
		if matchedInGroup {
			if len(newHooks) > 0 {
				groupMap["hooks"] = newHooks
				newGroups = append(newGroups, groupMap)
			}
		} else {
			newGroups = append(newGroups, groupMap)
		}
	}
	if !updated {
		newGroups = append(newGroups, map[string]any{
			"hooks": []any{
				map[string]any{
					"type":    "command",
					"command": cmd,
				},
			},
		})
	}
	hooksMap["Stop"] = newGroups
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
	rawStop, exists := hooksMap["Stop"]
	if !exists {
		return nil
	}
	groups, ok := rawStop.([]any)
	if !ok {
		return nil
	}
	kept := make([]any, 0, len(groups))
	removedAny := false
	for _, rawGroup := range groups {
		groupMap, ok := rawGroup.(map[string]any)
		if !ok {
			kept = append(kept, rawGroup)
			continue
		}
		hooksSlice, ok := groupMap["hooks"].([]any)
		if !ok {
			kept = append(kept, groupMap)
			continue
		}
		hkept := make([]any, 0, len(hooksSlice))
		removedInGroup := false
		for _, rawHook := range hooksSlice {
			hookMap, ok := rawHook.(map[string]any)
			if !ok {
				hkept = append(hkept, rawHook)
				continue
			}
			existingCmd, _ := hookMap["command"].(string)
			if agent.MatchesHookCommand(existingCmd, hookSubcommand) {
				removedInGroup = true
				removedAny = true
				continue
			}
			hkept = append(hkept, hookMap)
		}
		if removedInGroup {
			if len(hkept) > 0 {
				groupMap["hooks"] = hkept
				kept = append(kept, groupMap)
			}
		} else {
			kept = append(kept, groupMap)
		}
	}
	if !removedAny {
		return nil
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
	groups, _ := hooksMap["Stop"].([]any)
	for _, rawGroup := range groups {
		groupMap, ok := rawGroup.(map[string]any)
		if !ok {
			continue
		}
		hooksSlice, _ := groupMap["hooks"].([]any)
		for _, rawHook := range hooksSlice {
			hookMap, ok := rawHook.(map[string]any)
			if !ok {
				continue
			}
			existingCmd, _ := hookMap["command"].(string)
			if agent.MatchesHookCommand(existingCmd, hookSubcommand) {
				return true, nil
			}
		}
	}
	return false, nil
}
