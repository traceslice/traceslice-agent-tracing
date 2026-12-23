package pi

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName      = "pi"
	EnvPiDir       = "PI_CODING_AGENT_DIR"
	bridgeFilename = "traceslice-tracing.ts"
)

// Adapter implements agent.ContextualTranscriptAdapter for the Pi coding agent (pi-coding-agent).
// It installs a thin TypeScript extension that triggers `traceslice-agent-tracing hook pi` on `agent_end`,
// and parses Pi's tree-structured session.jsonl files along the active branch.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests (ignored if PiDir or PI_CODING_AGENT_DIR is set).
	HomeDir string
	// PiDir overrides $PI_CODING_AGENT_DIR directly in tests.
	PiDir string
}

// New returns a Pi coding agent adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Name() string     { return AgentName }
func (a *Adapter) Mode() agent.Mode { return agent.ModeHookTranscript }

func (a *Adapter) piDir(opts agent.InstallOptions) (string, error) {
	if opts.Scope == "project" && opts.ProjectDir != "" {
		return filepath.Join(opts.ProjectDir, ".pi"), nil
	}
	if a.PiDir != "" {
		return a.PiDir, nil
	}
	if env := strings.TrimSpace(os.Getenv(EnvPiDir)); env != "" {
		return env, nil
	}
	home := a.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
	}
	return filepath.Join(home, ".pi", "agent"), nil
}

func (a *Adapter) extensionPath(opts agent.InstallOptions) (string, error) {
	dir, err := a.piDir(opts)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "extensions", bridgeFilename), nil
}

func renderBridgeExtension(binaryPath string) string {
	return fmt.Sprintf(`%s
// Managed by traceslice-agent-tracing. Re-run `+"`traceslice-agent-tracing connect pi`"+` to update.
import { spawn } from "node:child_process";

const TRACESLICE_BIN = %s;

export default function tracesliceTracingExtension(pi: any) {
  pi.on("agent_end", (event: any, ctx: any) => {
    try {
      if (event?.willRetry) return;
      const payload = JSON.stringify({
        session_id: ctx?.sessionManager?.getSessionId?.() ?? "",
        transcript_path: ctx?.sessionManager?.getSessionFile?.() ?? "",
        leaf_id: ctx?.sessionManager?.getLeafId?.() ?? "",
        cwd: ctx?.cwd ?? process.cwd(),
        hook_event_name: "agent_end",
      });
      const child = spawn(TRACESLICE_BIN, ["hook", "pi"], {
        stdio: ["pipe", "ignore", "ignore"],
        windowsHide: true,
      });
      child.on("error", () => {});
      child.stdin?.on("error", () => {});
      child.stdin?.end(payload);
      child.unref();
    } catch {
      // Fail-open: never interrupt Pi execution.
    }
  });
}
`, agent.ManagedBridgeMarker(AgentName), agent.FormatJSStringLiteral(binaryPath))
}

// Install writes the managed Pi TypeScript extension to ~/.pi/agent/extensions/traceslice-tracing.ts
// (or <project>/.pi/extensions/traceslice-tracing.ts for project scope).
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	extPath, err := a.extensionPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := agent.WriteManagedBridgeFile(extPath, renderBridgeExtension(opts.BinaryPath)); err != nil {
		return agent.InstallResult{}, err
	}
	return agent.InstallResult{
		ConfigPath: extPath,
		Notes: []string{
			"Installed Pi tracing extension at " + extPath,
			"Start a new Pi session (or run /reload) to begin exporting traces.",
		},
	}, nil
}

// Uninstall removes the managed Pi tracing extension.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	extPath, err := a.extensionPath(opts)
	if err != nil {
		return err
	}
	return agent.RemoveManagedBridgeFile(extPath, agent.ManagedBridgeMarker(AgentName))
}

// Check verifies whether the managed Pi tracing extension is installed.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	extPath, err := a.extensionPath(opts)
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	ok, detail := agent.CheckManagedBridgeFile(extPath, agent.ManagedBridgeMarker(AgentName))
	return agent.CheckResult{
		Installed:  ok,
		ConfigPath: extPath,
		Detail:     detail,
	}
}

