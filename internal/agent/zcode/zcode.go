package zcode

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
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecode"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName       = "zcode"
	maxHistoryChars = 128 * 1024
)

// Adapter implements agent.ContextualTranscriptAdapter for Zhipu ZCode CLI.
// Global config lives at ~/.zcode/cli/config.json (project: .zcode/config.json) using ZCode's
// `hooks.enabled = true` + `hooks.events.Stop` (`type: "process"`) schema.
// Rollouts live at ~/.zcode/cli/rollout/model-io-<session_id>.jsonl.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests.
	HomeDir string
}

// New returns a ZCode adapter.
func New() *Adapter {
	return &Adapter{}
}

// NewWithHome creates a ZCode adapter with an explicit home directory (for tests).
func NewWithHome(homeDir string) *Adapter {
	return &Adapter{HomeDir: homeDir}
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

func (a *Adapter) configPath(opts agent.InstallOptions) (string, error) {
	if opts.Scope == "project" && opts.ProjectDir != "" {
		return filepath.Join(opts.ProjectDir, ".zcode", "config.json"), nil
	}
	home, err := a.homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".zcode", "cli", "config.json"), nil
}

// Install registers a process Stop hook in ~/.zcode/cli/config.json (or .zcode/config.json)
// under hooks.events.Stop and sets hooks.enabled = true, preserving all existing settings.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	path, err := a.configPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return agent.InstallResult{}, fmt.Errorf("create zcode dir: %w", err)
	}

	root, err := readJSONMap(path)
	if err != nil {
		return agent.InstallResult{}, err
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		hooksMap = map[string]any{}
	}
	hooksMap["enabled"] = true

	eventsMap, _ := hooksMap["events"].(map[string]any)
	if eventsMap == nil {
		eventsMap = map[string]any{}
	}

	groups, _ := eventsMap["Stop"].([]any)
	desired := map[string]any{
		"type":      "process",
		"command":   opts.BinaryPath,
		"args":      []any{"hook", AgentName},
		"timeoutMs": 15000,
	}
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
			if isOurHookMap(hookMap) {
				matchedInGroup = true
				if !updated {
					newHooks = append(newHooks, desired)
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
			"hooks": []any{desired},
		})
	}
	eventsMap["Stop"] = newGroups
	hooksMap["events"] = eventsMap
	root["hooks"] = hooksMap

	if err := writeJSONMap(path, root); err != nil {
		return agent.InstallResult{}, err
	}
	return agent.InstallResult{
		ConfigPath: path,
		Notes: []string{
			"Registered Stop process hook in " + path + " (hooks.enabled=true)",
			"Start a new ZCode session (or restart ZCode) so the updated hooks config takes effect.",
			"If using project-level hooks in ZCode, authorize the hook via `zcode hooks trust review` and `zcode hooks trust grant`.",
		},
	}, nil
}

// Uninstall removes our Stop hook entry from hooks.events.Stop without touching other settings.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	path, err := a.configPath(opts)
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
	eventsMap, _ := hooksMap["events"].(map[string]any)
	if eventsMap == nil {
		return nil
	}

	rawStop, exists := eventsMap["Stop"]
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
			if isOurHookMap(hookMap) {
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
		delete(eventsMap, "Stop")
	} else {
		eventsMap["Stop"] = kept
	}
	if len(eventsMap) == 0 {
		delete(hooksMap, "events")
	} else {
		hooksMap["events"] = eventsMap
	}
	root["hooks"] = hooksMap
	return writeJSONMap(path, root)
}

// Check verifies whether hooks.enabled is true and our Stop hook is present under hooks.events.Stop.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	path, err := a.configPath(opts)
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	root, err := readJSONMap(path)
	if err != nil {
		return agent.CheckResult{ConfigPath: path, Detail: err.Error()}
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		return agent.CheckResult{ConfigPath: path, Detail: "Stop hook not registered"}
	}
	eventsMap, _ := hooksMap["events"].(map[string]any)
	found := false
	if eventsMap != nil {
		groups, _ := eventsMap["Stop"].([]any)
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
				if isOurHookMap(hookMap) {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
	}
	if !found {
		return agent.CheckResult{ConfigPath: path, Detail: "Stop hook not registered"}
	}
	if enabled, _ := hooksMap["enabled"].(bool); !enabled {
		return agent.CheckResult{ConfigPath: path, Detail: "Stop hook present, but hooks.enabled is not true"}
	}
	return agent.CheckResult{Installed: true, ConfigPath: path, Detail: "Stop hook registered and hooks.enabled=true"}
}

