package grokbuild

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName            = "grok-build"
	hookSubcommand       = "hook grok-build"
	legacyHookSubcommand = "hook cursor"
	maxHistoryChars      = 128 * 1024
)

var (
	grokBuildHookEvents = []string{
		"beforeSubmitPrompt",
		"postToolUse",
		"postToolUseFailure",
		"afterShellExecution",
		"afterFileEdit",
		"afterMCPExecution",
		"afterAgentResponse",
		"stop",
	}
	grokBuildTimestampTagRe = regexp.MustCompile(`(?s)^\s*<timestamp>(.*?)</timestamp>\s*`)
	grokBuildUserQueryTagRe = regexp.MustCompile(`(?s)<user_query>(.*?)</user_query>`)
)

// Adapter implements agent.ContextualTranscriptAdapter for Grok Build (formerly Cursor).
// Grok Build desktop app uses ~/.cursor/hooks.json (project: .cursor/hooks.json) and emits
// intermediate tool/response events across multiple hooks (beforeSubmitPrompt, postToolUse,
// postToolUseFailure, afterShellExecution, afterFileEdit, afterMCPExecution, afterAgentResponse),
// finalizing on `stop`.
// Hooks append quickly to a local per-conversation JSONL buffer; `stop` merges buffered events
// and optional local state.vscdb metadata with Grok Build's transcript into full IR turns.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests.
	HomeDir string
	// BufferDir overrides ~/.traceslice/state/grok-build-events in tests.
	BufferDir string
	// StateDBPath overrides Cursor/Grok Build's state.vscdb path in tests.
	StateDBPath string
}

// New returns a Grok Build adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Name() string     { return AgentName }
func (a *Adapter) Mode() agent.Mode { return agent.ModeHookTranscript }

// HookStdout returns an empty JSON object for Grok Build's observational/stop hooks.
func (a *Adapter) HookStdout() string {
	return "{}\n"
}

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
		return filepath.Join(opts.ProjectDir, ".cursor", "hooks.json"), nil
	}
	home, err := a.homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cursor", "hooks.json"), nil
}

func (a *Adapter) bufferDir() (string, error) {
	if a.BufferDir != "" {
		return a.BufferDir, nil
	}
	stateDir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "grok-build-events"), nil
}

func isOurHookCommand(cmd string) bool {
	return agent.MatchesHookCommand(cmd, hookSubcommand, legacyHookSubcommand)
}

// Install registers Grok Build v1 lifecycle hooks in ~/.cursor/hooks.json (or <project>/.cursor/hooks.json)
// while preserving any existing user hooks.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	path, err := a.hooksPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return agent.InstallResult{}, fmt.Errorf("create grok-build hooks dir: %w", err)
	}

	root, err := readJSONMap(path)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if _, ok := root["version"]; !ok {
		root["version"] = 1
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		hooksMap = map[string]any{}
	}

	cmd := agent.FormatShellCommand(opts.BinaryPath, "hook", AgentName)
	for _, evName := range grokBuildHookEvents {
		entries, _ := hooksMap[evName].([]any)
		updated := false
		newEntries := make([]any, 0, len(entries)+1)
		for _, rawEntry := range entries {
			entryMap, ok := rawEntry.(map[string]any)
			if !ok {
				newEntries = append(newEntries, rawEntry)
				continue
			}
			existingCmd, _ := entryMap["command"].(string)
			if isOurHookCommand(existingCmd) {
				if !updated {
					entryMap["command"] = cmd
					newEntries = append(newEntries, entryMap)
					updated = true
				}
				continue
			}
			newEntries = append(newEntries, entryMap)
		}
		if !updated {
			newEntries = append(newEntries, map[string]any{"command": cmd})
		}
		hooksMap[evName] = newEntries
	}
	root["hooks"] = hooksMap

	if err := writeJSONMap(path, root); err != nil {
		return agent.InstallResult{}, err
	}
	return agent.InstallResult{
		ConfigPath: path,
		Notes: []string{
			"Registered Grok Build lifecycle hooks (" + strings.Join(grokBuildHookEvents, ", ") + ") in " + path,
		},
	}, nil
}

// Uninstall removes our hook entries from hooks.json.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	path, err := a.hooksPath(opts)
	if err != nil {
		return err
	}
	root, err := readJSONMap(path)
	if err != nil {
		return err
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		return nil
	}
	for _, evName := range grokBuildHookEvents {
		rawList, exists := hooksMap[evName]
		if !exists {
			continue
		}
		entries, ok := rawList.([]any)
		if !ok {
			continue
		}
		kept := make([]any, 0, len(entries))
		removedAny := false
		for _, rawEntry := range entries {
			entryMap, ok := rawEntry.(map[string]any)
			if !ok {
				kept = append(kept, rawEntry)
				continue
			}
			existingCmd, _ := entryMap["command"].(string)
			if isOurHookCommand(existingCmd) {
				removedAny = true
				continue
			}
			kept = append(kept, entryMap)
		}
		if !removedAny {
			continue
		}
		if len(kept) == 0 {
			delete(hooksMap, evName)
		} else {
			hooksMap[evName] = kept
		}
	}
	root["hooks"] = hooksMap
	return writeJSONMap(path, root)
}

// Check verifies whether Grok Build's `stop` hook is registered in hooks.json.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	path, err := a.hooksPath(opts)
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	root, err := readJSONMap(path)
	if err != nil {
		return agent.CheckResult{ConfigPath: path, Detail: err.Error()}
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		return agent.CheckResult{ConfigPath: path, Detail: "Grok Build hooks not registered"}
	}
	entries, _ := hooksMap["stop"].([]any)
	for _, rawEntry := range entries {
		entryMap, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		existingCmd, _ := entryMap["command"].(string)
		if agent.MatchesHookCommand(existingCmd, hookSubcommand) {
			return agent.CheckResult{Installed: true, ConfigPath: path, Detail: "Grok Build lifecycle hooks registered"}
		}
	}
	return agent.CheckResult{ConfigPath: path, Detail: "Grok Build stop hook not registered"}
}

