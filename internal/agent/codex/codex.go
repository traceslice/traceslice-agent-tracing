package codex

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
	AgentName      = "codex"
	hookSubcommand = "hook codex"
)

// Adapter implements agent.Adapter for OpenAI Codex CLI.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests.
	HomeDir string
}

// New returns a Codex adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Name() string     { return AgentName }
func (a *Adapter) Mode() agent.Mode { return agent.ModeHookTranscript }

func (a *Adapter) codexDir(opts agent.InstallOptions) (string, error) {
	if opts.Scope == "project" && opts.ProjectDir != "" {
		return filepath.Join(opts.ProjectDir, ".codex"), nil
	}
	home := a.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
	}
	return filepath.Join(home, ".codex"), nil
}

// Install registers a Stop command hook in hooks.json and ensures [features] hooks = true in config.toml.
// It never touches Codex's top-level `notify` setting so tools like Computer Use keep working.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	dir, err := a.codexDir(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return agent.InstallResult{}, fmt.Errorf("create codex dir: %w", err)
	}

	hooksPath := filepath.Join(dir, "hooks.json")
	cmd := fmt.Sprintf("%s %s", opts.BinaryPath, hookSubcommand)
	if err := upsertStopHook(hooksPath, cmd); err != nil {
		return agent.InstallResult{}, err
	}

	tomlPath := filepath.Join(dir, "config.toml")
	if err := ensureFeaturesHooksEnabled(tomlPath); err != nil {
		return agent.InstallResult{}, err
	}

	return agent.InstallResult{
		ConfigPath: hooksPath,
		Notes: []string{
			"Registered Stop hook in " + hooksPath + " and ensured [features] hooks = true in " + tomlPath,
			"On your next Codex session, trust the hook if prompted (or run /hooks in Codex).",
		},
	}, nil
}

// Uninstall removes the traceslice Stop hook from hooks.json.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	dir, err := a.codexDir(opts)
	if err != nil {
		return err
	}
	hooksPath := filepath.Join(dir, "hooks.json")
	return removeStopHook(hooksPath)
}

// Check verifies whether hooks.json contains our Stop hook and config.toml enables features.hooks.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	dir, err := a.codexDir(opts)
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	hooksPath := filepath.Join(dir, "hooks.json")
	hasHook, err := hasStopHook(hooksPath)
	if err != nil {
		return agent.CheckResult{ConfigPath: hooksPath, Detail: err.Error()}
	}
	if !hasHook {
		return agent.CheckResult{ConfigPath: hooksPath, Detail: "Stop hook not registered"}
	}
	tomlPath := filepath.Join(dir, "config.toml")
	if !featuresHooksEnabled(tomlPath) {
		return agent.CheckResult{ConfigPath: hooksPath, Detail: "Stop hook present, but [features] hooks = true missing in config.toml"}
	}
	return agent.CheckResult{Installed: true, ConfigPath: hooksPath, Detail: "Stop hook registered and features.hooks enabled"}
}

// ParseHookStdin decodes Codex's Stop hook stdin JSON payload.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	var raw struct {
		SessionID      string `json:"session_id"`
		ThreadID       string `json:"thread_id"`
		TranscriptPath string `json:"transcript_path"`
		RolloutPath    string `json:"rollout_path"`
		CWD            string `json:"cwd"`
		HookEventName  string `json:"hook_event_name"`
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse codex hook stdin: %w", err)
	}
	sid := raw.SessionID
	if sid == "" {
		sid = raw.ThreadID
	}
	tp := raw.TranscriptPath
	if tp == "" {
		tp = raw.RolloutPath
	}
	return agent.HookEvent{
		SessionID:      sid,
		TranscriptPath: tp,
		CWD:            raw.CWD,
		EventName:      raw.HookEventName,
	}, nil
}

