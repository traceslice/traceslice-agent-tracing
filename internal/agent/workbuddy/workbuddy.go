package workbuddy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecompat"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName       = "workbuddy"
	maxHistoryChars = 128 * 1024
)

// Adapter implements agent.ContextualTranscriptAdapter for Tencent WorkBuddy.
// Hook registration and transcript discovery use Claude-compatible settings.json
// under ~/.workbuddy, while transcript parsing supports both WorkBuddy's native
// CodeBuddy/Responses-style JSONL format and Claude-compatible JSONL transcripts.
type Adapter struct {
	*claudecompat.Adapter
	homeDir string
}

// New returns a Tencent WorkBuddy adapter.
func New() *Adapter {
	return NewWithHome("")
}

// NewWithHome creates a WorkBuddy adapter with an explicit home directory (for tests).
func NewWithHome(homeDir string) *Adapter {
	return &Adapter{
		Adapter: claudecompat.New(claudecompat.Spec{
			AgentName:      AgentName,
			DirName:        ".workbuddy",
			ConfigFileName: "settings.json",
			SearchSubdirs:  []string{"projects", "sessions", "transcripts"},
			HomeDir:        homeDir,
		}),
		homeDir: homeDir,
	}
}

// ParseTranscript parses a WorkBuddy session JSONL file into normalized IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		return nil, err
	}
	return res.Turns, nil
}

// ParseTranscriptWithOptions parses a WorkBuddy session JSONL file with diagnostic logging.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	isClaude, err := isClaudeCompatTranscript(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("open workbuddy transcript %s: %w", path, err)
	}
	if isClaude {
		res, err := a.Adapter.ParseTranscriptWithOptions(path, opts)
		if err != nil {
			return agent.ParseResult{}, err
		}
		a.enrichToolTimingsFromLogs(path, res.Turns)
		return res, nil
	}
	res, err := parseNativeTranscript(path, opts)
	if err != nil {
		return agent.ParseResult{}, err
	}
	a.enrichToolTimingsFromLogs(path, res.Turns)
	return res, nil
}