// ParseHookStdin decodes Grok Build's hook stdin JSON payload.
// For non-stop intermediate events (beforeSubmitPrompt / afterShellExecution / afterFileEdit / afterMCPExecution),
// it immediately buffers the event to disk and sets EventName so the collector skips exporting until `stop`.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw rawEvent
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse grok-build hook stdin: %w", err)
	}

	sid := firstNonEmpty(raw.ConversationID, raw.SessionID)
	evName := firstNonEmpty(raw.HookEventName, raw.Event)
	cwd := firstNonEmpty(raw.CWD, raw.WorkDir)
	if cwd == "" && len(raw.WorkspaceRoots) > 0 {
		cwd = raw.WorkspaceRoots[0]
	}

	// Buffer every hook event (including `stop`) so turn end timestamps, model, usage,
	// and tool outputs/durations are preserved even when the transcript omits them.
	if sid != "" && evName != "" {
		_ = a.appendBufferedEvent(sid, cwd, raw)
	}

	return agent.HookEvent{
		SessionID:      sid,
		TurnID:         raw.GenerationID,
		TranscriptPath: raw.TranscriptPath,
		CWD:            cwd,
		EventName:      evName,
	}, nil
}

// ShouldExportHookEvent returns true only on Grok Build's `stop` event; intermediate hooks only buffer locally.
func (a *Adapter) ShouldExportHookEvent(ev agent.HookEvent) bool {
	return !IsIntermediateEvent(ev.EventName)
}

// IsIntermediateEvent reports whether a Grok Build hook event should only buffer and not trigger export yet.
func IsIntermediateEvent(evName string) bool {
	return evName != "" && evName != "stop"
}

// ResolveTranscript locates either the Grok Build transcript file or our buffered event file for this conversation.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}

	if home, err := a.homeDir(); err == nil {
		var candidates []string
		for _, root := range []string{
			filepath.Join(home, ".cursor", "projects"),
			filepath.Join(home, ".grok", "projects"),
		} {
			_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
					return nil
				}
				if !strings.Contains(p, "agent-transcripts") {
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
		}
		if len(candidates) > 0 {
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
	}

	// Fallback: synthesize turns purely from buffered Grok Build hook events.
	if ev.SessionID != "" {
		if bufPath, err := a.bufferFilePath(ev.SessionID); err == nil {
			if _, err := os.Stat(bufPath); err == nil {
				return bufPath, nil
			}
		}
	}
	return "", fmt.Errorf("no grok-build transcript or event buffer found for conversation %q", ev.SessionID)
}

// ParseTranscript parses a Grok Build transcript JSONL (or buffered hook event JSONL)
// and merges any buffered shell/file-edit/MCP tool events into the corresponding IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		return nil, err
	}
	return res.Turns, nil
}

