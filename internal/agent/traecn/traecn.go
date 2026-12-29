package traecn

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
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName             = "trae-cn"
	hookSubcommand        = "hook trae-cn"
	maxHistoryChars       = 128 * 1024
	toolBatchGapThreshold = 100 * time.Millisecond
)

var traeCNHookEvents = []string{
	"UserPromptSubmit",
	"PreToolUse",
	"PostToolUse",
	"PostToolUseFailure",
	"Stop",
}

// Adapter implements agent.ContextualTranscriptAdapter, agent.HookResponder,
// and agent.ProcessLockProvider for ByteDance Trae CN Desktop IDE.
//
// Trae CN registers lifecycle hooks in ~/.trae-cn/hooks.json (project: <project>/.trae/hooks.json)
// using the v1 grouped hooks format. Intermediate events (UserPromptSubmit, PreToolUse,
// PostToolUse, PostToolUseFailure) are appended quickly to a local per-session JSONL buffer,
// and `Stop` finalizes and exports the assembled turn(s).
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests.
	HomeDir string
	// BufferDir overrides ~/.traceslice/state/trae-cn-events in tests.
	BufferDir string
	// StateDBPath overrides Trae CN's globalStorage/state.vscdb path in tests.
	StateDBPath string
	// Now overrides time.Now in tests.
	Now func() time.Time
}

// New returns a Trae CN adapter.
func New() *Adapter {
	return &Adapter{}
}

// NewWithHome creates a Trae CN adapter with an explicit home directory (for tests).
func NewWithHome(homeDir string) *Adapter {
	return &Adapter{HomeDir: homeDir}
}

func (a *Adapter) Name() string     { return AgentName }
func (a *Adapter) Mode() agent.Mode { return agent.ModeHookTranscript }

// HookStdout returns an empty JSON object so Trae CN never misinterprets hook stdout as a block decision.
func (a *Adapter) HookStdout() string {
	return "{}\n"
}

// ProcessLockName serializes concurrent Trae CN hook invocations for buffer integrity and deduplication.
func (a *Adapter) ProcessLockName() string {
	return "trae-cn.lock"
}

func (a *Adapter) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now().UTC()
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
		return filepath.Join(opts.ProjectDir, ".trae", "hooks.json"), nil
	}
	home, err := a.homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".trae-cn", "hooks.json"), nil
}

func (a *Adapter) bufferDir() (string, error) {
	if a.BufferDir != "" {
		return a.BufferDir, nil
	}
	stateDir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "trae-cn-events"), nil
}

func (a *Adapter) bufferFilePath(sessionID string) (string, error) {
	dir, err := a.bufferDir()
	if err != nil {
		return "", err
	}
	safe := sanitizeFilename(sessionID)
	if safe == "" {
		return "", fmt.Errorf("empty session id")
	}
	return filepath.Join(dir, safe+".jsonl"), nil
}

// Install registers Trae CN lifecycle hooks in ~/.trae-cn/hooks.json
// (or <project>/.trae/hooks.json) while preserving existing user hooks.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	path, err := a.hooksPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return agent.InstallResult{}, fmt.Errorf("create trae-cn hooks dir: %w", err)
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
	for _, evName := range traeCNHookEvents {
		groups, _ := hooksMap[evName].([]any)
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
				// Also handle legacy flat command entry if present.
				existingCmd, _ := groupMap["command"].(string)
				if agent.MatchesHookCommand(existingCmd, hookSubcommand) {
					if !updated {
						newGroups = append(newGroups, map[string]any{
							"hooks": []any{
								map[string]any{
									"type":    "command",
									"command": cmd,
								},
							},
						})
						updated = true
					}
					continue
				}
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
		hooksMap[evName] = newGroups
	}
	root["hooks"] = hooksMap

	if err := writeJSONMap(path, root); err != nil {
		return agent.InstallResult{}, err
	}
	return agent.InstallResult{
		ConfigPath: path,
		Notes: []string{
			"Registered Trae CN lifecycle hooks (" + strings.Join(traeCNHookEvents, ", ") + ") in " + path,
			"In Trae CN Settings -> Hooks, enable '已配置的 Hooks' (Configured Hooks) and set 'Hooks 命令运行方式' (Hook Execution Mode) to '本地自动运行' (Run Automatically Locally).",
			"Note (verified on Trae CN 3.4.44): Trae CN currently does not expose token usage, system prompt, or full tool definitions in hooks or plaintext storage.",
		},
	}, nil
}