// ParseHookStdin decodes ZCode's hook stdin JSON payload (supporting both camelCase and snake_case).
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw struct {
		SessionID           string `json:"session_id"`
		SessionIDCamel      string `json:"sessionId"`
		TurnID              string `json:"turn_id"`
		TurnIDCamel         string `json:"turnId"`
		TranscriptPath      string `json:"transcript_path"`
		TranscriptPathCamel string `json:"transcriptPath"`
		CWD                 string `json:"cwd"`
		Workspace           string `json:"workspace"`
		HookEventName       string `json:"hook_event_name"`
		HookEventNameCamel  string `json:"hookEventName"`
		Event               string `json:"event"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse zcode hook stdin: %w", err)
	}
	return agent.HookEvent{
		SessionID:      firstNonEmpty(raw.SessionID, raw.SessionIDCamel),
		TurnID:         firstNonEmpty(raw.TurnID, raw.TurnIDCamel),
		TranscriptPath: firstNonEmpty(raw.TranscriptPath, raw.TranscriptPathCamel),
		CWD:            firstNonEmpty(raw.CWD, raw.Workspace),
		EventName:      firstNonEmpty(raw.HookEventName, raw.HookEventNameCamel, raw.Event),
	}, nil
}

// ResolveTranscript locates ZCode's rollout JSONL file under ~/.zcode/cli/rollout/model-io-*.jsonl
// (falling back to ~/.zcode/{projects,sessions,transcripts}).
//
// ZCode's Stop hook passes a synthetic temporary `transcript_path`
// (`<tmpdir>/zcode-hook-*/transcript.jsonl`) containing only a single assistant preview line.
// We ignore that stub and resolve the real rollout JSONL by session_id instead.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	explicitExists := false
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			explicitExists = true
			if !isSyntheticHookTranscript(ev.TranscriptPath) {
				if isModelIO, err := sniffModelIOFormat(ev.TranscriptPath); err == nil && isModelIO {
					return ev.TranscriptPath, nil
				}
			}
		}
	}
	home, err := a.homeDir()
	if err != nil {
		return "", err
	}

	searchRoots := []string{
		filepath.Join(home, ".zcode", "cli", "rollout"),
		filepath.Join(home, ".zcode", "projects"),
		filepath.Join(home, ".zcode", "sessions"),
		filepath.Join(home, ".zcode", "transcripts"),
	}
	var candidates []string
	for _, root := range searchRoots {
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
	if explicitExists && !isSyntheticHookTranscript(ev.TranscriptPath) {
		return ev.TranscriptPath, nil
	}
	return "", fmt.Errorf("no zcode rollout jsonl found for session %q", ev.SessionID)
}

func isSyntheticHookTranscript(path string) bool {
	if filepath.Base(path) != "transcript.jsonl" {
		return false
	}
	return strings.HasPrefix(filepath.Base(filepath.Dir(path)), "zcode-hook-")
}

// ParseTranscript parses either ZCode's native `model_io` rollout JSONL or a Claude-compatible JSONL.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		return nil, err
	}
	return res.Turns, nil
}

// ParseTranscriptWithOptions parses ZCode rollouts with diagnostic logging.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	isModelIO, err := sniffModelIOFormat(path)
	if err != nil {
		return agent.ParseResult{}, err
	}
	if !isModelIO {
		res, err := claudecode.New().ParseTranscriptWithOptions(path, opts)
		if err != nil {
			return agent.ParseResult{}, err
		}
		for i := range res.Turns {
			turnNumber := i + 1
			res.Turns[i].AgentName = AgentName
			res.Turns[i].Name = fmt.Sprintf("%s.turn #%d", AgentName, turnNumber)
			if res.Turns[i].Metadata == nil {
				res.Turns[i].Metadata = map[string]string{}
			}
			delete(res.Turns[i].Metadata, claudecode.AgentName+".turn_number")
			res.Turns[i].Metadata[AgentName+".turn_number"] = strconv.Itoa(turnNumber)
			for j := range res.Turns[i].LLMCalls {
				if p := inferProvider(res.Turns[i].LLMCalls[j].Model, ""); p != "" {
					res.Turns[i].LLMCalls[j].Provider = p
				}
			}
		}
		return res, nil
	}
	return a.parseModelIOTranscript(path, opts)
}

func sniffModelIOFormat(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open zcode transcript %s: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for i := 0; i < 10 && scanner.Scan(); i++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(line), &probe) == nil && probe.Type != "" {
			return probe.Type == "model_io", nil
		}
	}
	return false, scanner.Err()
}

func (a *Adapter) parseModelIOTranscript(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("open zcode rollout %s: %w", path, err)
	}
	defer f.Close()

	var (
		turnOrder []*ir.Turn
		turnByID  = map[string]*ir.Turn{}
		toolByID  = map[string]zcodeToolRef{}
		lineNo    int
		warnings  int
	)

	warn := func(msg string, args ...any) {
		warnings++
		if opts.Logger != nil {
			opts.Logger.Warn(msg, args...)
		}
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var rec zcodeModelIORecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			warn("zcode: skipping malformed JSONL line", "file", filepath.Base(path), "line", lineNo, "err", err)
			continue
		}
		if rec.Type != "model_io" {
			continue
		}
		// Skip auxiliary non-turn calls (e.g. session_title generation).
		if rec.QuerySource != "" && rec.QuerySource != "main_turn" {
			continue
		}

		startTS := parseTimestamp(rec.StartedAt)
		endTS := parseTimestamp(rec.CompletedAt)
		if endTS.IsZero() && !startTS.IsZero() && rec.DurationMs > 0 {
			endTS = startTS.Add(time.Duration(rec.DurationMs) * time.Millisecond)
		}
		if endTS.IsZero() {
			endTS = startTS
		}

		turnID := rec.TurnID
		if turnID == "" {
			turnID = fmt.Sprintf("zcode-turn-%d", len(turnOrder)+1)
		}
		turn, exists := turnByID[turnID]
		if !exists {
			turnNumber := len(turnOrder) + 1
			meta := map[string]string{
				AgentName + ".turn_number": strconv.Itoa(turnNumber),
			}
			if rec.TraceID != "" {
				meta["zcode_trace_id"] = rec.TraceID
			}
			turn = &ir.Turn{
				AgentName: AgentName,
				SessionID: rec.SessionID,
				TurnID:    turnID,
				Name:      fmt.Sprintf("%s.turn #%d", AgentName, turnNumber),
				StartTime: startTS,
				EndTime:   endTS,
				Metadata:  meta,
			}
			turnByID[turnID] = turn
			turnOrder = append(turnOrder, turn)
		}

		if !startTS.IsZero() && (turn.StartTime.IsZero() || startTS.Before(turn.StartTime)) {
			turn.StartTime = startTS
		}
		if !endTS.IsZero() && endTS.After(turn.EndTime) {
			turn.EndTime = endTS
		}
		turn.LastSourceLine = lineNo

		// Extract system prompt, user input, normalized input messages, tool definitions, and tool results from request.
		var inputMsgs []ir.Message
		var callToolDefs []ir.ToolDefinition
		if rec.Request != nil {
			var sysParts []string
			for _, m := range rec.Request.Messages {
				role := strings.ToLower(strings.TrimSpace(m.Role))
				contentStr := flattenMessageContent(m.Content)
				switch role {
				case "system":
					if turn.SystemPrompt == "" && contentStr != "" {
						sysParts = append(sysParts, contentStr)
					}
				case "user":
					if contentStr != "" {
						inputMsgs = appendCappedHistory(inputMsgs, ir.Message{Role: "user", Content: contentStr})
					}
				case "assistant":
					if contentStr != "" {
						inputMsgs = appendCappedHistory(inputMsgs, ir.Message{Role: "assistant", Content: contentStr})
					}
				case "tool":
					if m.ToolCallID != "" {
						if ref, ok := toolByID[m.ToolCallID]; ok {
							tc := &ref.turn.ToolCalls[ref.index]
							if tc.Result == "" {
								tc.Result = contentStr
								tc.IsError = m.IsError
								if m.IsError && tc.ErrorMessage == "" {
									tc.ErrorMessage = firstLine(contentStr)
								}
								if !startTS.IsZero() && (tc.EndTime.IsZero() || startTS.After(tc.EndTime)) {
									tc.EndTime = startTS
								}
							}
						}
					}
					inputMsgs = appendCappedHistory(inputMsgs, ir.Message{
						Role:       "tool",
						ToolCallID: m.ToolCallID,
						Content:    contentStr,
					})
				}
			}
			bodySystem, bodyTools := parseRequestBody(rec.Request.Body)
			if turn.SystemPrompt == "" {
				if len(sysParts) > 0 {
					turn.SystemPrompt = strings.Join(sysParts, "\n\n")
				} else if bodySystem != "" {
					turn.SystemPrompt = bodySystem
				}
			}
			callToolDefs = mergeToolDefinitions(bodyTools, toolDefsFromNames(rec.Request.ToolNames))
			if len(callToolDefs) > 0 {
				turn.ToolDefinitions = mergeToolDefinitions(turn.ToolDefinitions, callToolDefs)
			}
			if turn.UserInput == "" {
				// Pick the last user message in the turn's first model_io request.
				for i := len(inputMsgs) - 1; i >= 0; i-- {
					if inputMsgs[i].Role == "user" && strings.TrimSpace(inputMsgs[i].Content) != "" {
						turn.UserInput = inputMsgs[i].Content
						break
					}
				}
			}
		}

		// Build LLMCall + tool calls from response.
		modelID := ""
		providerID := ""
		if rec.Model != nil {
			modelID = rec.Model.ModelID
			providerID = rec.Model.ProviderID
		}
		if rec.Response != nil && rec.Response.ModelID != "" && modelID == "" {
			modelID = rec.Response.ModelID
		}

		callID := rec.RequestID
		if callID == "" && rec.Response != nil {
			callID = rec.Response.ResponseID
		}
		if callID == "" {
			callID = fmt.Sprintf("zcode-llm-%d", lineNo)
		}

		call := ir.LLMCall{
			ID:              callID,
			Provider:        inferProvider(modelID, providerID),
			Model:           modelID,
			StartTime:       startTS,
			EndTime:         endTS,
			Input:           inputMsgs,
			ToolDefinitions: callToolDefs,
		}
		if rec.Response != nil {
			call.ResponseModel = rec.Response.ModelID
			call.FinishReason = normalizeFinishReason(rec.Response.FinishReason)
			if rec.Response.Usage != nil {
				u := rec.Response.Usage
				total := u.TotalTokens
				if total == 0 {
					total = u.InputTokens + u.OutputTokens
				}
				call.Usage = ir.TokenUsage{
					Input:      u.InputTokens,
					Output:     u.OutputTokens,
					Total:      total,
					CacheRead:  u.CacheReadTokens,
					CacheWrite: u.CacheWriteTokens,
					Reasoning:  u.ReasoningTokens,
				}
			}
			outMsg := ir.Message{
				Role:      "assistant",
				Content:   rec.Response.Text,
				Reasoning: rec.Response.ReasoningText,
			}
			for i, tc := range rec.Response.ToolCalls {
				tcID := tc.ID
				if tcID == "" {
					tcID = fmt.Sprintf("zcode-tc-%d-%d", lineNo, i)
				}
				args := flattenRawJSON(tc.Input)
				outMsg.ToolCalls = append(outMsg.ToolCalls, ir.MessageToolCall{
					ID:        tcID,
					Name:      tc.Name,
					Arguments: args,
				})
				turn.ToolCalls = append(turn.ToolCalls, ir.ToolCall{
					CallID:    tcID,
					Name:      tc.Name,
					Arguments: args,
					StartTime: endTS,
					EndTime:   endTS,
				})
				toolByID[tcID] = zcodeToolRef{turn: turn, index: len(turn.ToolCalls) - 1}
			}
			if outMsg.Content != "" || outMsg.Reasoning != "" || len(outMsg.ToolCalls) > 0 {
				call.Output = []ir.Message{outMsg}
			}
			if strings.TrimSpace(rec.Response.Text) != "" {
				turn.FinalOutput = rec.Response.Text
			}
		}
		turn.LLMCalls = append(turn.LLMCalls, call)
	}
	if err := scanner.Err(); err != nil {
		return agent.ParseResult{}, fmt.Errorf("scan zcode rollout %s: %w", path, err)
	}

	if len(toolByID) > 0 {
		a.enrichToolTimingsFromLogs(path, turnOrder, toolByID)
	}

	turns := make([]ir.Turn, 0, len(turnOrder))
	for _, t := range turnOrder {
		turns = append(turns, *t)
	}
	return agent.ParseResult{
		Turns:    turns,
		Warnings: warnings,
	}, nil
}

type zcodeToolRef struct {
	turn  *ir.Turn
	index int
}

type zcodeToolTiming struct {
	start      time.Time
	end        time.Time
	durationMs int64
}

type zcodeLogEvent struct {
	Timestamp  string `json:"timestamp"`
	Event      string `json:"event"`
	ToolCallID string `json:"toolCallId"`
	DurationMs int64  `json:"durationMs"`
}

func (a *Adapter) enrichToolTimingsFromLogs(rolloutPath string, turns []*ir.Turn, toolByID map[string]zcodeToolRef) {
	logDir := a.resolveLogDir(rolloutPath)
	if logDir == "" {
		return
	}
	logFiles := findRelevantLogFiles(logDir, turns)
	if len(logFiles) == 0 {
		return
	}

	timings := make(map[string]*zcodeToolTiming, len(toolByID))
	for _, logPath := range logFiles {
		scanToolTimingsFromLog(logPath, toolByID, timings)
	}

	for id, ref := range toolByID {
		tm, ok := timings[id]
		if !ok {
			continue
		}
		start, end := tm.start, tm.end
		if start.IsZero() && !end.IsZero() && tm.durationMs > 0 {
			start = end.Add(-time.Duration(tm.durationMs) * time.Millisecond)
		}
		if end.IsZero() && !start.IsZero() && tm.durationMs > 0 {
			end = start.Add(time.Duration(tm.durationMs) * time.Millisecond)
		}
		if start.IsZero() || end.IsZero() || end.Before(start) {
			continue
		}
		tc := &ref.turn.ToolCalls[ref.index]
		tc.StartTime = start
		tc.EndTime = end
	}
}

func (a *Adapter) resolveLogDir(rolloutPath string) string {
	// Prefer sibling ../log next to .../cli/rollout/model-io-*.jsonl.
	sibling := filepath.Join(filepath.Dir(filepath.Dir(rolloutPath)), "log")
	if info, err := os.Stat(sibling); err == nil && info.IsDir() {
		return sibling
	}
	home, err := a.homeDir()
	if err != nil {
		return ""
	}
	defaultLogDir := filepath.Join(home, ".zcode", "cli", "log")
	if info, err := os.Stat(defaultLogDir); err == nil && info.IsDir() {
		return defaultLogDir
	}
	return ""
}

func findRelevantLogFiles(logDir string, turns []*ir.Turn) []string {
	entries, err := os.ReadDir(logDir)
	if err != nil {
		return nil
	}
	var minTS, maxTS time.Time
	for _, t := range turns {
		if !t.StartTime.IsZero() && (minTS.IsZero() || t.StartTime.Before(minTS)) {
			minTS = t.StartTime
		}
		if !t.EndTime.IsZero() && (maxTS.IsZero() || t.EndTime.After(maxTS)) {
			maxTS = t.EndTime
		}
	}
	// Expand by ±24h to account for local vs UTC date boundaries in zcode-YYYY-MM-DD.jsonl filenames.
	var minDay, maxDay time.Time
	if !minTS.IsZero() {
		minDay = minTS.UTC().Truncate(24 * time.Hour).AddDate(0, 0, -1)
	}
	if !maxTS.IsZero() {
		maxDay = maxTS.UTC().Truncate(24 * time.Hour).AddDate(0, 0, 1)
	}

	var files []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasPrefix(name, "zcode-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		datePart := strings.TrimSuffix(strings.TrimPrefix(name, "zcode-"), ".jsonl")
		if day, err := time.Parse("2006-01-02", datePart); err == nil && !minDay.IsZero() && !maxDay.IsZero() {
			if day.Before(minDay) || day.After(maxDay) {
				continue
			}
		}
		files = append(files, filepath.Join(logDir, name))
	}
	sort.Strings(files)
	return files
}

func scanToolTimingsFromLog(logPath string, needed map[string]zcodeToolRef, timings map[string]*zcodeToolTiming) {
	f, err := os.Open(logPath)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, `"tool.call.`) {
			continue
		}
		var ev zcodeLogEvent
		if json.Unmarshal([]byte(line), &ev) != nil || ev.ToolCallID == "" {
			continue
		}
		if _, ok := needed[ev.ToolCallID]; !ok {
			continue
		}
		ts := parseTimestamp(ev.Timestamp)
		if ts.IsZero() {
			continue
		}
		tm := timings[ev.ToolCallID]
		if tm == nil {
			tm = &zcodeToolTiming{}
			timings[ev.ToolCallID] = tm
		}
		switch ev.Event {
		case "tool.call.started":
			if tm.start.IsZero() || ts.Before(tm.start) {
				tm.start = ts
			}
		case "tool.call.completed", "tool.call.failed":
			if tm.end.IsZero() || ts.After(tm.end) {
				tm.end = ts
			}
			if ev.DurationMs > 0 {
				tm.durationMs = ev.DurationMs
			}
		}
	}
}