// ParseTranscriptWithOptions parses a Grok Build transcript JSONL with diagnostic logging.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("open grok-build transcript %s: %w", path, err)
	}
	defer f.Close()

	var (
		turns    []ir.Turn
		cur      *ir.Turn
		turnIdx  int
		sid      = strings.TrimSuffix(filepath.Base(path), ".jsonl")
		history  []ir.Message
		lineNo   int
		warnings int
	)

	warn := func(msg string, args ...any) {
		warnings++
		if opts.Logger != nil {
			opts.Logger.Warn(msg, args...)
		}
	}

	flushTurn := func() {
		if cur == nil {
			return
		}
		if cur.EndTime.IsZero() {
			cur.EndTime = cur.StartTime
		}
		turns = append(turns, *cur)
		cur = nil
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		// 1. Try buffered Grok Build hook event first.
		var ev bufferedRecord
		if json.Unmarshal([]byte(line), &ev) == nil && ev.HookEventName != "" {
			ts := parseTimestamp(ev.Timestamp)
			if ev.ConversationID != "" {
				sid = ev.ConversationID
			}
			switch ev.HookEventName {
			case "beforeSubmitPrompt":
				flushTurn()
				turnIdx++
				cur = &ir.Turn{
					AgentName:      AgentName,
					SessionID:      sid,
					TurnID:         fmt.Sprintf("grok-build-turn-%d", turnIdx),
					Name:           fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
					CWD:            ev.CWD,
					StartTime:      ts,
					EndTime:        ts,
					UserInput:      ev.Prompt,
					Metadata:       map[string]string{AgentName + ".turn_number": strconv.Itoa(turnIdx)},
					LastSourceLine: lineNo,
				}
			case "postToolUse", "postToolUseFailure", "afterShellExecution", "afterFileEdit", "afterMCPExecution":
				if cur == nil {
					turnIdx++
					cur = &ir.Turn{
						AgentName: AgentName,
						SessionID: sid,
						TurnID:    fmt.Sprintf("grok-build-turn-%d", turnIdx),
						Name:      fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
						CWD:       ev.CWD,
						StartTime: ts,
						EndTime:   ts,
						Metadata:  map[string]string{AgentName + ".turn_number": strconv.Itoa(turnIdx)},
					}
				}
				if tc, ok := bufferedEventToToolCall(ev, lineNo); ok {
					cur.ToolCalls = append(cur.ToolCalls, tc)
				}
				if !ts.IsZero() && ts.After(cur.EndTime) {
					cur.EndTime = ts
				}
				cur.LastSourceLine = lineNo
			case "afterAgentResponse", "stop":
				if cur != nil && !ts.IsZero() && ts.After(cur.EndTime) {
					cur.EndTime = ts
					cur.LastSourceLine = lineNo
				}
			}
			continue
		}

		// 2. Parse Grok Build transcript line: supports both real nested {role, message: {content: [...]}}
		//    + {type: "turn_ended", status, error} and flat {id, role, model, timestamp, content}.
		var msg transcriptLine
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			warn("grok-build: skipping malformed JSONL line", "file", filepath.Base(path), "line", lineNo, "err", err)
			continue
		}

		if msg.Type == "turn_ended" {
			if cur != nil {
				status := strings.ToLower(strings.TrimSpace(msg.Status))
				errStr := flattenMessageContent(msg.Error)
				if status == "aborted" || status == "canceled" || status == "cancelled" || status == "error" || errStr != "" {
					cur.Aborted = true
					if errStr != "" {
						cur.StatusMessage = errStr
					} else if status != "" {
						cur.StatusMessage = "Turn ended with status: " + status
					}
				}
				cur.LastSourceLine = lineNo
				flushTurn()
			}
			continue
		}

		ts := parseTimestamp(msg.Timestamp)
		rawContent := msg.Content
		if len(rawContent) == 0 && msg.Message != nil {
			rawContent = msg.Message.Content
		}
		model := msg.Model
		if model == "" && msg.Message != nil {
			model = msg.Message.Model
		}

		switch strings.ToLower(msg.Role) {
		case "user":
			rawText := flattenMessageContent(rawContent)
			embeddedTS, text := cleanUserText(rawText)
			if ts.IsZero() && !embeddedTS.IsZero() {
				ts = embeddedTS
			}
			if strings.TrimSpace(text) == "" {
				continue
			}
			flushTurn()
			turnIdx++
			turnID := msg.ID
			if turnID == "" {
				turnID = fmt.Sprintf("grok-build-turn-%d", turnIdx)
			}
			cur = &ir.Turn{
				AgentName:      AgentName,
				SessionID:      sid,
				TurnID:         turnID,
				Name:           fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
				StartTime:      ts,
				EndTime:        ts,
				UserInput:      text,
				Metadata:       map[string]string{AgentName + ".turn_number": strconv.Itoa(turnIdx)},
				LastSourceLine: lineNo,
			}
			history = appendCappedHistory(history, ir.Message{Role: "user", Content: text})

		case "assistant":
			if cur == nil {
				turnIdx++
				cur = &ir.Turn{
					AgentName: AgentName,
					SessionID: sid,
					TurnID:    fmt.Sprintf("grok-build-turn-%d", turnIdx),
					Name:      fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
					StartTime: ts,
					EndTime:   ts,
					Metadata:  map[string]string{AgentName + ".turn_number": strconv.Itoa(turnIdx)},
				}
			}
			text, thinking, toolUses := parseAssistantContent(rawContent)
			if strings.TrimSpace(text) == "" && strings.TrimSpace(thinking) == "" && len(toolUses) == 0 {
				continue
			}

			outMsg := ir.Message{
				Role:      "assistant",
				Content:   text,
				Reasoning: thinking,
			}
			finishReason := "stop"
			if len(toolUses) > 0 {
				finishReason = "tool_calls"
			}
			for i, tu := range toolUses {
				callID := tu.ID
				if callID == "" {
					callID = fmt.Sprintf("grok-build-tc-%d-%d", lineNo, i)
				}
				outMsg.ToolCalls = append(outMsg.ToolCalls, ir.MessageToolCall{
					ID:        callID,
					Name:      tu.Name,
					Arguments: tu.Arguments,
				})
				cur.ToolCalls = append(cur.ToolCalls, ir.ToolCall{
					CallID:    callID,
					Name:      tu.Name,
					Arguments: tu.Arguments,
					StartTime: ts,
					EndTime:   ts,
				})
			}

			usage := extractTranscriptUsage(msg)
			cur.LLMCalls = append(cur.LLMCalls, ir.LLMCall{
				ID:           fmt.Sprintf("grok-build-llm-%d", lineNo),
				Provider:     inferProvider(model),
				Model:        model,
				StartTime:    ts,
				EndTime:      ts,
				Input:        cloneMessages(history),
				Output:       []ir.Message{outMsg},
				Usage:        usage,
				FinishReason: finishReason,
			})
			history = appendCappedHistory(history, outMsg)

			if strings.TrimSpace(text) != "" {
				cur.FinalOutput = text
			}
			if !ts.IsZero() && ts.After(cur.EndTime) {
				cur.EndTime = ts
			}
			cur.LastSourceLine = lineNo
		}
	}
	if err := scanner.Err(); err != nil {
		return agent.ParseResult{}, fmt.Errorf("scan grok-build transcript %s: %w", path, err)
	}
	flushTurn()

	// If we parsed a Grok Build transcript file (not the buffer itself), enrich with
	// local state.vscdb metadata and buffered hook events per-turn.
	if bufPath, err := a.bufferFilePath(sid); err == nil && bufPath != path && len(turns) > 0 {
		if vscdbTurns := a.readVSCDBTurns(sid); len(vscdbTurns) > 0 {
			mergeVSCDBTurns(turns, vscdbTurns)
		}
		if bufferedTurns := a.readBufferedTurns(bufPath); len(bufferedTurns) > 0 {
			mergeBufferedTurns(turns, bufferedTurns)
		}
	}
	finalizeTurns(turns)
	return agent.ParseResult{
		Turns:    turns,
		Warnings: warnings,
	}, nil
}

type bufferedTurn struct {
	StartTime   time.Time
	EndTime     time.Time
	CWD         string
	Model       string
	LLMEndTimes []time.Time
	LLMUsages   []ir.TokenUsage
	StopUsage   *ir.TokenUsage
	Tools       []ir.ToolCall
}

func mergeVSCDBTurns(turns []ir.Turn, vscdb []vscdbTurn) {
	offset := len(turns) - len(vscdb)
	for i, vt := range vscdb {
		ti := i + offset
		if ti < 0 || ti >= len(turns) {
			continue
		}
		t := &turns[ti]
		if !vt.StartTime.IsZero() && (t.StartTime.IsZero() || vt.StartTime.Before(t.StartTime)) {
			t.StartTime = vt.StartTime
		}
		if !vt.EndTime.IsZero() && (t.EndTime.IsZero() || vt.EndTime.After(t.EndTime)) {
			t.EndTime = vt.EndTime
		}
		if t.ReasoningEffort == "" && vt.ReasoningEffort != "" {
			t.ReasoningEffort = vt.ReasoningEffort
		}
		if vt.ContextTokensUsed > 0 {
			if t.Metadata == nil {
				t.Metadata = map[string]string{}
			}
			t.Metadata[AgentName+".context_tokens_used"] = strconv.FormatInt(vt.ContextTokensUsed, 10)
		}
		if vt.Model != "" {
			applyModelToTurn(t, vt.Model)
		}
		if len(vt.LLMUsages) > 0 {
			applyUsagesToTurn(t, vt.LLMUsages)
		}
		if len(vt.Tools) > 0 {
			mergeToolCallsIntoTurn(t, vt.Tools, false)
		}
		if len(vt.LLMEndTimes) > 0 {
			applyLLMEndTimesToTurn(t, vt.LLMEndTimes)
		}
	}
}