// Uninstall removes our hook entries from hooks.json while preserving user hooks.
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
	for _, evName := range traeCNHookEvents {
		rawList, exists := hooksMap[evName]
		if !exists {
			continue
		}
		groups, ok := rawList.([]any)
		if !ok {
			continue
		}
		keptGroups := make([]any, 0, len(groups))
		removedAny := false
		for _, rawGroup := range groups {
			groupMap, ok := rawGroup.(map[string]any)
			if !ok {
				keptGroups = append(keptGroups, rawGroup)
				continue
			}
			hooksSlice, ok := groupMap["hooks"].([]any)
			if !ok {
				existingCmd, _ := groupMap["command"].(string)
				if agent.MatchesHookCommand(existingCmd, hookSubcommand) {
					removedAny = true
					continue
				}
				keptGroups = append(keptGroups, groupMap)
				continue
			}
			keptHooks := make([]any, 0, len(hooksSlice))
			for _, rawHook := range hooksSlice {
				hookMap, ok := rawHook.(map[string]any)
				if !ok {
					keptHooks = append(keptHooks, rawHook)
					continue
				}
				existingCmd, _ := hookMap["command"].(string)
				if agent.MatchesHookCommand(existingCmd, hookSubcommand) {
					removedAny = true
					continue
				}
				keptHooks = append(keptHooks, hookMap)
			}
			if len(keptHooks) > 0 {
				groupMap["hooks"] = keptHooks
				keptGroups = append(keptGroups, groupMap)
			}
		}
		if !removedAny {
			continue
		}
		if len(keptGroups) == 0 {
			delete(hooksMap, evName)
		} else {
			hooksMap[evName] = keptGroups
		}
	}
	root["hooks"] = hooksMap
	return writeJSONMap(path, root)
}

// Check verifies whether Trae CN's Stop hook is registered in hooks.json.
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
		return agent.CheckResult{ConfigPath: path, Detail: "Trae CN hooks not registered"}
	}
	groups, _ := hooksMap["Stop"].([]any)
	for _, rawGroup := range groups {
		groupMap, ok := rawGroup.(map[string]any)
		if !ok {
			continue
		}
		if hooksSlice, ok := groupMap["hooks"].([]any); ok {
			for _, rawHook := range hooksSlice {
				hookMap, ok := rawHook.(map[string]any)
				if !ok {
					continue
				}
				existingCmd, _ := hookMap["command"].(string)
				if agent.MatchesHookCommand(existingCmd, hookSubcommand) {
					return agent.CheckResult{Installed: true, ConfigPath: path, Detail: "Trae CN lifecycle hooks registered"}
				}
			}
		} else if existingCmd, _ := groupMap["command"].(string); agent.MatchesHookCommand(existingCmd, hookSubcommand) {
			return agent.CheckResult{Installed: true, ConfigPath: path, Detail: "Trae CN lifecycle hooks registered"}
		}
	}
	return agent.CheckResult{ConfigPath: path, Detail: "Trae CN Stop hook not registered"}
}