func isClaudeCompatTranscript(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	inspected := 0
	for scanner.Scan() && inspected < 20 {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		inspected++
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(line), &probe) != nil {
			continue
		}
		switch probe.Type {
		case "message", "reasoning", "function_call", "function_call_result",
			"acp-terminal-state", "session-meta", "ai-title", "context-usage":
			return false, nil
		case "user", "assistant", "api-request", "api-request-shape":
			return true, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	return false, nil
}

func parseNativeTranscript(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("open workbuddy transcript %s: %w", path, err)
	}
	defer f.Close()

	fallbackSessionID := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))

	var (
		turns              []ir.Turn
		cur                *ir.Turn
		curFinalized       bool
		turnIdx            int
		llmByMsgID         = map[string]int{}             // messageId -> index in cur.LLMCalls
		toolByCallID       = map[string]int{}             // callId -> index in cur.ToolCalls
		msgToolSeen        = map[string]map[string]bool{} // messageId -> set of callId
		history            []ir.Message
		lastBoundaryTS     time.Time
		lineNo             int
		warnings           int
		skippedUnfinalized int
	)

	warn := func(msg string, args ...any) {
		warnings++
		if opts.Logger != nil {
			opts.Logger.Warn(msg, args...)
		}
	}

	isTurnFinalized := func(t *ir.Turn, finalized bool) bool {
		if finalized {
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
		if atEOF && !opts.IncludeUnfinalized && !isTurnFinalized(cur, curFinalized) {
			skippedUnfinalized++
			cur = nil
			curFinalized = false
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
		curFinalized = false
		llmByMsgID = map[string]int{}
		toolByCallID = map[string]int{}
		msgToolSeen = map[string]map[string]bool{}
	}

	ensureTurn := func(rec wbRecord, ts time.Time) {
		if cur != nil {
			return
		}
		turnIdx++
		sid := firstNonEmpty(rec.SessionID, fallbackSessionID)
		turnID := firstNonEmpty(rec.ID, fmt.Sprintf("turn-%d", turnIdx))
		cur = &ir.Turn{
			AgentName:      AgentName,
			SessionID:      sid,
			TurnID:         turnID,
			Name:           fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
			CWD:            rec.CWD,
			StartTime:      ts,
			EndTime:        ts,
			Metadata:       map[string]string{AgentName + ".turn_number": strconv.Itoa(turnIdx)},
			LastSourceLine: lineNo,
		}
	}

	ensureLLMCall := func(rec wbRecord, ts time.Time) (*ir.LLMCall, string, bool) {
		var msgID, model string
		if rec.ProviderData != nil {
			msgID = rec.ProviderData.MessageID
			model = firstNonEmpty(rec.ProviderData.Model, rec.ProviderData.RequestModelID)
			if msgID == "" && rec.ProviderData.StepSeq > 0 {
				msgID = fmt.Sprintf("step-%d", rec.ProviderData.StepSeq)
			}
		}
		if msgID == "" {
			msgID = firstNonEmpty(rec.ID, fmt.Sprintf("msg-%d", lineNo))
		}

		idx, exists := llmByMsgID[msgID]
		if !exists {
			startTS := ts
			timingEst := false
			if !lastBoundaryTS.IsZero() && (startTS.IsZero() || lastBoundaryTS.Before(startTS)) {
				startTS = lastBoundaryTS
				timingEst = true
			}
			cur.LLMCalls = append(cur.LLMCalls, ir.LLMCall{
				ID:              msgID,
				Provider:        inferProvider(model),
				Model:           model,
				ResponseModel:   model,
				StartTime:       startTS,
				EndTime:         ts,
				TimingEstimated: timingEst,
				Input:           cloneMessages(history),
				Output:          []ir.Message{{Role: "assistant"}},
			})
			idx = len(cur.LLMCalls) - 1
			llmByMsgID[msgID] = idx
		}

		call := &cur.LLMCalls[idx]
		if model != "" {
			call.Model = model
			call.ResponseModel = model
			if p := inferProvider(model); p != "" {
				call.Provider = p
			}
		}
		if !ts.IsZero() {
			if call.StartTime.IsZero() || ts.Before(call.StartTime) {
				call.StartTime = ts
			}
			if ts.After(call.EndTime) {
				call.EndTime = ts
			}
		}
		applyUsageAndTiming(call, rec)
		return call, msgID, exists
	}

	syncAssistantHistory := func(exists bool, outMsg ir.Message) {
		if !exists {
			history = appendCappedHistory(history, outMsg)
		} else if len(history) > 0 && history[len(history)-1].Role == "assistant" {
			history[len(history)-1] = outMsg
		}
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var rec wbRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			warn("workbuddy: skipping malformed JSONL line", "file", filepath.Base(path), "line", lineNo, "err", err)
			continue
		}
		ts := rec.Timestamp.Time()

		switch rec.Type {
		case "message":
			switch rec.Role {
			case "user":
				userText := extractUserText(rec.Content)
				if strings.TrimSpace(userText) == "" {
					continue
				}
				flushTurn(false)
				turnIdx++
				sid := firstNonEmpty(rec.SessionID, fallbackSessionID)
				turnID := firstNonEmpty(rec.ID, fmt.Sprintf("turn-%d", turnIdx))
				if rec.ProviderData != nil && rec.ProviderData.ConversationRequestID != "" && rec.ID == "" {
					turnID = rec.ProviderData.ConversationRequestID
				}
				cur = &ir.Turn{
					AgentName:      AgentName,
					SessionID:      sid,
					TurnID:         turnID,
					Name:           fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
					CWD:            rec.CWD,
					StartTime:      ts,
					EndTime:        ts,
					UserInput:      userText,
					Metadata:       map[string]string{AgentName + ".turn_number": strconv.Itoa(turnIdx)},
					LastSourceLine: lineNo,
				}
				if !ts.IsZero() {
					lastBoundaryTS = ts
				}
				history = appendCappedHistory(history, ir.Message{Role: "user", Content: userText})

			case "assistant":
				ensureTurn(rec, ts)
				call, _, exists := ensureLLMCall(rec, ts)
				text := extractBlockText(rec.Content)
				if text != "" {
					outMsg := &call.Output[0]
					if outMsg.Content != "" {
						outMsg.Content += "\n"
					}
					outMsg.Content += text
					cur.FinalOutput = outMsg.Content
				}
				syncAssistantHistory(exists, call.Output[0])
				if !ts.IsZero() && ts.After(cur.EndTime) {
					cur.EndTime = ts
					lastBoundaryTS = ts
				}
				cur.LastSourceLine = lineNo
			}

		case "reasoning":
			ensureTurn(rec, ts)
			call, _, exists := ensureLLMCall(rec, ts)
			thinking := extractBlockText(rec.RawContent)
			if thinking == "" {
				thinking = extractBlockText(rec.Content)
			}
			if thinking != "" {
				outMsg := &call.Output[0]
				if outMsg.Reasoning != "" {
					outMsg.Reasoning += "\n"
				}
				outMsg.Reasoning += thinking
				call.Reasoning = outMsg.Reasoning
			}
			syncAssistantHistory(exists, call.Output[0])
			if !ts.IsZero() && ts.After(cur.EndTime) {
				cur.EndTime = ts
			}
			cur.LastSourceLine = lineNo

		case "function_call":
			ensureTurn(rec, ts)
			call, msgID, exists := ensureLLMCall(rec, ts)
			outMsg := &call.Output[0]
			if msgToolSeen[msgID] == nil {
				msgToolSeen[msgID] = map[string]bool{}
			}
			if rec.CallID == "" || !msgToolSeen[msgID][rec.CallID] {
				if rec.CallID != "" {
					msgToolSeen[msgID][rec.CallID] = true
				}
				outMsg.ToolCalls = append(outMsg.ToolCalls, ir.MessageToolCall{
					ID:        rec.CallID,
					Name:      rec.Name,
					Arguments: rec.Arguments,
				})
			}
			if _, seen := toolByCallID[rec.CallID]; rec.CallID == "" || !seen {
				skillName := ""
				if strings.EqualFold(rec.Name, "Skill") {
					skillName = extractSkillName(rec.Arguments)
				}
				cur.ToolCalls = append(cur.ToolCalls, ir.ToolCall{
					CallID:    rec.CallID,
					Name:      rec.Name,
					SkillName: skillName,
					Arguments: rec.Arguments,
					StartTime: ts,
					EndTime:   ts,
				})
				if rec.CallID != "" {
					toolByCallID[rec.CallID] = len(cur.ToolCalls) - 1
				}
			}
			if call.FinishReason == "" {
				call.FinishReason = "tool_calls"
			}
			syncAssistantHistory(exists, *outMsg)
			if !ts.IsZero() && ts.After(cur.EndTime) {
				cur.EndTime = ts
				lastBoundaryTS = ts
			}
			cur.LastSourceLine = lineNo

		case "function_call_result":
			if cur == nil {
				continue
			}
			resultText := extractOutputText(rec.Output)
			isErr := strings.EqualFold(rec.Status, "error") || strings.EqualFold(rec.Status, "failed") || rec.IsError
			if idx, ok := toolByCallID[rec.CallID]; ok {
				cur.ToolCalls[idx].Result = resultText
				cur.ToolCalls[idx].IsError = isErr
				if isErr && cur.ToolCalls[idx].ErrorMessage == "" {
					cur.ToolCalls[idx].ErrorMessage = resultText
				}
				if !ts.IsZero() && ts.After(cur.ToolCalls[idx].StartTime) {
					cur.ToolCalls[idx].EndTime = ts
				}
			}
			history = appendCappedHistory(history, ir.Message{
				Role:       "tool",
				ToolCallID: rec.CallID,
				Content:    resultText,
			})
			if !ts.IsZero() && ts.After(cur.EndTime) {
				cur.EndTime = ts
				lastBoundaryTS = ts
			}
			cur.LastSourceLine = lineNo

		case "acp-terminal-state":
			if cur == nil {
				continue
			}
			curFinalized = true
			if !ts.IsZero() && ts.After(cur.EndTime) {
				cur.EndTime = ts
			}
			if strings.EqualFold(rec.StopReason, "cancelled") || strings.EqualFold(rec.StopReason, "aborted") {
				cur.Aborted = true
				cur.StatusMessage = rec.StopReason
			}
			cur.LastSourceLine = lineNo
		}
	}

	if err := scanner.Err(); err != nil {
		return agent.ParseResult{}, fmt.Errorf("scan workbuddy transcript %s: %w", path, err)
	}
	flushTurn(true)
	return agent.ParseResult{
		Turns:              turns,
		SkippedUnfinalized: skippedUnfinalized,
		Warnings:           warnings,
	}, nil
}