func mergeBufferedTurns(turns []ir.Turn, buffered []bufferedTurn) {
	// Align buffered turns with parsed transcript turns from the end when counts differ
	// (e.g. if hooks were installed mid-conversation).
	offset := len(turns) - len(buffered)
	for i, bt := range buffered {
		ti := i + offset
		if ti < 0 || ti >= len(turns) {
			continue
		}
		t := &turns[ti]
		if t.CWD == "" && bt.CWD != "" {
			t.CWD = bt.CWD
		}
		if !bt.StartTime.IsZero() && (t.StartTime.IsZero() || bt.StartTime.Before(t.StartTime)) {
			t.StartTime = bt.StartTime
		}
		if !bt.EndTime.IsZero() && (t.EndTime.IsZero() || bt.EndTime.After(t.EndTime)) {
			t.EndTime = bt.EndTime
		}
		if bt.Model != "" {
			applyModelToTurn(t, bt.Model)
		}
		usages := bt.LLMUsages
		if len(usages) == 0 && bt.StopUsage != nil {
			usages = []ir.TokenUsage{*bt.StopUsage}
		}
		if len(usages) > 0 {
			applyUsagesToTurn(t, usages)
		}
		if len(bt.Tools) > 0 {
			mergeToolCallsIntoTurn(t, bt.Tools, true)
		}
		if len(bt.LLMEndTimes) > 0 {
			applyLLMEndTimesToTurn(t, bt.LLMEndTimes)
		}
	}
}

func applyModelToTurn(t *ir.Turn, model string) {
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	prov := inferProvider(model)
	for i := range t.LLMCalls {
		if t.LLMCalls[i].Model == "" {
			t.LLMCalls[i].Model = model
		}
		if t.LLMCalls[i].Provider == "" {
			t.LLMCalls[i].Provider = inferProvider(t.LLMCalls[i].Model)
			if t.LLMCalls[i].Provider == "" {
				t.LLMCalls[i].Provider = prov
			}
		}
	}
}

func applyUsagesToTurn(t *ir.Turn, usages []ir.TokenUsage) {
	if len(t.LLMCalls) == 0 || len(usages) == 0 {
		return
	}
	if len(usages) == len(t.LLMCalls) {
		for i := range t.LLMCalls {
			if isEmptyUsage(t.LLMCalls[i].Usage) {
				t.LLMCalls[i].Usage = usages[i]
			}
		}
		return
	}
	// Align from the end when fewer usage records exist (e.g. a single turn-level usage on stop).
	offset := len(t.LLMCalls) - len(usages)
	for i, u := range usages {
		li := i + offset
		if li >= 0 && li < len(t.LLMCalls) && isEmptyUsage(t.LLMCalls[li].Usage) {
			t.LLMCalls[li].Usage = u
		}
	}
}

func isEmptyUsage(u ir.TokenUsage) bool {
	return u.Input == 0 && u.Output == 0 && u.Total == 0 && u.CacheRead == 0 && u.CacheWrite == 0 && u.Reasoning == 0
}

func applyLLMEndTimesToTurn(t *ir.Turn, endTimes []time.Time) {
	if len(t.LLMCalls) == 0 || len(endTimes) == 0 {
		return
	}
	if len(endTimes) == len(t.LLMCalls) {
		for i := range t.LLMCalls {
			if t.LLMCalls[i].EndTime.IsZero() {
				t.LLMCalls[i].EndTime = endTimes[i]
			}
		}
		return
	}
	// Map monotonically onto LLMCalls when bubble counts differ (e.g. thinking + text bubbles).
	if len(endTimes) > len(t.LLMCalls) {
		for i := range t.LLMCalls {
			idx := (i+1)*len(endTimes)/len(t.LLMCalls) - 1
			if idx < 0 {
				idx = 0
			}
			if idx >= len(endTimes) {
				idx = len(endTimes) - 1
			}
			if t.LLMCalls[i].EndTime.IsZero() {
				t.LLMCalls[i].EndTime = endTimes[idx]
			}
		}
	}
}

func canonicalToolName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	switch n {
	case "read", "read_file", "read_file_v2", "readfile":
		return "read"
	case "glob", "glob_file_search", "file_search", "list_dir":
		return "glob"
	case "grep", "ripgrep_raw_search", "grep_search", "codebase_search":
		return "grep"
	case "shell", "bash", "run_terminal_cmd", "run_terminal_command":
		return "shell"
	case "edit", "write", "file_edit", "edit_file", "edit_file_v2", "search_replace", "write_file":
		return "edit"
	case "getdynamictools", "get_mcp_tools":
		return "get_mcp_tools"
	default:
		return n
	}
}

func canonicalToolNameWithArgs(name, args string) string {
	canon := canonicalToolName(name)
	if canon == "grep" {
		// Grok Build internally implements Glob via Grep(pattern="", glob="**/...", output_mode="files_with_matches")
		// in postToolUse hooks, while the transcript records the tool_use as "Glob".
		var m map[string]any
		if json.Unmarshal([]byte(args), &m) == nil {
			pat, _ := m["pattern"].(string)
			glob, _ := m["glob"].(string)
			mode, _ := m["output_mode"].(string)
			if strings.TrimSpace(pat) == "" && (strings.TrimSpace(glob) != "" || mode == "files_with_matches") {
				return "glob"
			}
		}
	}
	return canon
}

func normalizeGlobPattern(p string) string {
	p = strings.TrimSpace(p)
	for strings.HasPrefix(p, "**/") {
		p = strings.TrimPrefix(p, "**/")
	}
	return p
}

func extractToolMatchKey(canon, args string) string {
	args = strings.TrimSpace(args)
	if args == "" {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		if canon == "shell" || canon == "read" || canon == "edit" {
			return args
		}
		return ""
	}
	strField := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	switch canon {
	case "read", "edit":
		if p := strField("path", "file_path", "filePath", "target_file", "file"); p != "" {
			return filepath.Clean(p)
		}
	case "glob":
		if g := strField("glob_pattern", "glob", "pattern"); g != "" {
			return normalizeGlobPattern(g)
		}
	case "grep":
		if p := strField("pattern", "query"); p != "" {
			return p + "|" + normalizeGlobPattern(strField("glob", "path"))
		}
	case "shell":
		if c := strField("command", "cmd"); c != "" {
			return c
		}
	}
	return ""
}