// --- ZCode model_io schema types ---

type zcodeModelIORecord struct {
	Type        string             `json:"type"`
	SessionID   string             `json:"sessionId"`
	TurnID      string             `json:"turnId"`
	TraceID     string             `json:"traceId"`
	RequestID   string             `json:"requestId"`
	QuerySource string             `json:"querySource"`
	StartedAt   string             `json:"startedAt"`
	CompletedAt string             `json:"completedAt"`
	DurationMs  int64              `json:"durationMs"`
	Model       *zcodeModelInfo    `json:"model"`
	Request     *zcodeModelRequest `json:"request"`
	Response    *zcodeModelResp    `json:"response"`
}

type zcodeModelInfo struct {
	ModelID    string `json:"modelId"`
	ProviderID string `json:"providerId"`
}

type zcodeModelRequest struct {
	Messages  []zcodeReqMessage `json:"messages"`
	ToolNames []string          `json:"toolNames"`
	Body      json.RawMessage   `json:"body"`
}

type zcodeReqMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	IsError    bool            `json:"isError"`
}

type zcodeModelResp struct {
	ResponseID    string            `json:"responseId"`
	ModelID       string            `json:"modelId"`
	FinishReason  string            `json:"finishReason"`
	Text          string            `json:"text"`
	ReasoningText string            `json:"reasoningText"`
	ToolCalls     []zcodeToolCall   `json:"toolCalls"`
	Usage         *zcodeTokenUsage  `json:"usage"`
}

type zcodeToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type zcodeTokenUsage struct {
	InputTokens      int64 `json:"inputTokens"`
	OutputTokens     int64 `json:"outputTokens"`
	TotalTokens      int64 `json:"totalTokens"`
	CacheReadTokens  int64 `json:"cacheReadTokens"`
	CacheWriteTokens int64 `json:"cacheWriteTokens"`
	ReasoningTokens  int64 `json:"reasoningTokens"`
}

// --- ZCode hooks config helpers ---

func isOurHookMap(h map[string]any) bool {
	cmd, _ := h["command"].(string)
	if strings.Contains(strings.ToLower(cmd), "traceslice-agent-tracing") {
		if args, ok := h["args"].([]any); ok && len(args) >= 2 {
			a0, _ := args[0].(string)
			a1, _ := args[1].(string)
			if a0 == "hook" && a1 == AgentName {
				return true
			}
		}
		if agent.MatchesHookCommand(cmd, "hook "+AgentName) {
			return true
		}
	}
	return false
}

func normalizeFinishReason(r string) string {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "tool-calls", "tool_use":
		return "tool_calls"
	case "end-turn", "end_turn":
		return "stop"
	default:
		return r
	}
}

func inferProvider(model, providerID string) string {
	combined := strings.ToLower(model + " " + providerID)
	switch {
	case strings.Contains(combined, "glm") || strings.Contains(combined, "bigmodel") || strings.Contains(combined, "zhipu"):
		return "zhipu"
	case strings.Contains(combined, "claude") || strings.Contains(combined, "anthropic"):
		return "anthropic"
	case strings.Contains(combined, "gpt") || strings.Contains(combined, "openai"):
		return "openai"
	case strings.Contains(combined, "deepseek"):
		return "deepseek"
	case strings.Contains(combined, "qwen"):
		return "alibaba"
	case strings.Contains(combined, "gemini"):
		return "google"
	case strings.Contains(combined, "kimi") || strings.Contains(combined, "moonshot"):
		return "moonshot"
	case strings.Contains(combined, "minimax"):
		return "minimax"
	default:
		return "zhipu"
	}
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
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil && len(blocks) > 0 {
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

func parseRequestBody(raw json.RawMessage) (string, []ir.ToolDefinition) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var body struct {
		System json.RawMessage   `json:"system"`
		Tools  []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return "", nil
	}
	return flattenMessageContent(body.System), extractToolDefinitions(body.Tools)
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

func toolDefsFromNames(names []string) []ir.ToolDefinition {
	var out []ir.ToolDefinition
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n != "" {
			out = append(out, ir.ToolDefinition{Name: n})
		}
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

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		return strings.TrimSpace(s[:nl])
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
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
