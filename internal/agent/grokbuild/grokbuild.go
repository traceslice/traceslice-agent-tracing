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
		"afterShellExecution",
		"afterFileEdit",
		"afterMCPExecution",
		"stop",
	}
	grokBuildTimestampTagRe = regexp.MustCompile(`(?s)^\s*<timestamp>(.*?)</timestamp>\s*`)
	grokBuildUserQueryTagRe = regexp.MustCompile(`(?s)<user_query>(.*?)</user_query>`)
)

// Adapter implements agent.ContextualTranscriptAdapter for Grok Build (formerly Cursor).
// Grok Build desktop app uses ~/.cursor/hooks.json (project: .cursor/hooks.json) and emits
// intermediate tool events across multiple hooks (beforeSubmitPrompt, afterShellExecution,
// afterFileEdit, afterMCPExecution), finalizing on `stop`.
// Intermediate hooks append quickly to a local per-conversation JSONL buffer;
// `stop` merges buffered tool events with Grok Build's transcript into full IR turns.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests.
	HomeDir string
	// BufferDir overrides ~/.traceslice/state/grok-build-events in tests.
	BufferDir string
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
	return strings.Contains(cmd, hookSubcommand) || strings.Contains(cmd, legacyHookSubcommand)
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

	cmd := fmt.Sprintf("%s %s", quoteShellPath(opts.BinaryPath), hookSubcommand)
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
			"Registered Grok Build lifecycle hooks (beforeSubmitPrompt, afterShellExecution, afterFileEdit, afterMCPExecution, stop) in " + path,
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
		if strings.Contains(existingCmd, hookSubcommand) {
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

	// Buffer every intermediate hook event so `stop` can merge prompt timestamps + tool outputs
	// even when Grok Build's transcript omits shell/MCP outputs or timestamps.
	if sid != "" && evName != "" && evName != "stop" {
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
			case "afterShellExecution", "afterFileEdit", "afterMCPExecution":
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

			cur.LLMCalls = append(cur.LLMCalls, ir.LLMCall{
				ID:           fmt.Sprintf("grok-build-llm-%d", lineNo),
				Provider:     inferProvider(model),
				Model:        model,
				StartTime:    ts,
				EndTime:      ts,
				Input:        cloneMessages(history),
				Output:       []ir.Message{outMsg},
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

	// If we parsed a Grok Build transcript file (not the buffer itself), merge buffered hook events per-turn.
	if bufPath, err := a.bufferFilePath(sid); err == nil && bufPath != path {
		if bufferedTurns := a.readBufferedTurns(bufPath); len(bufferedTurns) > 0 && len(turns) > 0 {
			mergeBufferedTurns(turns, bufferedTurns)
		}
	}
	return agent.ParseResult{
		Turns:    turns,
		Warnings: warnings,
	}, nil
}

type bufferedTurn struct {
	StartTime time.Time
	EndTime   time.Time
	CWD       string
	Tools     []ir.ToolCall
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
		if t.StartTime.IsZero() && !bt.StartTime.IsZero() {
			t.StartTime = bt.StartTime
		}
		if !bt.EndTime.IsZero() && (t.EndTime.IsZero() || bt.EndTime.After(t.EndTime)) {
			t.EndTime = bt.EndTime
		}
		if len(bt.Tools) > 0 {
			t.ToolCalls = append(t.ToolCalls, bt.Tools...)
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
	rec := bufferedRecord{
		Timestamp:      time.Now().UTC().Format(time.RFC3339Nano),
		ConversationID: sessionID,
		HookEventName:  firstNonEmpty(raw.HookEventName, raw.Event),
		CWD:            cwd,
		Prompt:         raw.Prompt,
		Command:        raw.Command,
		Output:         output,
		ExitCode:       raw.ExitCode,
		DurationMs:     raw.Duration,
		FilePath:       raw.FilePath,
		Summary:        summary,
		ToolName:       raw.ToolName,
		MCPServerName:  raw.MCPServerName,
		ToolInput:      raw.ToolInput,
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
			}
			continue
		}
		if tc, ok := bufferedEventToToolCall(ev, lineNo); ok {
			if cur == nil {
				cur = &bufferedTurn{StartTime: tc.StartTime, EndTime: tc.EndTime, CWD: ev.CWD}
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

type rawEvent struct {
	ConversationID string            `json:"conversation_id"`
	SessionID      string            `json:"session_id"`
	GenerationID   string            `json:"generation_id"`
	TranscriptPath string            `json:"transcript_path"`
	HookEventName  string            `json:"hook_event_name"`
	Event          string            `json:"event"`
	Status         string            `json:"status"`
	CWD            string            `json:"cwd"`
	WorkDir        string            `json:"work_dir"`
	WorkspaceRoots []string          `json:"workspace_roots"`
	Prompt         string            `json:"prompt"`
	Command        string            `json:"command"`
	Output         string            `json:"output"`
	Stdout         string            `json:"stdout"`
	Stderr         string            `json:"stderr"`
	ExitCode       *int              `json:"exit_code"`
	Duration       float64           `json:"duration"`
	FilePath       string            `json:"file_path"`
	Summary        string            `json:"summary"`
	Edits          []json.RawMessage `json:"edits"`
	ToolName       string            `json:"tool_name"`
	MCPServerName  string            `json:"mcp_server_name"`
	ToolInput      json.RawMessage   `json:"tool_input"`
	ResultJSON     json.RawMessage   `json:"result_json"`
}

type bufferedRecord struct {
	Timestamp      string          `json:"timestamp"`
	ConversationID string          `json:"conversation_id"`
	HookEventName  string          `json:"hook_event_name"`
	CWD            string          `json:"cwd,omitempty"`
	Prompt         string          `json:"prompt,omitempty"`
	Command        string          `json:"command,omitempty"`
	Output         string          `json:"output,omitempty"`
	ExitCode       *int            `json:"exit_code,omitempty"`
	DurationMs     float64         `json:"duration_ms,omitempty"`
	FilePath       string          `json:"file_path,omitempty"`
	Summary        string          `json:"summary,omitempty"`
	ToolName       string          `json:"tool_name,omitempty"`
	MCPServerName  string          `json:"mcp_server_name,omitempty"`
	ToolInput      json.RawMessage `json:"tool_input,omitempty"`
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
	Message   *transcriptInner `json:"message"`
}

type transcriptInner struct {
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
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

func quoteShellPath(p string) string {
	if strings.ContainsAny(p, " \t'\"") {
		return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	}
	return p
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
	return os.Rename(tmp, path)
}