// mergeToolCallsIntoTurn enriches transcript-parsed ToolCalls with Result/Error/Timing from
// incoming tool records, matching by CallID, then by (canonical tool name + argument key)
// so out-of-order parallel tool completions never swap outputs, and finally by sequential name.
// If appendUnmatched is true (for buffered hook events), any unmatched incoming tools are appended.
func mergeToolCallsIntoTurn(t *ir.Turn, incoming []ir.ToolCall, appendUnmatched bool) {
	used := make([]bool, len(t.ToolCalls))
	dstCanon := make([]string, len(t.ToolCalls))
	dstKey := make([]string, len(t.ToolCalls))
	for i := range t.ToolCalls {
		dstCanon[i] = canonicalToolNameWithArgs(t.ToolCalls[i].Name, t.ToolCalls[i].Arguments)
		dstKey[i] = extractToolMatchKey(dstCanon[i], t.ToolCalls[i].Arguments)
	}

	for _, inc := range incoming {
		matchedIdx := -1
		incID := firstLineID(inc.CallID)
		incCanon := canonicalToolNameWithArgs(inc.Name, inc.Arguments)
		incKey := extractToolMatchKey(incCanon, inc.Arguments)

		// 1. Exact CallID match.
		if incID != "" {
			for i := range t.ToolCalls {
				if !used[i] && firstLineID(t.ToolCalls[i].CallID) == incID {
					matchedIdx = i
					break
				}
			}
		}
		// 2. Canonical tool name + argument key match (handles concurrent out-of-order completion
		//    and Grok Build's Glob-as-Grep postToolUse mapping).
		if matchedIdx < 0 && incKey != "" {
			for i := range t.ToolCalls {
				if !used[i] && dstCanon[i] == incCanon && dstKey[i] == incKey {
					matchedIdx = i
					break
				}
			}
		}
		// 3. Fallback: canonical tool name sequential match.
		if matchedIdx < 0 {
			for i := range t.ToolCalls {
				if !used[i] && dstCanon[i] == incCanon {
					matchedIdx = i
					break
				}
			}
		}
		if matchedIdx >= 0 {
			used[matchedIdx] = true
			dst := &t.ToolCalls[matchedIdx]
			if inc.Result != "" && dst.Result == "" {
				dst.Result = inc.Result
			}
			if inc.IsError && !dst.IsError {
				dst.IsError = true
				if dst.ErrorMessage == "" {
					dst.ErrorMessage = inc.ErrorMessage
				}
			}
			if !inc.StartTime.IsZero() && dst.StartTime.IsZero() {
				dst.StartTime = inc.StartTime
			}
			if !inc.EndTime.IsZero() && (dst.EndTime.IsZero() || inc.EndTime.After(dst.EndTime)) {
				dst.EndTime = inc.EndTime
			}
			if !dst.StartTime.IsZero() && dst.EndTime.Before(dst.StartTime) {
				dst.EndTime = dst.StartTime
			}
			continue
		}
		if appendUnmatched {
			t.ToolCalls = append(t.ToolCalls, inc)
			used = append(used, true)
			dstCanon = append(dstCanon, incCanon)
			dstKey = append(dstKey, incKey)
		}
	}
}

// rebuildLLMInputs reconstructs each LLMCall's Input message history across turns,
// injecting role="tool" messages (with populated results from postToolUse / state.vscdb)
// immediately after every assistant message that emitted tool_calls.
func rebuildLLMInputs(turns []ir.Turn) {
	var history []ir.Message
	for i := range turns {
		t := &turns[i]
		if strings.TrimSpace(t.UserInput) != "" {
			history = appendCappedHistory(history, ir.Message{
				Role:    "user",
				Content: t.UserInput,
			})
		}
		toolByID := make(map[string]ir.ToolCall, len(t.ToolCalls))
		for _, tc := range t.ToolCalls {
			if tc.CallID != "" {
				toolByID[tc.CallID] = tc
			}
		}
		for j := range t.LLMCalls {
			lc := &t.LLMCalls[j]
			lc.Input = cloneMessages(history)
			for _, outMsg := range lc.Output {
				history = appendCappedHistory(history, outMsg)
				for _, mtc := range outMsg.ToolCalls {
					content := ""
					if tc, ok := toolByID[mtc.ID]; ok {
						content = tc.Result
						if content == "" && tc.ErrorMessage != "" {
							content = tc.ErrorMessage
						}
					}
					history = appendCappedHistory(history, ir.Message{
						Role:       "tool",
						ToolCallID: mtc.ID,
						Content:    content,
					})
				}
			}
		}
	}
}