// --- WorkBuddy native JSONL schema ---

type flexTimestamp struct {
	t time.Time
}

func (ft *flexTimestamp) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		return nil
	}
	if s[0] == '"' {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		if t, err := time.Parse(time.RFC3339Nano, str); err == nil {
			ft.t = t
			return nil
		}
		if t, err := time.Parse(time.RFC3339, str); err == nil {
			ft.t = t
			return nil
		}
		return nil
	}
	var num float64
	if err := json.Unmarshal(data, &num); err != nil {
		return err
	}
	if num >= 1e12 {
		ft.t = time.UnixMilli(int64(num))
	} else if num > 0 {
		ft.t = time.Unix(int64(num), 0)
	}
	return nil
}

func (ft flexTimestamp) Time() time.Time { return ft.t }

type wbRecord struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Role         string          `json:"role"`
	Timestamp    flexTimestamp   `json:"timestamp"`
	SessionID    string          `json:"sessionId"`
	CWD          string          `json:"cwd"`
	Content      json.RawMessage `json:"content"`
	RawContent   json.RawMessage `json:"rawContent"`
	CallID       string          `json:"callId"`
	Name         string          `json:"name"`
	Arguments    string          `json:"arguments"`
	Output       json.RawMessage `json:"output"`
	Status       string          `json:"status"`
	IsError      bool            `json:"isError"`
	StopReason   string          `json:"stopReason"`
	ProviderData *wbProviderData `json:"providerData"`
	Message      *wbMessage      `json:"message"`
}