type rawHookEvent struct {
	SessionID            string          `json:"session_id"`
	ConversationID       string          `json:"conversation_id"`
	TurnID               string          `json:"turn_id"`
	GenerationID         string          `json:"generation_id"`
	HookEventName        string          `json:"hook_event_name"`
	Event                string          `json:"event"`
	CWD                  string          `json:"cwd"`
	WorkDir              string          `json:"workdir"`
	WorkspaceRoots       []string        `json:"workspace_roots"`
	TranscriptPath       string          `json:"transcript_path"`
	Prompt               string          `json:"prompt"`
	UserPrompt           string          `json:"user_prompt"`
	ToolName             string          `json:"tool_name"`
	ToolUseID            string          `json:"tool_use_id"`
	ToolCallID           string          `json:"tool_call_id"`
	ToolInput            json.RawMessage `json:"tool_input"`
	ToolResponse         json.RawMessage `json:"tool_response"`
	ToolOutput           json.RawMessage `json:"tool_output"`
	Error                json.RawMessage `json:"error"`
	ErrorMessage         string          `json:"error_message"`
	DurationMS           int64           `json:"duration_ms"`
	LastAssistantMessage string          `json:"last_assistant_message"`
	TextContent          string          `json:"text_content"`
	Response             string          `json:"response"`
	Status               string          `json:"status"`
	Model                string          `json:"model"`
	AgentType            string          `json:"agent_type"`
	AgentID              string          `json:"agent_id"`
	StopHookActive       bool            `json:"stop_hook_active"`
	LoopCount            int             `json:"loop_count"`
}

type bufferedEvent struct {
	Timestamp            string          `json:"timestamp"`
	SessionID            string          `json:"session_id"`
	TurnID               string          `json:"turn_id,omitempty"`
	HookEventName        string          `json:"hook_event_name"`
	CWD                  string          `json:"cwd,omitempty"`
	Prompt               string          `json:"prompt,omitempty"`
	ToolName             string          `json:"tool_name,omitempty"`
	ToolCallID           string          `json:"tool_call_id,omitempty"`
	ToolInput            json.RawMessage `json:"tool_input,omitempty"`
	ToolOutput           json.RawMessage `json:"tool_output,omitempty"`
	ErrorMessage         string          `json:"error_message,omitempty"`
	DurationMS           int64           `json:"duration_ms,omitempty"`
	LastAssistantMessage string          `json:"last_assistant_message,omitempty"`
	Status               string          `json:"status,omitempty"`
	Model                string          `json:"model,omitempty"`
	AgentType            string          `json:"agent_type,omitempty"`
}

// ParseHookStdin decodes Trae CN's hook stdin JSON payload and appends it to the
// local per-session JSONL buffer. Intermediate events return an EventName that causes
// ShouldExportHookEvent to return false so only `Stop` triggers OTLP export.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw rawHookEvent
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse trae-cn hook stdin: %w", err)
	}

	sid := firstNonEmpty(raw.SessionID, raw.ConversationID)
	evName := firstNonEmpty(raw.HookEventName, raw.Event)
	cwd := firstNonEmpty(raw.CWD, raw.WorkDir)
	if cwd == "" && len(raw.WorkspaceRoots) > 0 {
		cwd = raw.WorkspaceRoots[0]
	}
	turnID := firstNonEmpty(raw.TurnID, raw.GenerationID)

	if sid != "" && evName != "" {
		_ = a.appendBufferedEvent(sid, cwd, turnID, evName, raw)
	}

	return agent.HookEvent{
		SessionID:      sid,
		TurnID:         turnID,
		TranscriptPath: raw.TranscriptPath,
		CWD:            cwd,
		EventName:      evName,
	}, nil
}

// ShouldExportHookEvent returns true only on Trae CN's Stop event; intermediate hooks only buffer locally.
func (a *Adapter) ShouldExportHookEvent(ev agent.HookEvent) bool {
	return !IsIntermediateEvent(ev.EventName)
}

// IsIntermediateEvent reports whether a Trae CN hook event should only buffer and not trigger export yet.
func IsIntermediateEvent(evName string) bool {
	if evName == "" {
		return false
	}
	return !strings.EqualFold(evName, "Stop")
}