// finalizeTurns reconstructs missing LLMCall/ToolCall timestamps within each turn's
// [StartTime, EndTime] window so spans have realistic non-zero durations when turn bounds exist,
// and rebuilds LLMCall.Input histories to include tool result messages populated by hooks/state.vscdb.
func finalizeTurns(turns []ir.Turn) {
	rebuildLLMInputs(turns)
	for i := range turns {
		t := &turns[i]
		// Ensure turn bounds encompass all child spans.
		for _, tc := range t.ToolCalls {
			if !tc.StartTime.IsZero() && (t.StartTime.IsZero() || tc.StartTime.Before(t.StartTime)) {
				t.StartTime = tc.StartTime
			}
			if !tc.EndTime.IsZero() && (t.EndTime.IsZero() || tc.EndTime.After(t.EndTime)) {
				t.EndTime = tc.EndTime
			}
		}
		for _, lc := range t.LLMCalls {
			if !lc.StartTime.IsZero() && (t.StartTime.IsZero() || lc.StartTime.Before(t.StartTime)) {
				t.StartTime = lc.StartTime
			}
			if !lc.EndTime.IsZero() && (t.EndTime.IsZero() || lc.EndTime.After(t.EndTime)) {
				t.EndTime = lc.EndTime
			}
		}
		if t.StartTime.IsZero() || !t.EndTime.After(t.StartTime) || len(t.LLMCalls) == 0 {
			continue
		}

		// Build map from CallID -> ToolCall for fast lookup of each LLMCall's emitted tool calls.
		toolByID := make(map[string]ir.ToolCall, len(t.ToolCalls))
		for _, tc := range t.ToolCalls {
			if tc.CallID != "" {
				toolByID[tc.CallID] = tc
			}
		}

		cursor := t.StartTime
		for j := range t.LLMCalls {
			lc := &t.LLMCalls[j]
			if lc.StartTime.IsZero() {
				lc.StartTime = cursor
				lc.TimingEstimated = true
			}
			// If EndTime is missing, infer from the earliest tool call emitted by this LLM step,
			// or from the turn EndTime for the final LLM call.
			if lc.EndTime.IsZero() || !lc.EndTime.After(lc.StartTime) {
				var earliestTool time.Time
				var latestToolEnd time.Time
				for _, outMsg := range lc.Output {
					for _, mtc := range outMsg.ToolCalls {
						if tc, ok := toolByID[mtc.ID]; ok {
							if !tc.StartTime.IsZero() && (earliestTool.IsZero() || tc.StartTime.Before(earliestTool)) {
								earliestTool = tc.StartTime
							}
							if !tc.EndTime.IsZero() && tc.EndTime.After(latestToolEnd) {
								latestToolEnd = tc.EndTime
							}
						}
					}
				}
				if !earliestTool.IsZero() && earliestTool.After(lc.StartTime) {
					lc.EndTime = earliestTool
					lc.TimingEstimated = true
				} else if j == len(t.LLMCalls)-1 && t.EndTime.After(lc.StartTime) {
					lc.EndTime = t.EndTime
					lc.TimingEstimated = true
				}
				if !latestToolEnd.IsZero() && latestToolEnd.After(cursor) {
					cursor = latestToolEnd
				} else if !lc.EndTime.IsZero() && lc.EndTime.After(cursor) {
					cursor = lc.EndTime
				}
			} else {
				// Advance cursor past this LLMCall and any tool calls it emitted.
				if lc.EndTime.After(cursor) {
					cursor = lc.EndTime
				}
				for _, outMsg := range lc.Output {
					for _, mtc := range outMsg.ToolCalls {
						if tc, ok := toolByID[mtc.ID]; ok && !tc.EndTime.IsZero() && tc.EndTime.After(cursor) {
							cursor = tc.EndTime
						}
					}
				}
			}
		}

		// Fallback: if any intermediate LLMCalls still have zero duration inside a positive turn window,
		// distribute them evenly across the remaining gap up to the next known boundary.
		for j := range t.LLMCalls {
			lc := &t.LLMCalls[j]
			if !lc.StartTime.IsZero() && lc.EndTime.After(lc.StartTime) {
				continue
			}
			nextBound := t.EndTime
			for k := j + 1; k < len(t.LLMCalls); k++ {
				if !t.LLMCalls[k].StartTime.IsZero() && t.LLMCalls[k].StartTime.After(lc.StartTime) {
					nextBound = t.LLMCalls[k].StartTime
					break
				}
			}
			if !lc.StartTime.IsZero() && nextBound.After(lc.StartTime) {
				// Split evenly across consecutive zero-duration calls up to nextBound.
				spanCount := 1
				for k := j + 1; k < len(t.LLMCalls); k++ {
					if t.LLMCalls[k].EndTime.After(t.LLMCalls[k].StartTime) {
						break
					}
					spanCount++
				}
				sliceDur := nextBound.Sub(lc.StartTime) / time.Duration(spanCount)
				if sliceDur > 0 {
					base := lc.StartTime
					for k := 0; k < spanCount; k++ {
						t.LLMCalls[j+k].StartTime = base.Add(time.Duration(k) * sliceDur)
						t.LLMCalls[j+k].EndTime = base.Add(time.Duration(k+1) * sliceDur)
						t.LLMCalls[j+k].TimingEstimated = true
					}
				}
			}
		}
	}
}

func (a *Adapter) bufferFilePath(sessionID string) (string, error) {
	dir, err := a.bufferDir()
	if err != nil {
		return "", err
	}
	safe := strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(sessionID)
	return filepath.Join(dir, safe+".jsonl"), nil
}