type wbProviderData struct {
	ConversationRequestID string       `json:"conversationRequestId"`
	MessageID             string       `json:"messageId"`
	StepSeq               int          `json:"stepSeq"`
	Model                 string       `json:"model"`
	RequestModelID        string       `json:"requestModelId"`
	RawUsage              *wbRawUsage  `json:"rawUsage"`
	Usage                 *wbPDUsage   `json:"usage"`
	FinishReason          string       `json:"finishReason"`
}

type wbRawUsage struct {
	PromptTokens             int64                  `json:"prompt_tokens"`
	CompletionTokens         int64                  `json:"completion_tokens"`
	TotalTokens              int64                  `json:"total_tokens"`
	PromptCacheHitTokens     int64                  `json:"prompt_cache_hit_tokens"`
	PromptCacheWriteTokens   int64                  `json:"prompt_cache_write_tokens"`
	CacheReadInputTokens     int64                  `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64                  `json:"cache_creation_input_tokens"`
	CompletionThinkingTokens int64                  `json:"completion_thinking_tokens"`
	PromptTokensDetails      *wbPromptTokenDetails  `json:"prompt_tokens_details"`
	CompletionTokensDetails  *wbComplTokenDetails   `json:"completion_tokens_details"`
	ModelCalls               []wbModelCall          `json:"model_calls"`
}

type wbPromptTokenDetails struct {
	CachedTokens int64 `json:"cached_tokens"`
}

type wbComplTokenDetails struct {
	ReasoningTokens int64 `json:"reasoning_tokens"`
}

type wbModelCall struct {
	DurationMs         int64  `json:"duration_ms"`
	TimeToFirstTokenMs int64  `json:"time_to_first_token_ms"`
	FinishReason       string `json:"finish_reason"`
	Model              string `json:"model"`
	OutputTokens       int64  `json:"output_tokens"`
}

type wbPDUsage struct {
	InputTokens         int64                  `json:"inputTokens"`
	OutputTokens        int64                  `json:"outputTokens"`
	TotalTokens         int64                  `json:"totalTokens"`
	InputTokensDetails  []wbPromptTokenDetails `json:"inputTokensDetails"`
	OutputTokensDetails []wbComplTokenDetails  `json:"outputTokensDetails"`
}

type wbMessage struct {
	Usage *wbMsgUsage `json:"usage"`
}

type wbMsgUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	TotalTokens              int64 `json:"total_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

func applyUsageAndTiming(call *ir.LLMCall, rec wbRecord) {
	var inTok, outTok, totalTok, cacheRead, cacheWrite, reasoning int64
	var totalDurationMs int64
	var finishReason, mcModel string

	if rec.ProviderData != nil && rec.ProviderData.RawUsage != nil {
		ru := rec.ProviderData.RawUsage
		inTok = ru.PromptTokens
		outTok = ru.CompletionTokens
		totalTok = ru.TotalTokens
		var detailCached, detailReasoning int64
		if ru.PromptTokensDetails != nil {
			detailCached = ru.PromptTokensDetails.CachedTokens
		}
		if ru.CompletionTokensDetails != nil {
			detailReasoning = ru.CompletionTokensDetails.ReasoningTokens
		}
		cacheRead = firstNonZero(detailCached, ru.PromptCacheHitTokens, ru.CacheReadInputTokens)
		cacheWrite = firstNonZero(ru.CacheCreationInputTokens, ru.PromptCacheWriteTokens)
		reasoning = firstNonZero(detailReasoning, ru.CompletionThinkingTokens)

		for _, mc := range ru.ModelCalls {
			if mc.DurationMs > 0 {
				totalDurationMs += mc.DurationMs
			}
			if mc.FinishReason != "" {
				finishReason = mc.FinishReason
			}
			if mc.Model != "" {
				mcModel = mc.Model
			}
		}
	}

	if rec.ProviderData != nil && rec.ProviderData.Usage != nil {
		u := rec.ProviderData.Usage
		if inTok == 0 {
			inTok = u.InputTokens
		}
		if outTok == 0 {
			outTok = u.OutputTokens
		}
		if totalTok == 0 {
			totalTok = u.TotalTokens
		}
		if cacheRead == 0 {
			for _, d := range u.InputTokensDetails {
				if d.CachedTokens > 0 {
					cacheRead = d.CachedTokens
					break
				}
			}
		}
		if reasoning == 0 {
			for _, d := range u.OutputTokensDetails {
				if d.ReasoningTokens > 0 {
					reasoning = d.ReasoningTokens
					break
				}
			}
		}
	}

	if rec.Message != nil && rec.Message.Usage != nil {
		u := rec.Message.Usage
		if inTok == 0 {
			inTok = u.InputTokens
		}
		if outTok == 0 {
			outTok = u.OutputTokens
		}
		if totalTok == 0 {
			totalTok = u.TotalTokens
		}
		if cacheRead == 0 {
			cacheRead = u.CacheReadInputTokens
		}
		if cacheWrite == 0 {
			cacheWrite = u.CacheCreationInputTokens
		}
	}

	if inTok > 0 || outTok > 0 || totalTok > 0 {
		if totalTok == 0 {
			totalTok = inTok + outTok
		}
		call.Usage = ir.TokenUsage{
			Input:      inTok,
			Output:     outTok,
			Total:      totalTok,
			CacheRead:  cacheRead,
			CacheWrite: cacheWrite,
			Reasoning:  reasoning,
		}
	}

	if totalDurationMs > 0 && !call.EndTime.IsZero() {
		call.StartTime = call.EndTime.Add(-time.Duration(totalDurationMs) * time.Millisecond)
		call.TimingEstimated = false
	}
	if finishReason != "" {
		call.FinishReason = normalizeStopReason(finishReason)
	}
	if mcModel != "" && call.Model == "" {
		call.Model = mcModel
		call.ResponseModel = mcModel
		if p := inferProvider(mcModel); p != "" {
			call.Provider = p
		}
	}
}

func extractUserText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return unwrapUserQuery(strings.TrimSpace(asStr))
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		t := strings.TrimSpace(b.Text)
		if t == "" || strings.HasPrefix(t, "<system-reminder") {
			continue
		}
		if q := unwrapUserQuery(t); q != "" {
			parts = append(parts, q)
		}
	}
	return strings.Join(parts, "\n")
}