func (a *Adapter) appendBufferedEvent(sid, cwd, turnID, evName string, raw rawHookEvent) error {
	path, err := a.bufferFilePath(sid)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	toolOutput := raw.ToolResponse
	if len(bytes.TrimSpace(toolOutput)) == 0 {
		toolOutput = raw.ToolOutput
	}
	errMsg := strings.TrimSpace(raw.ErrorMessage)
	if errMsg == "" && len(bytes.TrimSpace(raw.Error)) > 0 {
		errMsg = formatRawValue(raw.Error)
	}

	rec := bufferedEvent{
		Timestamp:            a.now().UTC().Format(time.RFC3339Nano),
		SessionID:            sid,
		TurnID:               turnID,
		HookEventName:        evName,
		CWD:                  cwd,
		Prompt:               firstNonEmpty(raw.Prompt, raw.UserPrompt),
		ToolName:             raw.ToolName,
		ToolCallID:           firstNonEmpty(raw.ToolUseID, raw.ToolCallID),
		ToolInput:            trimRawJSON(raw.ToolInput),
		ToolOutput:           trimRawJSON(toolOutput),
		ErrorMessage:         errMsg,
		DurationMS:           raw.DurationMS,
		LastAssistantMessage: firstNonEmpty(raw.LastAssistantMessage, raw.TextContent, raw.Response),
		Status:               raw.Status,
		Model:                raw.Model,
		AgentType:            firstNonEmpty(raw.AgentType, raw.AgentID),
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// ResolveTranscript locates either an explicit transcript path or our buffered hook event file.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}
	if ev.SessionID != "" {
		if bufPath, err := a.bufferFilePath(ev.SessionID); err == nil {
			if _, err := os.Stat(bufPath); err == nil {
				return bufPath, nil
			}
		}
	}
	// Fallback for manual `sync trae-cn`: pick the most recently modified buffer file.
	if ev.SessionID == "" {
		if dir, err := a.bufferDir(); err == nil {
			if entries, err := os.ReadDir(dir); err == nil {
				var candidates []string
				for _, e := range entries {
					if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
						candidates = append(candidates, filepath.Join(dir, e.Name()))
					}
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
		}
	}
	return "", fmt.Errorf("no trae-cn event buffer found for session %q", ev.SessionID)
}

// ParseTranscript parses a Trae CN buffered hook event JSONL file into IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		return nil, err
	}
	return res.Turns, nil
}

type pendingTool struct {
	callID    string
	name      string
	arguments string
	startTime time.Time
}