func (a *Adapter) appendBufferedEvent(sessionID, cwd string, raw rawEvent) error {
	p, err := a.bufferFilePath(sessionID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	output := raw.Output
	if output == "" && len(raw.ToolOutput) > 0 {
		output = flattenMessageContent(raw.ToolOutput)
	}
	if output == "" && len(raw.ToolResponse) > 0 {
		output = flattenMessageContent(raw.ToolResponse)
	}
	if output == "" && (raw.Stdout != "" || raw.Stderr != "") {
		output = strings.TrimSpace(strings.Join(nonEmpty(raw.Stdout, raw.Stderr), "\n"))
	}
	if output == "" && len(raw.ResultJSON) > 0 {
		output = flattenMessageContent(raw.ResultJSON)
	}
	summary := raw.Summary
	if summary == "" && len(raw.Edits) > 0 {
		summary = fmt.Sprintf("%d edit(s)", len(raw.Edits))
	}
	dur := raw.Duration
	if dur == 0 {
		dur = raw.DurationMs
	}
	if dur == 0 {
		dur = raw.DurationMsCamel
	}
	errMsg := flattenMessageContent(raw.Error)
	if errMsg == "" {
		errMsg = raw.ErrorMessage
	}
	rec := bufferedRecord{
		Timestamp:      time.Now().UTC().Format(time.RFC3339Nano),
		ConversationID: sessionID,
		HookEventName:  firstNonEmpty(raw.HookEventName, raw.Event),
		CWD:            cwd,
		Model:          firstNonEmpty(raw.Model, raw.ModelName, raw.ModelNameCamel),
		Prompt:         raw.Prompt,
		Command:        raw.Command,
		Output:         output,
		ExitCode:       raw.ExitCode,
		DurationMs:     dur,
		FilePath:       raw.FilePath,
		Summary:        summary,
		ToolName:       raw.ToolName,
		ToolUseID:      firstNonEmpty(raw.ToolUseID, raw.ToolUseIDCamel, raw.CallID),
		MCPServerName:  raw.MCPServerName,
		ToolInput:      raw.ToolInput,
		IsError:        raw.IsError || errMsg != "",
		ErrorMessage:   errMsg,
		Usage:          extractRawUsage(raw),
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

func (a *Adapter) readBufferedTurns(path string) []bufferedTurn {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var turns []bufferedTurn
	var cur *bufferedTurn
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		var ev bufferedRecord
		if json.Unmarshal(scanner.Bytes(), &ev) != nil {
			continue
		}
		ts := parseTimestamp(ev.Timestamp)
		if ev.HookEventName == "beforeSubmitPrompt" {
			if cur != nil {
				turns = append(turns, *cur)
			}
			cur = &bufferedTurn{
				StartTime: ts,
				EndTime:   ts,
				CWD:       ev.CWD,
				Model:     ev.Model,
			}
			continue
		}
		if ev.HookEventName == "afterAgentResponse" || ev.HookEventName == "stop" {
			if cur == nil {
				cur = &bufferedTurn{StartTime: ts, EndTime: ts, CWD: ev.CWD, Model: ev.Model}
			}
			if cur.Model == "" && ev.Model != "" {
				cur.Model = ev.Model
			}
			if !ts.IsZero() && ts.After(cur.EndTime) {
				cur.EndTime = ts
			}
			if ev.HookEventName == "afterAgentResponse" {
				if !ts.IsZero() {
					cur.LLMEndTimes = append(cur.LLMEndTimes, ts)
				}
				if ev.Usage != nil && !isEmptyUsage(*ev.Usage) {
					cur.LLMUsages = append(cur.LLMUsages, *ev.Usage)
				}
			} else if ev.HookEventName == "stop" {
				if ev.Usage != nil && !isEmptyUsage(*ev.Usage) {
					u := *ev.Usage
					cur.StopUsage = &u
				}
			}
			continue
		}
		if tc, ok := bufferedEventToToolCall(ev, lineNo); ok {
			if cur == nil {
				cur = &bufferedTurn{StartTime: tc.StartTime, EndTime: tc.EndTime, CWD: ev.CWD, Model: ev.Model}
			}
			if cur.Model == "" && ev.Model != "" {
				cur.Model = ev.Model
			}
			cur.Tools = append(cur.Tools, tc)
			if !tc.EndTime.IsZero() && tc.EndTime.After(cur.EndTime) {
				cur.EndTime = tc.EndTime
			}
		}
	}
	if cur != nil {
		turns = append(turns, *cur)
	}
	return turns
}

func bufferedEventToToolCall(ev bufferedRecord, lineNo int) (ir.ToolCall, bool) {
	endTS := parseTimestamp(ev.Timestamp)
	startTS := endTS
	if !endTS.IsZero() && ev.DurationMs > 0 {
		startTS = endTS.Add(-time.Duration(ev.DurationMs * float64(time.Millisecond)))
	}

	switch ev.HookEventName {
	case "postToolUse", "postToolUseFailure":
		name := ev.ToolName
		if name == "" {
			name = "tool"
		}
		callID := firstLineID(ev.ToolUseID)
		if callID == "" {
			callID = fmt.Sprintf("tool-%d", lineNo)
		}
		isErr := ev.HookEventName == "postToolUseFailure" || ev.IsError
		errMsg := ev.ErrorMessage
		if isErr && errMsg == "" {
			errMsg = ev.Output
		}
		return ir.ToolCall{
			CallID:       callID,
			Name:         name,
			Arguments:    flattenRawJSON(ev.ToolInput),
			Result:       ev.Output,
			IsError:      isErr,
			ErrorMessage: errMsg,
			StartTime:    startTS,
			EndTime:      endTS,
		}, true
	case "afterShellExecution":
		isErr := ev.ExitCode != nil && *ev.ExitCode != 0
		errMsg := ""
		if isErr {
			errMsg = fmt.Sprintf("exit code %d", *ev.ExitCode)
		}
		return ir.ToolCall{
			CallID:       fmt.Sprintf("shell-%d", lineNo),
			Name:         "shell",
			Arguments:    ev.Command,
			Result:       ev.Output,
			IsError:      isErr,
			ErrorMessage: errMsg,
			StartTime:    startTS,
			EndTime:      endTS,
		}, true
	case "afterFileEdit":
		return ir.ToolCall{
			CallID:    fmt.Sprintf("edit-%d", lineNo),
			Name:      "file_edit",
			Arguments: ev.FilePath,
			Result:    ev.Summary,
			StartTime: startTS,
			EndTime:   endTS,
		}, true
	case "afterMCPExecution":
		name := ev.ToolName
		if name == "" {
			name = "mcp_tool"
		}
		if ev.MCPServerName != "" && !strings.Contains(name, "/") {
			name = ev.MCPServerName + "/" + name
		}
		return ir.ToolCall{
			CallID:    fmt.Sprintf("mcp-%d", lineNo),
			Name:      name,
			Arguments: flattenRawJSON(ev.ToolInput),
			Result:    ev.Output,
			StartTime: startTS,
			EndTime:   endTS,
		}, true
	default:
		return ir.ToolCall{}, false
	}
}

type rawUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	PromptTokens       int64 `json:"prompt_tokens"`
	InputTokensCamel   int64 `json:"inputTokens"`
	OutputTokens       int64 `json:"output_tokens"`
	CompletionTokens   int64 `json:"completion_tokens"`
	OutputTokensCamel  int64 `json:"outputTokens"`
	TotalTokens        int64 `json:"total_tokens"`
	TotalTokensCamel   int64 `json:"totalTokens"`
	CacheRead          int64 `json:"cache_read_input_tokens"`
	CacheReadCamel     int64 `json:"cacheReadTokens"`
	CacheWrite         int64 `json:"cache_creation_input_tokens"`
	CacheWriteCamel    int64 `json:"cacheWriteTokens"`
	ReasoningTokens    int64 `json:"reasoning_tokens"`
	ReasoningCamel     int64 `json:"reasoningTokens"`
}

func (u *rawUsage) toIR() ir.TokenUsage {
	if u == nil {
		return ir.TokenUsage{}
	}
	in := firstPositive(u.InputTokens, u.PromptTokens, u.InputTokensCamel)
	out := firstPositive(u.OutputTokens, u.CompletionTokens, u.OutputTokensCamel)
	tot := firstPositive(u.TotalTokens, u.TotalTokensCamel)
	cr := firstPositive(u.CacheRead, u.CacheReadCamel)
	cw := firstPositive(u.CacheWrite, u.CacheWriteCamel)
	reas := firstPositive(u.ReasoningTokens, u.ReasoningCamel)
	if tot == 0 && (in > 0 || out > 0) {
		tot = in + out
	}
	return ir.TokenUsage{
		Input:      in,
		Output:     out,
		Total:      tot,
		CacheRead:  cr,
		CacheWrite: cw,
		Reasoning:  reas,
	}
}

func firstPositive(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func extractRawUsage(raw rawEvent) *ir.TokenUsage {
	u := raw.Usage.toIR()
	if isEmptyUsage(u) {
		u = (&rawUsage{
			InputTokens:  raw.InputTokens,
			OutputTokens: raw.OutputTokens,
			TotalTokens:  raw.TotalTokens,
		}).toIR()
	}
	if isEmptyUsage(u) {
		return nil
	}
	return &u
}

func extractTranscriptUsage(msg transcriptLine) ir.TokenUsage {
	if msg.Usage != nil {
		if u := msg.Usage.toIR(); !isEmptyUsage(u) {
			return u
		}
	}
	if msg.Message != nil && msg.Message.Usage != nil {
		return msg.Message.Usage.toIR()
	}
	return ir.TokenUsage{}
}

type rawEvent struct {
	ConversationID  string            `json:"conversation_id"`
	SessionID       string            `json:"session_id"`
	GenerationID    string            `json:"generation_id"`
	TranscriptPath  string            `json:"transcript_path"`
	HookEventName   string            `json:"hook_event_name"`
	Event           string            `json:"event"`
	Status          string            `json:"status"`
	CWD             string            `json:"cwd"`
	WorkDir         string            `json:"work_dir"`
	WorkspaceRoots  []string          `json:"workspace_roots"`
	Model           string            `json:"model"`
	ModelName       string            `json:"model_name"`
	ModelNameCamel  string            `json:"modelName"`
	Prompt          string            `json:"prompt"`
	Command         string            `json:"command"`
	Output          string            `json:"output"`
	Stdout          string            `json:"stdout"`
	Stderr          string            `json:"stderr"`
	ExitCode        *int              `json:"exit_code"`
	Duration        float64           `json:"duration"`
	DurationMs      float64           `json:"duration_ms"`
	DurationMsCamel float64           `json:"durationMs"`
	FilePath        string            `json:"file_path"`
	Summary         string            `json:"summary"`
	Edits           []json.RawMessage `json:"edits"`
	ToolName        string            `json:"tool_name"`
	ToolUseID       string            `json:"tool_use_id"`
	ToolUseIDCamel  string            `json:"toolUseId"`
	CallID          string            `json:"call_id"`
	MCPServerName   string            `json:"mcp_server_name"`
	ToolInput       json.RawMessage   `json:"tool_input"`
	ToolOutput      json.RawMessage   `json:"tool_output"`
	ToolResponse    json.RawMessage   `json:"tool_response"`
	ResultJSON      json.RawMessage   `json:"result_json"`
	IsError         bool              `json:"is_error"`
	Error           json.RawMessage   `json:"error"`
	ErrorMessage    string            `json:"error_message"`
	Usage           *rawUsage         `json:"usage"`
	InputTokens     int64             `json:"input_tokens"`
	OutputTokens    int64             `json:"output_tokens"`
	TotalTokens     int64             `json:"total_tokens"`
}

type bufferedRecord struct {
	Timestamp      string          `json:"timestamp"`
	ConversationID string          `json:"conversation_id"`
	HookEventName  string          `json:"hook_event_name"`
	CWD            string          `json:"cwd,omitempty"`
	Model          string          `json:"model,omitempty"`
	Prompt         string          `json:"prompt,omitempty"`
	Command        string          `json:"command,omitempty"`
	Output         string          `json:"output,omitempty"`
	ExitCode       *int            `json:"exit_code,omitempty"`
	DurationMs     float64         `json:"duration_ms,omitempty"`
	FilePath       string          `json:"file_path,omitempty"`
	Summary        string          `json:"summary,omitempty"`
	ToolName       string          `json:"tool_name,omitempty"`
	ToolUseID      string          `json:"tool_use_id,omitempty"`
	MCPServerName  string          `json:"mcp_server_name,omitempty"`
	ToolInput      json.RawMessage `json:"tool_input,omitempty"`
	IsError        bool            `json:"is_error,omitempty"`
	ErrorMessage   string          `json:"error_message,omitempty"`
	Usage          *ir.TokenUsage  `json:"usage,omitempty"`
}

type transcriptLine struct {
	ID        string           `json:"id"`
	Type      string           `json:"type"`
	Role      string           `json:"role"`
	Model     string           `json:"model"`
	Timestamp string           `json:"timestamp"`
	Status    string           `json:"status"`
	Error     json.RawMessage  `json:"error"`
	Content   json.RawMessage  `json:"content"`
	Usage     *rawUsage        `json:"usage"`
	Message   *transcriptInner `json:"message"`
}

type transcriptInner struct {
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   *rawUsage       `json:"usage"`
}

type parsedToolUse struct {
	ID        string
	Name      string
	Arguments string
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
		return flattenMessageContent(raw), "", nil
	}
	var texts, thinkings []string
	var toolUses []parsedToolUse
	for _, b := range blocks {
		switch b.Type {
		case "text", "":
			if strings.TrimSpace(b.Text) != "" {
				texts = append(texts, b.Text)
			}
		case "thinking":
			if strings.TrimSpace(b.Thinking) != "" {
				thinkings = append(thinkings, b.Thinking)
			}
		case "tool_use":
			toolUses = append(toolUses, parsedToolUse{
				ID:        b.ID,
				Name:      b.Name,
				Arguments: flattenRawJSON(b.Input),
			})
		}
	}
	return strings.Join(texts, "\n"), strings.Join(thinkings, "\n"), toolUses
}

func cleanUserText(s string) (time.Time, string) {
	var ts time.Time
	if m := grokBuildTimestampTagRe.FindStringSubmatch(s); len(m) == 2 {
		ts = parseHumanTimestamp(strings.TrimSpace(m[1]))
		s = strings.TrimSpace(s[len(m[0]):])
	}
	if m := grokBuildUserQueryTagRe.FindStringSubmatch(s); len(m) == 2 {
		s = strings.TrimSpace(m[1])
	}
	return ts, strings.TrimSpace(s)
}

func parseHumanTimestamp(s string) time.Time {
	if t := parseTimestamp(s); !t.IsZero() {
		return t
	}
	for _, layout := range []string{
		"Monday, Jan 2, 2006, 3:04 PM",
		"Monday, Jan 2, 2006, 3:04:05 PM",
		"Jan 2, 2006, 3:04 PM",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func flattenMessageContent(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return strings.TrimSpace(string(raw))
}

func flattenRawJSON(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return asStr
	}
	return s
}

func inferProvider(model string) string {
	m := strings.ToLower(model)
	switch {
	case m == "":
		return ""
	case strings.Contains(m, "claude") || strings.Contains(m, "anthropic"):
		return "anthropic"
	case strings.Contains(m, "gpt") || strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4"):
		return "openai"
	case strings.Contains(m, "gemini"):
		return "google"
	case strings.Contains(m, "deepseek"):
		return "deepseek"
	case strings.Contains(m, "grok"):
		return "xai"
	default:
		return ""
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func nonEmpty(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			out = append(out, strings.TrimSpace(v))
		}
	}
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