// ParseHookStdin decodes the JSON payload sent by our Pi extension on agent_end.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw struct {
		SessionID      string `json:"session_id"`
		TurnID         string `json:"turn_id"`
		LeafID         string `json:"leaf_id"`
		TranscriptPath string `json:"transcript_path"`
		SessionFile    string `json:"session_file"`
		CWD            string `json:"cwd"`
		HookEventName  string `json:"hook_event_name"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse pi hook stdin: %w", err)
	}
	tp := raw.TranscriptPath
	if tp == "" {
		tp = raw.SessionFile
	}
	turnID := raw.LeafID
	if turnID == "" {
		turnID = raw.TurnID
	}
	return agent.HookEvent{
		SessionID:      raw.SessionID,
		TurnID:         turnID,
		TranscriptPath: tp,
		CWD:            raw.CWD,
		EventName:      raw.HookEventName,
	}, nil
}

// ResolveTranscript locates the Pi session JSONL file from the hook event or ~/.pi/agent/sessions.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}
	dir, err := a.piDir(agent.InstallOptions{})
	if err != nil {
		return "", err
	}
	sessionsRoot := filepath.Join(dir, "sessions")
	var best string
	var bestMod time.Time
	_ = filepath.WalkDir(sessionsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		if ev.SessionID != "" && strings.Contains(d.Name(), ev.SessionID) {
			best = path
			return filepath.SkipAll
		}
		if info, statErr := d.Info(); statErr == nil && info.ModTime().After(bestMod) {
			bestMod = info.ModTime()
			best = path
		}
		return nil
	})
	if best == "" {
		return "", fmt.Errorf("pi session jsonl not found under %s", sessionsRoot)
	}
	return best, nil
}

// ParseTranscript parses a Pi tree-structured session.jsonl file into normalized IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	return res.Turns, err
}

type piEntry struct {
	Type          string     `json:"type"`
	ID            string     `json:"id"`
	ParentID      string     `json:"parentId"`
	Timestamp     any        `json:"timestamp"`
	CWD           string     `json:"cwd"`
	Provider      string     `json:"provider"`
	ModelID       string     `json:"modelId"`
	ThinkingLevel string     `json:"thinkingLevel"`
	Message       *piMessage `json:"message"`
	LineNo        int        `json:"-"`
}

type piMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Provider   string          `json:"provider"`
	Model      string          `json:"model"`
	StopReason string          `json:"stopReason"`
	Timestamp  any             `json:"timestamp"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	IsError    bool            `json:"isError"`
	Usage      *piUsage        `json:"usage"`
}

type piUsage struct {
	Input       int64 `json:"input"`
	Output      int64 `json:"output"`
	CacheRead   int64 `json:"cacheRead"`
	CacheWrite  int64 `json:"cacheWrite"`
	TotalTokens int64 `json:"totalTokens"`
}

type piContentBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Thinking  string `json:"thinking"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments any    `json:"arguments"`
}

// ParseTranscriptWithOptions parses a Pi session.jsonl along the active tree branch.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("open pi transcript %s: %w", path, err)
	}
	defer f.Close()

	var (
		res       agent.ParseResult
		entries   []piEntry
		byID      = make(map[string]int)
		sessionID string
		cwd       string
	)

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var e piEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			res.Warnings++
			continue
		}
		e.LineNo = lineNo
		if e.Type == "session" {
			if e.ID != "" {
				sessionID = e.ID
			}
			if e.CWD != "" {
				cwd = e.CWD
			}
		}
		idx := len(entries)
		entries = append(entries, e)
		if e.ID != "" {
			byID[e.ID] = idx
		}
	}
	if err := scanner.Err(); err != nil {
		return res, fmt.Errorf("scan pi transcript: %w", err)
	}

	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}

	branch := resolveActiveBranch(entries, byID, opts.StoppedTurnID)

	type activeTurn struct {
		turn            ir.Turn
		userEntryID     string
		lastAssistID    string
		lastStopReason  string
		toolIndex       map[string]int
		finalized       bool
		lastMessageTime time.Time
	}

	var (
		turns           []*activeTurn
		cur             *activeTurn
		history         []ir.Message
		currentProvider string
		currentModel    string
		reasoningEffort string
	)

	for _, e := range branch {
		switch e.Type {
		case "model_change":
			if e.Provider != "" {
				currentProvider = e.Provider
			}
			if e.ModelID != "" {
				currentModel = e.ModelID
			}
		case "thinking_level_change":
			if e.ThinkingLevel != "" {
				reasoningEffort = e.ThinkingLevel
			}
		case "message":
			if e.Message == nil {
				continue
			}
			msg := e.Message
			ts := parseTimestamp(msg.Timestamp)
			if ts.IsZero() {
				ts = parseTimestamp(e.Timestamp)
			}

			switch msg.Role {
			case "user":
				if cur != nil {
					cur.finalized = true
				}
				userText := extractPiPlainText(msg.Content)
				userID := e.ID
				if userID == "" {
					userID = fmt.Sprintf("%s-line-%d", sessionID, e.LineNo)
				}
				t := &activeTurn{
					turn: ir.Turn{
						AgentName:       AgentName,
						SessionID:       sessionID,
						TurnID:          userID,
						Name:            AgentName + ".turn",
						CWD:             cwd,
						StartTime:       ts,
						UserInput:       userText,
						ReasoningEffort: reasoningEffort,
						LastSourceLine:  e.LineNo,
					},
					userEntryID:     userID,
					toolIndex:       make(map[string]int),
					lastMessageTime: ts,
				}
				history = append(history, ir.Message{Role: "user", Content: userText})
				turns = append(turns, t)
				cur = t

			case "assistant":
				if cur == nil {
					continue
				}
				cur.turn.LastSourceLine = e.LineNo
				if e.ID != "" {
					cur.lastAssistID = e.ID
				}
				provider := firstNonEmpty(msg.Provider, currentProvider)
				model := firstNonEmpty(msg.Model, currentModel)
				if provider != "" {
					currentProvider = provider
				}
				if model != "" {
					currentModel = model
				}

				text, thinking, toolCalls := extractPiAssistantContent(msg.Content)
				startTime := cur.lastMessageTime
				if startTime.IsZero() || (!ts.IsZero() && startTime.After(ts)) {
					startTime = ts
				}
				endTime := ts
				if endTime.IsZero() {
					endTime = startTime
				}
				outMsg := ir.Message{
					Role:      "assistant",
					Content:   text,
					Reasoning: thinking,
					ToolCalls: toolCalls,
				}
				llm := ir.LLMCall{
					ID:              firstNonEmpty(e.ID, fmt.Sprintf("%s-llm-%d", cur.userEntryID, len(cur.turn.LLMCalls)+1)),
					Provider:        provider,
					Model:           model,
					StartTime:       startTime,
					EndTime:         endTime,
					TimingEstimated: !startTime.Equal(endTime),
					Input:           append([]ir.Message(nil), history...),
					Output:          []ir.Message{outMsg},
					Usage:           normalizePiUsage(msg.Usage),
					FinishReason:    normalizePiStopReason(msg.StopReason, len(toolCalls) > 0),
					Reasoning:       thinking,
				}
				cur.turn.LLMCalls = append(cur.turn.LLMCalls, llm)
				history = append(history, outMsg)

				if text != "" {
					cur.turn.FinalOutput = text
				}
				for _, tc := range toolCalls {
					idx := len(cur.turn.ToolCalls)
					cur.turn.ToolCalls = append(cur.turn.ToolCalls, ir.ToolCall{
						CallID:    tc.ID,
						Name:      tc.Name,
						Arguments: tc.Arguments,
						StartTime: endTime,
					})
					if tc.ID != "" {
						cur.toolIndex[tc.ID] = idx
					}
				}

				cur.lastStopReason = msg.StopReason
				cur.lastMessageTime = endTime
				cur.turn.EndTime = endTime
				if msg.StopReason == "aborted" {
					cur.turn.Aborted = true
					cur.turn.StatusMessage = "aborted"
				}
				if msg.StopReason != "toolUse" && msg.StopReason != "tool_use" && len(toolCalls) == 0 {
					cur.finalized = true
				}

			case "toolResult", "tool":
				if cur == nil {
					continue
				}
				cur.turn.LastSourceLine = e.LineNo
				output := extractPiPlainText(msg.Content)
				callID := msg.ToolCallID
				if idx, ok := cur.toolIndex[callID]; ok {
					cur.turn.ToolCalls[idx].Result = output
					cur.turn.ToolCalls[idx].IsError = msg.IsError
					if msg.IsError {
						cur.turn.ToolCalls[idx].ErrorMessage = output
					}
					if !ts.IsZero() {
						cur.turn.ToolCalls[idx].EndTime = ts
					}
				} else if callID != "" || msg.ToolName != "" {
					cur.turn.ToolCalls = append(cur.turn.ToolCalls, ir.ToolCall{
						CallID:       callID,
						Name:         firstNonEmpty(msg.ToolName, "tool"),
						Result:       output,
						IsError:      msg.IsError,
						ErrorMessage: condStr(msg.IsError, output),
						StartTime:    cur.lastMessageTime,
						EndTime:      ts,
					})
				}
				history = append(history, ir.Message{
					Role:       "tool",
					ToolCallID: callID,
					Content:    output,
				})
				if !ts.IsZero() {
					cur.lastMessageTime = ts
					cur.turn.EndTime = ts
				}
			}
		}
	}

	for _, t := range turns {
		if t.lastAssistID != "" {
			// Include the final assistant entry ID so forked branches from the same user message
			// get distinct, stable deduplication keys.
			t.turn.TurnID = t.userEntryID + ":" + t.lastAssistID
		}
		if t.turn.EndTime.IsZero() {
			t.turn.EndTime = t.turn.StartTime
		}
		if t.turn.StartTime.IsZero() {
			t.turn.StartTime = t.turn.EndTime
		}
		if !t.finalized && !opts.IncludeUnfinalized {
			res.SkippedUnfinalized++
			continue
		}
		res.Turns = append(res.Turns, t.turn)
	}
	return res, nil
}

// resolveActiveBranch walks from leafID (or the last message entry) up through parentId links
// so forked/branched Pi session trees only emit the active conversation path.
func resolveActiveBranch(entries []piEntry, byID map[string]int, leafID string) []piEntry {
	if len(entries) == 0 {
		return nil
	}
	hasTreeLinks := false
	for _, e := range entries {
		if e.ID != "" && e.ParentID != "" {
			hasTreeLinks = true
			break
		}
	}
	if !hasTreeLinks {
		return entries
	}

	startIdx := -1
	if leafID != "" {
		if idx, ok := byID[leafID]; ok {
			startIdx = idx
		}
	}
	if startIdx < 0 {
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].Type == "message" && entries[i].ID != "" {
				startIdx = i
				break
			}
		}
	}
	if startIdx < 0 {
		return entries
	}

	var chain []piEntry
	visited := make(map[string]bool)
	curIdx := startIdx
	for curIdx >= 0 && curIdx < len(entries) {
		e := entries[curIdx]
		if e.ID != "" {
			if visited[e.ID] {
				break
			}
			visited[e.ID] = true
		}
		chain = append(chain, e)
		if e.ParentID == "" {
			break
		}
		parentIdx, ok := byID[e.ParentID]
		if !ok {
			break
		}
		curIdx = parentIdx
	}

	// Reverse chain to chronological order (root -> leaf).
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

func extractPiPlainText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var blocks []piContentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	}
	return ""
}

func extractPiAssistantContent(raw json.RawMessage) (text, thinking string, toolCalls []ir.MessageToolCall) {
	if len(raw) == 0 {
		return "", "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s), "", nil
	}
	var blocks []piContentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return "", "", nil
	}
	var textParts []string
	var thinkParts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				textParts = append(textParts, b.Text)
			}
		case "thinking", "reasoning":
			if strings.TrimSpace(b.Thinking) != "" {
				thinkParts = append(thinkParts, b.Thinking)
			} else if strings.TrimSpace(b.Text) != "" {
				thinkParts = append(thinkParts, b.Text)
			}
		case "toolCall", "tool_use":
			args := ""
			if b.Arguments != nil {
				if str, ok := b.Arguments.(string); ok {
					args = str
				} else if encoded, err := json.Marshal(b.Arguments); err == nil {
					args = string(encoded)
				}
			}
			toolCalls = append(toolCalls, ir.MessageToolCall{
				ID:        b.ID,
				Name:      b.Name,
				Arguments: args,
			})
		}
	}
	return strings.TrimSpace(strings.Join(textParts, "\n")), strings.TrimSpace(strings.Join(thinkParts, "\n")), toolCalls
}

func normalizePiUsage(u *piUsage) ir.TokenUsage {
	if u == nil {
		return ir.TokenUsage{}
	}
	input := u.Input
	// Pi reports additive input + cacheRead + cacheWrite (Anthropic style) when totalTokens == input + output + cacheRead + cacheWrite.
	if u.CacheRead+u.CacheWrite > 0 {
		if u.TotalTokens == 0 || u.TotalTokens >= u.Input+u.Output+u.CacheRead+u.CacheWrite {
			input = u.Input + u.CacheRead + u.CacheWrite
		}
	}
	total := u.TotalTokens
	if total == 0 {
		total = input + u.Output
	}
	return ir.TokenUsage{
		Input:      input,
		Output:     u.Output,
		Total:      total,
		CacheRead:  u.CacheRead,
		CacheWrite: u.CacheWrite,
	}
}

func normalizePiStopReason(reason string, hasToolCalls bool) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "tooluse", "tool_use", "tool_calls":
		return "tool_calls"
	case "stop", "end_turn":
		return "stop"
	case "length", "max_tokens":
		return "length"
	case "aborted", "error":
		return strings.ToLower(strings.TrimSpace(reason))
	case "":
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	default:
		return reason
	}
}

func parseTimestamp(v any) time.Time {
	switch val := v.(type) {
	case float64:
		if val <= 0 {
			return time.Time{}
		}
		if val > 1e12 {
			sec := int64(val) / 1000
			nsec := (int64(val) % 1000) * int64(time.Millisecond)
			return time.Unix(sec, nsec).UTC()
		}
		sec := int64(val)
		nsec := int64((val - float64(sec)) * float64(time.Second))
		return time.Unix(sec, nsec).UTC()
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return time.Time{}
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func condStr(cond bool, s string) string {
	if cond {
		return s
	}
	return ""
}