// ResolveTranscript locates the rollout JSONL file from the hook event or by searching ~/.codex/sessions.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}
	dir, err := a.codexDir(agent.InstallOptions{Scope: "global"})
	if err != nil {
		return "", err
	}

	var candidates []string
	for _, sub := range []string{"sessions", "archived_sessions"} {
		root := filepath.Join(dir, sub)
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
				return nil
			}
			if ev.SessionID == "" || strings.Contains(filepath.Base(p), ev.SessionID) {
				candidates = append(candidates, p)
			}
			return nil
		})
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no codex rollout jsonl found for session %q", ev.SessionID)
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

// ParseTranscript parses a Codex rollout JSONL file into normalized IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open codex rollout %s: %w", path, err)
	}
	defer f.Close()

	var (
		sessionID     string
		cliVersion    string
		cwd           string
		modelProvider = "openai"
		currentModel  string
		systemPrompt  string

		turns      []ir.Turn
		cur        *ir.Turn
		turnIdx    int
		pendingTC  = map[string]int{} // call_id -> index in cur.ToolCalls
		curHistory []ir.Message
		lineNo     int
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
		pendingTC = map[string]int{}
	}

	startTurn := func(ts time.Time, turnID, userMsg string) {
		flushTurn()
		turnIdx++
		if turnID == "" {
			turnID = fmt.Sprintf("turn-%d", turnIdx)
		}
		cur = &ir.Turn{
			AgentName:    AgentName,
			AgentVersion: cliVersion,
			SessionID:    sessionID,
			TurnID:       turnID,
			Name:         "codex.turn",
			CWD:          cwd,
			StartTime:    ts,
			EndTime:      ts,
			UserInput:    userMsg,
			SystemPrompt: systemPrompt,
		}
		if userMsg != "" {
			curHistory = append(curHistory, ir.Message{Role: "user", Content: userMsg})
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

		var rec rolloutRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		ts := parseTimestamp(rec.Timestamp)

		switch rec.Type {
		case "session_meta":
			var meta sessionMetaPayload
			if json.Unmarshal(rec.Payload, &meta) == nil {
				if meta.ID != "" {
					sessionID = meta.ID
				}
				if meta.CLIVersion != "" {
					cliVersion = meta.CLIVersion
				}
				if meta.CWD != "" {
					cwd = meta.CWD
				}
				if meta.ModelProvider != "" {
					modelProvider = meta.ModelProvider
				}
				if meta.BaseInstructions != "" {
					systemPrompt = meta.BaseInstructions
				}
			}

		case "turn_context":
			var tc turnContextPayload
			if json.Unmarshal(rec.Payload, &tc) == nil {
				if tc.Model != "" {
					currentModel = tc.Model
				}
				if tc.CWD != "" {
					cwd = tc.CWD
				}
				if cur != nil && tc.TurnID != "" && strings.HasPrefix(cur.TurnID, "turn-") {
					cur.TurnID = tc.TurnID
				}
			}

		case "event_msg":
			var ev eventMsgPayload
			if json.Unmarshal(rec.Payload, &ev) != nil {
				continue
			}
			switch ev.Type {
			case "user_message":
				msg := strings.TrimSpace(ev.Message)
				if msg != "" {
					startTurn(ts, "", msg)
					cur.LastSourceLine = lineNo
				}
			case "agent_message":
				if cur != nil && strings.TrimSpace(ev.Message) != "" {
					cur.FinalOutput = ev.Message
					if !ts.IsZero() {
						cur.EndTime = ts
					}
					cur.LastSourceLine = lineNo
				}
			case "token_count":
				if cur != nil && ev.Info != nil && ev.Info.LastTokenUsage != nil {
					u := ev.Info.LastTokenUsage
					usage := ir.TokenUsage{
						Input:     u.InputTokens,
						Output:    u.OutputTokens,
						Total:     u.TotalTokens,
						CacheRead: u.CachedInputTokens,
						Reasoning: u.ReasoningOutputTokens,
					}
					if len(cur.LLMCalls) > 0 {
						last := &cur.LLMCalls[len(cur.LLMCalls)-1]
						if last.Usage.Input == 0 && last.Usage.Output == 0 {
							last.Usage = usage
						}
					} else {
						cur.LLMCalls = append(cur.LLMCalls, ir.LLMCall{
							ID:        fmt.Sprintf("llm-%d", lineNo),
							Provider:  modelProvider,
							Model:     currentModel,
							StartTime: ts,
							EndTime:   ts,
							Usage:     usage,
						})
					}
					cur.LastSourceLine = lineNo
				}
			case "task_complete", "turn_complete":
				if cur != nil {
					if !ts.IsZero() {
						cur.EndTime = ts
					}
					cur.LastSourceLine = lineNo
				}
			}

		case "response_item":
			var item responseItemPayload
			if json.Unmarshal(rec.Payload, &item) != nil {
				continue
			}
			switch item.Type {
			case "message":
				text := extractContentText(item.Content)
				switch item.Role {
				case "user":
					if cur == nil && strings.TrimSpace(text) != "" {
						startTurn(ts, "", text)
						cur.LastSourceLine = lineNo
					}
				case "assistant":
					if cur == nil {
						startTurn(ts, "", "")
					}
					if strings.TrimSpace(text) != "" {
						cur.FinalOutput = text
						outMsg := ir.Message{Role: "assistant", Content: text}
						cur.LLMCalls = append(cur.LLMCalls, ir.LLMCall{
							ID:           fmt.Sprintf("msg-%d", lineNo),
							Provider:     modelProvider,
							Model:        currentModel,
							StartTime:    ts,
							EndTime:      ts,
							Input:        cloneMessages(curHistory),
							Output:       []ir.Message{outMsg},
							FinishReason: "stop",
						})
						curHistory = append(curHistory, outMsg)
					}
					if !ts.IsZero() {
						cur.EndTime = ts
					}
					cur.LastSourceLine = lineNo
				}

			case "function_call", "custom_tool_call":
				if cur == nil {
					startTurn(ts, "", "")
				}
				args := item.Arguments
				if args == "" {
					args = item.Input
				}
				tc := ir.ToolCall{
					CallID:    item.CallID,
					Name:      item.Name,
					Arguments: args,
					StartTime: ts,
					EndTime:   ts,
				}
				cur.ToolCalls = append(cur.ToolCalls, tc)
				if item.CallID != "" {
					pendingTC[item.CallID] = len(cur.ToolCalls) - 1
				}
				// Ensure an LLM call records this tool_call generation if none precedes it cleanly.
				toolCallMsg := ir.Message{
					Role: "assistant",
					ToolCalls: []ir.MessageToolCall{{
						ID:        item.CallID,
						Name:      item.Name,
						Arguments: args,
					}},
				}
				cur.LLMCalls = append(cur.LLMCalls, ir.LLMCall{
					ID:           fmt.Sprintf("tc-llm-%d", lineNo),
					Provider:     modelProvider,
					Model:        currentModel,
					StartTime:    ts,
					EndTime:      ts,
					Input:        cloneMessages(curHistory),
					Output:       []ir.Message{toolCallMsg},
					FinishReason: "tool_calls",
				})
				curHistory = append(curHistory, toolCallMsg)
				if !ts.IsZero() {
					cur.EndTime = ts
				}
				cur.LastSourceLine = lineNo

			case "function_call_output", "custom_tool_call_output":
				if cur != nil {
					if idx, ok := pendingTC[item.CallID]; ok {
						cur.ToolCalls[idx].Result = item.Output
						if !ts.IsZero() {
							cur.ToolCalls[idx].EndTime = ts
						}
					}
					curHistory = append(curHistory, ir.Message{
						Role:       "tool",
						ToolCallID: item.CallID,
						Content:    item.Output,
					})
					if !ts.IsZero() {
						cur.EndTime = ts
					}
					cur.LastSourceLine = lineNo
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan codex rollout %s: %w", path, err)
	}
	flushTurn()
	return turns, nil
}

// --- JSONL schema types ---

type rolloutRecord struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type sessionMetaPayload struct {
	ID               string `json:"id"`
	CWD              string `json:"cwd"`
	CLIVersion       string `json:"cli_version"`
	ModelProvider    string `json:"model_provider"`
	BaseInstructions string `json:"base_instructions"`
}

type turnContextPayload struct {
	TurnID string `json:"turn_id"`
	CWD    string `json:"cwd"`
	Model  string `json:"model"`
}

type eventMsgPayload struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Text    string `json:"text"`
	Info    *struct {
		LastTokenUsage *struct {
			InputTokens           int64 `json:"input_tokens"`
			CachedInputTokens     int64 `json:"cached_input_tokens"`
			OutputTokens          int64 `json:"output_tokens"`
			ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
			TotalTokens           int64 `json:"total_tokens"`
		} `json:"last_token_usage"`
	} `json:"info"`
}

type responseItemPayload struct {
	Type      string         `json:"type"`
	Role      string         `json:"role"`
	Content   []contentBlock `json:"content"`
	Name      string         `json:"name"`
	Arguments string         `json:"arguments"`
	Input     string         `json:"input"`
	CallID    string         `json:"call_id"`
	Output    string         `json:"output"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func extractContentText(blocks []contentBlock) string {
	var parts []string
	for _, b := range blocks {
		if strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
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

// --- hooks.json & config.toml helpers ---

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

func upsertStopHook(hooksPath, cmd string) error {
	root, err := readJSONMap(hooksPath)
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
	return writeJSONMap(hooksPath, root)
}

func removeStopHook(hooksPath string) error {
	root, err := readJSONMap(hooksPath)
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
	root["hooks"] = hooksMap
	return writeJSONMap(hooksPath, root)
}

func hasStopHook(hooksPath string) (bool, error) {
	root, err := readJSONMap(hooksPath)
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

// ensureFeaturesHooksEnabled patches [features] hooks = true in config.toml without
// stripping user comments or touching other sections like `notify`.
func ensureFeaturesHooksEnabled(tomlPath string) error {
	data, err := os.ReadFile(tomlPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", tomlPath, err)
	}
	content := string(data)
	if featuresHooksEnabledContent(content) {
		return nil
	}

	lines := strings.Split(content, "\n")
	inFeatures := false
	featuresIdx := -1
	hooksLineIdx := -1

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if trimmed == "[features]" {
				inFeatures = true
				featuresIdx = i
			} else {
				inFeatures = false
			}
			continue
		}
		if inFeatures && strings.HasPrefix(trimmed, "hooks") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "hooks"))
			if strings.HasPrefix(rest, "=") {
				hooksLineIdx = i
				break
			}
		}
	}

	switch {
	case hooksLineIdx >= 0:
		lines[hooksLineIdx] = "hooks = true"
	case featuresIdx >= 0:
		out := make([]string, 0, len(lines)+1)
		out = append(out, lines[:featuresIdx+1]...)
		out = append(out, "hooks = true")
		out = append(out, lines[featuresIdx+1:]...)
		lines = out
	default:
		if strings.TrimSpace(content) != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		content += "\n[features]\nhooks = true\n"
		return atomicWrite(tomlPath, []byte(content), 0o600)
	}

	return atomicWrite(tomlPath, []byte(strings.Join(lines, "\n")), 0o600)
}

func featuresHooksEnabled(tomlPath string) bool {
	data, err := os.ReadFile(tomlPath)
	if err != nil {
		return false
	}
	return featuresHooksEnabledContent(string(data))
}

func featuresHooksEnabledContent(content string) bool {
	inFeatures := false
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inFeatures = trimmed == "[features]"
			continue
		}
		if inFeatures && strings.HasPrefix(trimmed, "hooks") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "hooks"))
			if strings.HasPrefix(rest, "=") {
				val := strings.TrimSpace(strings.TrimPrefix(rest, "="))
				if idx := strings.IndexByte(val, '#'); idx >= 0 {
					val = strings.TrimSpace(val[:idx])
				}
				return val == "true"
			}
		}
	}
	return false
}

func atomicWrite(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