func unwrapUserQuery(s string) string {
	const openTag = "<user_query>"
	const closeTag = "</user_query>"
	if start := strings.Index(s, openTag); start != -1 {
		rest := s[start+len(openTag):]
		if end := strings.Index(rest, closeTag); end != -1 {
			return strings.TrimSpace(rest[:end])
		}
		return strings.TrimSpace(rest)
	}
	return s
}

func extractBlockText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return strings.TrimSpace(asStr)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func extractOutputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return asStr
	}
	var obj struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Text != "" {
		return obj.Text
	}
	if text := extractBlockText(raw); text != "" {
		return text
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

func inferProvider(model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "claude"):
		return "anthropic"
	case strings.Contains(m, "gpt") || strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4"):
		return "openai"
	case strings.Contains(m, "glm"):
		return "zhipu"
	case strings.Contains(m, "qwen"):
		return "alibaba"
	case strings.Contains(m, "deepseek"):
		return "deepseek"
	case strings.Contains(m, "hunyuan") || strings.HasPrefix(m, "hy"):
		return "tencent"
	case strings.Contains(m, "gemini"):
		return "google"
	case strings.Contains(m, "kimi") || strings.Contains(m, "moonshot"):
		return "moonshot"
	case strings.Contains(m, "minimax"):
		return "minimax"
	case strings.Contains(m, "doubao") || strings.Contains(m, "seed"):
		return "bytedance"
	default:
		return ""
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

func firstNonZero(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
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

// --- WorkBuddy log-based per-tool timing enrichment ---

type wbToolCompletedEvent struct {
	EventID        string `json:"event_id"`
	EventName      string `json:"event_name"`
	CallID         string `json:"call_id"`
	ConversationID string `json:"conversation_id"`
	DurationMs     *int64 `json:"duration_ms"`
}

type wbToolTiming struct {
	start time.Time
	end   time.Time
}

func (a *Adapter) enrichToolTimingsFromLogs(transcriptPath string, turns []ir.Turn) {
	needed := map[string]struct{}{}
	dates := map[string]struct{}{}
	var sessionID, cwdBase string
	for i := range turns {
		if sessionID == "" && turns[i].SessionID != "" {
			sessionID = turns[i].SessionID
		}
		if cwdBase == "" && turns[i].CWD != "" {
			cwdBase = filepath.Base(turns[i].CWD)
		}
		for _, ts := range []time.Time{turns[i].StartTime, turns[i].EndTime} {
			if !ts.IsZero() {
				dates[ts.In(time.Local).Format("2006-01-02")] = struct{}{}
				dates[ts.UTC().Format("2006-01-02")] = struct{}{}
			}
		}
		for j := range turns[i].ToolCalls {
			if cid := turns[i].ToolCalls[j].CallID; cid != "" {
				needed[cid] = struct{}{}
			}
		}
	}
	if len(needed) == 0 || len(dates) == 0 {
		return
	}

	logFiles := a.findWorkBuddyLogFiles(transcriptPath, dates, cwdBase)
	if len(logFiles) == 0 {
		return
	}

	timings := map[string]wbToolTiming{}
	for _, lf := range logFiles {
		readWorkBuddyToolTimings(lf, sessionID, needed, timings)
		if len(timings) >= len(needed) {
			break
		}
	}
	if len(timings) == 0 {
		return
	}

	for i := range turns {
		for j := range turns[i].ToolCalls {
			tc := &turns[i].ToolCalls[j]
			tm, ok := timings[tc.CallID]
			if !ok || tm.start.IsZero() || tm.end.IsZero() || tm.end.Before(tm.start) {
				continue
			}
			tc.StartTime = tm.start
			tc.EndTime = tm.end
			if !turns[i].StartTime.IsZero() && tc.StartTime.Before(turns[i].StartTime) {
				turns[i].StartTime = tc.StartTime
			}
			if !turns[i].EndTime.IsZero() && tc.EndTime.After(turns[i].EndTime) {
				turns[i].EndTime = tc.EndTime
			}
		}
	}
}

func (a *Adapter) findWorkBuddyLogFiles(transcriptPath string, dates map[string]struct{}, cwdBase string) []string {
	var roots []string
	// If transcript lives under <root>/projects/<slug>/<session>.jsonl, check <root> first.
	projDir := filepath.Dir(transcriptPath)
	projectsParent := filepath.Dir(projDir)
	if filepath.Base(projectsParent) == "projects" {
		roots = append(roots, filepath.Dir(projectsParent))
	}

	home := a.homeDir
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		defaultRoot := filepath.Join(home, ".workbuddy")
		if len(roots) == 0 || roots[0] != defaultRoot {
			roots = append(roots, defaultRoot)
		}
	}

	var prioritized, others []string
	seen := map[string]bool{}
	for _, root := range roots {
		for d := range dates {
			pattern := filepath.Join(root, "logs", d, "*.log")
			matches, err := filepath.Glob(pattern)
			if err != nil {
				continue
			}
			for _, m := range matches {
				if seen[m] {
					continue
				}
				seen[m] = true
				base := filepath.Base(m)
				if cwdBase != "" && strings.HasPrefix(base, cwdBase+"__") {
					prioritized = append(prioritized, m)
				} else if strings.HasPrefix(base, "workbuddyMainThread__") {
					continue
				} else {
					others = append(others, m)
				}
			}
		}
	}
	return append(prioritized, others...)
}

func readWorkBuddyToolTimings(path, sessionID string, needed map[string]struct{}, out map[string]wbToolTiming) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, `"tool.call.completed"`) {
			continue
		}
		idx := strings.IndexByte(line, '{')
		if idx < 0 {
			continue
		}
		var ev wbToolCompletedEvent
		if err := json.Unmarshal([]byte(line[idx:]), &ev); err != nil {
			continue
		}
		if ev.EventName != "tool.call.completed" || ev.CallID == "" || ev.DurationMs == nil || *ev.DurationMs < 0 {
			continue
		}
		if _, ok := needed[ev.CallID]; !ok {
			continue
		}
		if sessionID != "" && ev.ConversationID != "" && ev.ConversationID != sessionID {
			continue
		}
		endTS, ok := parseUUIDv7Time(ev.EventID)
		if !ok {
			continue
		}
		startTS := endTS.Add(-time.Duration(*ev.DurationMs) * time.Millisecond)
		out[ev.CallID] = wbToolTiming{start: startTS, end: endTS}
	}
}

// parseUUIDv7Time extracts the 48-bit Unix millisecond timestamp from a UUIDv7 string.
func parseUUIDv7Time(id string) (time.Time, bool) {
	hex := strings.ReplaceAll(strings.TrimSpace(id), "-", "")
	if len(hex) != 32 || hex[12] != '7' {
		return time.Time{}, false
	}
	ms, err := strconv.ParseUint(hex[:12], 16, 64)
	if err != nil || ms == 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(ms)).UTC(), true
}