// ParseTranscriptWithOptions parses a Trae CN buffered hook event JSONL file with diagnostic logging.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("open trae-cn buffer %s: %w", path, err)
	}
	defer f.Close()

	var (
		turns              []ir.Turn
		cur                *ir.Turn
		curFinalized       bool
		pendingTools       []pendingTool
		turnIdx            int
		sid                = strings.TrimSuffix(filepath.Base(path), ".jsonl")
		agentType          string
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

	flushTurn := func() {
		if cur == nil {
			return
		}
		// Materialize any PreToolUse calls that never saw a matching PostToolUse.
		for i, pt := range pendingTools {
			callID := pt.callID
			if callID == "" {
				callID = fmt.Sprintf("trae-cn-tc-pending-%d-%d", turnIdx, i+1)
			}
			end := cur.EndTime
			if end.IsZero() || end.Before(pt.startTime) {
				end = pt.startTime
			}
			cur.ToolCalls = append(cur.ToolCalls, ir.ToolCall{
				CallID:    callID,
				Name:      pt.name,
				Arguments: pt.arguments,
				StartTime: pt.startTime,
				EndTime:   end,
			})
		}
		pendingTools = nil

		if cur.EndTime.IsZero() {
			cur.EndTime = cur.StartTime
		}
		hasContent := strings.TrimSpace(cur.UserInput) != "" ||
			strings.TrimSpace(cur.FinalOutput) != "" ||
			len(cur.ToolCalls) > 0
		if hasContent {
			if curFinalized || opts.IncludeUnfinalized {
				turns = append(turns, *cur)
			} else {
				skippedUnfinalized++
			}
		}
		cur = nil
		curFinalized = false
	}

	ensureTurn := func(ev bufferedEvent, ts time.Time) {
		if cur != nil {
			return
		}
		turnIdx++
		turnID := ev.TurnID
		if turnID == "" {
			turnID = fmt.Sprintf("trae-cn-turn-%d", turnIdx)
		}
		cur = &ir.Turn{
			AgentName:      AgentName,
			SessionID:      sid,
			TurnID:         turnID,
			Name:           fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
			CWD:            ev.CWD,
			StartTime:      ts,
			EndTime:        ts,
			Metadata:       map[string]string{AgentName + ".turn_number": strconv.Itoa(turnIdx)},
			LastSourceLine: lineNo,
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
		var ev bufferedEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			warn("trae-cn: skipping malformed JSONL line", "file", filepath.Base(path), "line", lineNo, "err", err)
			continue
		}
		if ev.HookEventName == "" {
			continue
		}
		if ev.SessionID != "" {
			sid = ev.SessionID
		}
		if ev.AgentType != "" {
			agentType = ev.AgentType
		}
		ts := parseTimestamp(ev.Timestamp)

		switch strings.ToLower(ev.HookEventName) {
		case "userpromptsubmit":
			flushTurn()
			turnIdx++
			turnID := ev.TurnID
			if turnID == "" {
				turnID = fmt.Sprintf("trae-cn-turn-%d", turnIdx)
			}
			cur = &ir.Turn{
				AgentName:      AgentName,
				SessionID:      sid,
				TurnID:         turnID,
				Name:           fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
				CWD:            ev.CWD,
				StartTime:      ts,
				EndTime:        ts,
				UserInput:      ev.Prompt,
				Metadata:       map[string]string{AgentName + ".turn_number": strconv.Itoa(turnIdx)},
				LastSourceLine: lineNo,
			}
			if ev.Model != "" {
				cur.Metadata["model"] = ev.Model
			}

		case "pretooluse":
			ensureTurn(ev, ts)
			if cur.CWD == "" && ev.CWD != "" {
				cur.CWD = ev.CWD
			}
			pendingTools = append(pendingTools, pendingTool{
				callID:    ev.ToolCallID,
				name:      firstNonEmpty(ev.ToolName, "tool"),
				arguments: formatRawValue(ev.ToolInput),
				startTime: ts,
			})
			if !ts.IsZero() && ts.After(cur.EndTime) {
				cur.EndTime = ts
			}
			cur.LastSourceLine = lineNo

		case "posttooluse", "posttoolusefailure":
			ensureTurn(ev, ts)
			if cur.CWD == "" && ev.CWD != "" {
				cur.CWD = ev.CWD
			}
			isErr := strings.EqualFold(ev.HookEventName, "PostToolUseFailure") || ev.ErrorMessage != ""
			toolName := firstNonEmpty(ev.ToolName, "tool")
			args := formatRawValue(ev.ToolInput)
			result := formatRawValue(ev.ToolOutput)
			if result == "" && ev.ErrorMessage != "" {
				result = ev.ErrorMessage
			}
			callID := ev.ToolCallID
			startTime := ts
			if ev.DurationMS > 0 && !ts.IsZero() {
				startTime = ts.Add(-time.Duration(ev.DurationMS) * time.Millisecond)
			}

			// Match against earliest compatible PreToolUse to get accurate wall-clock duration.
			matchIdx := -1
			if callID != "" {
				for i, pt := range pendingTools {
					if pt.callID == callID {
						matchIdx = i
						break
					}
				}
			}
			if matchIdx == -1 {
				for i, pt := range pendingTools {
					if strings.EqualFold(pt.name, toolName) {
						matchIdx = i
						break
					}
				}
			}
			if matchIdx >= 0 {
				pt := pendingTools[matchIdx]
				pendingTools = append(pendingTools[:matchIdx], pendingTools[matchIdx+1:]...)
				if !pt.startTime.IsZero() && (ts.IsZero() || !pt.startTime.After(ts)) {
					startTime = pt.startTime
				}
				if args == "" {
					args = pt.arguments
				}
				if callID == "" {
					callID = pt.callID
				}
			}
			if callID == "" {
				callID = fmt.Sprintf("trae-cn-tc-%d", lineNo)
			}
			cur.ToolCalls = append(cur.ToolCalls, ir.ToolCall{
				CallID:       callID,
				Name:         toolName,
				Arguments:    args,
				Result:       result,
				IsError:      isErr,
				ErrorMessage: ev.ErrorMessage,
				StartTime:    startTime,
				EndTime:      ts,
			})
			if !ts.IsZero() && ts.After(cur.EndTime) {
				cur.EndTime = ts
			}
			if ev.Model != "" {
				cur.Metadata["model"] = ev.Model
			}
			cur.LastSourceLine = lineNo

		case "stop":
			ensureTurn(ev, ts)
			if cur.CWD == "" && ev.CWD != "" {
				cur.CWD = ev.CWD
			}
			if strings.TrimSpace(ev.LastAssistantMessage) != "" {
				cur.FinalOutput = ev.LastAssistantMessage
			}
			if ev.Model != "" {
				cur.Metadata["model"] = ev.Model
			}
			status := strings.ToLower(strings.TrimSpace(ev.Status))
			if status == "aborted" || status == "canceled" || status == "cancelled" || status == "error" || ev.ErrorMessage != "" {
				cur.Aborted = true
				if ev.ErrorMessage != "" {
					cur.StatusMessage = ev.ErrorMessage
				} else if status != "" {
					cur.StatusMessage = "Turn ended with status: " + status
				}
			}
			if !ts.IsZero() && ts.After(cur.EndTime) {
				cur.EndTime = ts
			}
			cur.LastSourceLine = lineNo
			curFinalized = true
		}
	}
	if err := scanner.Err(); err != nil {
		return agent.ParseResult{}, fmt.Errorf("scan trae-cn buffer %s: %w", path, err)
	}
	flushTurn()

	// Enrich turns with synthesized LLM spans (using hook timestamps + optional state.vscdb model lookup).
	vscdbModel := a.lookupSessionModel(sid, agentType)
	var history []ir.Message
	for i := range turns {
		model := normalizeModelID(firstNonEmpty(turns[i].Metadata["model"], vscdbModel))
		if model == "" {
			model = AgentName
		}
		turns[i].LLMCalls, history = buildTurnLLMCalls(&turns[i], model, history)
	}

	return agent.ParseResult{
		Turns:              turns,
		SkippedUnfinalized: skippedUnfinalized,
		Warnings:           warnings,
	}, nil
}

type toolBatch struct {
	tools    []ir.ToolCall
	minStart time.Time
	maxEnd   time.Time
}

// buildTurnLLMCalls reconstructs LLM inference spans from a turn's prompt, tool-call intervals,
// and final assistant message. Consecutive tools whose start times overlap or fall within
// toolBatchGapThreshold of the previous batch's end are grouped into a single LLM round-trip.
func buildTurnLLMCalls(turn *ir.Turn, model string, history []ir.Message) ([]ir.LLMCall, []ir.Message) {
	if strings.TrimSpace(turn.UserInput) != "" {
		history = appendCappedHistory(history, ir.Message{
			Role:    "user",
			Content: turn.UserInput,
		})
	}

	provider := inferProvider(model)

	// Group tool calls into parallel execution batches.
	var batches []toolBatch
	for _, tc := range turn.ToolCalls {
		start := tc.StartTime
		end := tc.EndTime
		if end.IsZero() || (!start.IsZero() && end.Before(start)) {
			end = start
		}
		if len(batches) == 0 {
			batches = append(batches, toolBatch{
				tools:    []ir.ToolCall{tc},
				minStart: start,
				maxEnd:   end,
			})
			continue
		}
		last := &batches[len(batches)-1]
		if !start.IsZero() && !last.maxEnd.IsZero() && start.After(last.maxEnd.Add(toolBatchGapThreshold)) {
			batches = append(batches, toolBatch{
				tools:    []ir.ToolCall{tc},
				minStart: start,
				maxEnd:   end,
			})
			continue
		}
		last.tools = append(last.tools, tc)
		if !start.IsZero() && (last.minStart.IsZero() || start.Before(last.minStart)) {
			last.minStart = start
		}
		if !end.IsZero() && (last.maxEnd.IsZero() || end.After(last.maxEnd)) {
			last.maxEnd = end
		}
	}

	var calls []ir.LLMCall
	cursor := turn.StartTime

	// Emit one LLM call before each tool batch.
	for bi, batch := range batches {
		callStart := cursor
		callEnd := batch.minStart
		if callStart.IsZero() {
			callStart = callEnd
		}
		if callEnd.IsZero() || callEnd.Before(callStart) {
			callEnd = callStart
		}

		var msgTools []ir.MessageToolCall
		for _, tc := range batch.tools {
			msgTools = append(msgTools, ir.MessageToolCall{
				ID:        tc.CallID,
				Name:      tc.Name,
				Arguments: tc.Arguments,
			})
		}
		outMsg := ir.Message{
			Role:      "assistant",
			ToolCalls: msgTools,
		}
		calls = append(calls, ir.LLMCall{
			ID:              fmt.Sprintf("%s-llm-%d", turn.TurnID, bi+1),
			Provider:        provider,
			Model:           model,
			StartTime:       callStart,
			EndTime:         callEnd,
			TimingEstimated: true,
			Input:           cloneMessages(history),
			Output:          []ir.Message{outMsg},
			FinishReason:    "tool_calls",
		})

		history = appendCappedHistory(history, outMsg)
		for _, tc := range batch.tools {
			history = appendCappedHistory(history, ir.Message{
				Role:       "tool",
				ToolCallID: tc.CallID,
				Content:    tc.Result,
			})
		}
		if !batch.maxEnd.IsZero() {
			cursor = batch.maxEnd
		}
	}

	// Emit the final LLM call producing the assistant's final response (or turn end).
	hasFinal := strings.TrimSpace(turn.FinalOutput) != "" || len(batches) == 0
	if hasFinal {
		callStart := cursor
		callEnd := turn.EndTime
		if callStart.IsZero() {
			callStart = callEnd
		}
		if callEnd.IsZero() || callEnd.Before(callStart) {
			callEnd = callStart
		}
		finishReason := "stop"
		if turn.Aborted {
			finishReason = "aborted"
		}
		outMsg := ir.Message{
			Role:    "assistant",
			Content: turn.FinalOutput,
		}
		calls = append(calls, ir.LLMCall{
			ID:              fmt.Sprintf("%s-llm-%d", turn.TurnID, len(calls)+1),
			Provider:        provider,
			Model:           model,
			StartTime:       callStart,
			EndTime:         callEnd,
			TimingEstimated: true,
			Input:           cloneMessages(history),
			Output:          []ir.Message{outMsg},
			FinishReason:    finishReason,
		})
		if strings.TrimSpace(turn.FinalOutput) != "" {
			history = appendCappedHistory(history, outMsg)
		}
	}

	return calls, history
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
		for _, tc := range m.ToolCalls {
			total += len(tc.Name) + len(tc.Arguments)
		}
	}
	for len(history) > 1 && total > maxHistoryChars {
		m := history[0]
		total -= len(m.Content) + len(m.Reasoning)
		for _, tc := range m.ToolCalls {
			total -= len(tc.Name) + len(tc.Arguments)
		}
		history = history[1:]
	}
	return history
}

func readJSONMap(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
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
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func trimRawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return trimmed
}

func formatRawValue(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	return string(trimmed)
}

func parseTimestamp(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if ts, err := time.Parse(layout, raw); err == nil {
			return ts.UTC()
		}
	}
	return time.Time{}
}
