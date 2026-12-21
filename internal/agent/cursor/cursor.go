package cursor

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
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName      = "cursor"
	hookSubcommand = "hook cursor"
)

var cursorHookEvents = []string{
	"beforeSubmitPrompt",
	"afterShellExecution",
	"afterFileEdit",
	"afterMCPExecution",
	"stop",
}

// Adapter implements agent.TranscriptAdapter for Cursor Agent.
// Cursor emits intermediate tool events across multiple hooks (beforeSubmitPrompt,
// afterShellExecution, afterFileEdit, afterMCPExecution) and finalizes on `stop`.
// Intermediate hooks append quickly to a local per-conversation JSONL buffer;
// `stop` merges buffered tool events with Cursor's transcript into full IR turns.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests.
	HomeDir string
	// BufferDir overrides ~/.traceslice/state/cursor-events in tests.
	BufferDir string
}

// New returns a Cursor adapter.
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
	return filepath.Join(stateDir, "cursor-events"), nil
}

// Install registers Cursor v1 lifecycle hooks in ~/.cursor/hooks.json (or <project>/.cursor/hooks.json)
// while preserving any existing user hooks.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	path, err := a.hooksPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return agent.InstallResult{}, fmt.Errorf("create cursor dir: %w", err)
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

	for _, evName := range cursorHookEvents {
		cmd := fmt.Sprintf("%s %s", opts.BinaryPath, hookSubcommand)
		entries := decodeCursorHooks(hooksMap[evName])
		updated := false
		for i := range entries {
			if strings.Contains(entries[i].Command, hookSubcommand) {
				entries[i].Command = cmd
				updated = true
			}
		}
		if !updated {
			entries = append(entries, cursorHookEntry{Command: cmd})
		}
		hooksMap[evName] = entries
	}
	root["hooks"] = hooksMap

	if err := writeJSONMap(path, root); err != nil {
		return agent.InstallResult{}, err
	}
	return agent.InstallResult{
		ConfigPath: path,
		Notes: []string{
			"Registered Cursor lifecycle hooks (beforeSubmitPrompt, afterShellExecution, afterFileEdit, afterMCPExecution, stop) in " + path,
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
	for _, evName := range cursorHookEvents {
		entries := decodeCursorHooks(hooksMap[evName])
		var kept []cursorHookEntry
		for _, e := range entries {
			if !strings.Contains(e.Command, hookSubcommand) {
				kept = append(kept, e)
			}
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

// Check verifies whether Cursor's `stop` hook is registered in hooks.json.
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
		return agent.CheckResult{ConfigPath: path, Detail: "Cursor hooks not registered"}
	}
	for _, e := range decodeCursorHooks(hooksMap["stop"]) {
		if strings.Contains(e.Command, hookSubcommand) {
			return agent.CheckResult{Installed: true, ConfigPath: path, Detail: "Cursor lifecycle hooks registered"}
		}
	}
	return agent.CheckResult{ConfigPath: path, Detail: "Cursor stop hook not registered"}
}

// ParseHookStdin decodes Cursor's hook stdin JSON payload.
// For non-stop intermediate events (beforeSubmitPrompt / afterShellExecution / afterFileEdit / afterMCPExecution),
// it immediately buffers the event to disk and sets EventName so the collector skips exporting until `stop`.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw cursorRawEvent
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse cursor hook stdin: %w", err)
	}

	sid := raw.ConversationID
	if sid == "" {
		sid = raw.SessionID
	}
	evName := raw.HookEventName
	if evName == "" {
		evName = raw.Event
	}
	cwd := raw.CWD
	if cwd == "" && len(raw.WorkspaceRoots) > 0 {
		cwd = raw.WorkspaceRoots[0]
	}

	// Buffer every Cursor hook event so `stop` can merge prompt + tool events even when
	// Cursor's transcript omits shell/MCP outputs.
	if sid != "" && evName != "" && evName != "stop" {
		_ = a.appendBufferedEvent(sid, raw)
	}

	return agent.HookEvent{
		SessionID:      sid,
		TranscriptPath: raw.TranscriptPath,
		CWD:            cwd,
		EventName:      evName,
	}, nil
}

// ShouldExportHookEvent returns true only on Cursor's `stop` event; intermediate hooks only buffer locally.
func (a *Adapter) ShouldExportHookEvent(ev agent.HookEvent) bool {
	return !IsIntermediateEvent(ev.EventName)
}

// IsIntermediateEvent reports whether a Cursor hook event should only buffer and not trigger export yet.
func IsIntermediateEvent(evName string) bool {
	return evName != "" && evName != "stop"
}

// ResolveTranscript locates either the Cursor transcript file or our buffered event file for this conversation.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}

	if home, err := a.homeDir(); err == nil {
		root := filepath.Join(home, ".cursor", "projects")
		var candidates []string
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
				return nil
			}
			if !strings.Contains(p, "agent-transcripts") {
				return nil
			}
			if ev.SessionID == "" || strings.Contains(filepath.Base(p), ev.SessionID) {
				candidates = append(candidates, p)
			}
			return nil
		})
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

	// Fallback: synthesize turns purely from buffered Cursor hook events.
	if ev.SessionID != "" {
		if bufPath, err := a.bufferFilePath(ev.SessionID); err == nil {
			if _, err := os.Stat(bufPath); err == nil {
				return bufPath, nil
			}
		}
	}
	return "", fmt.Errorf("no cursor transcript or event buffer found for conversation %q", ev.SessionID)
}

// ParseTranscript parses a Cursor transcript JSONL (or buffered hook event JSONL)
// and merges any buffered shell/file-edit/MCP tool events into the resulting IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open cursor transcript %s: %w", path, err)
	}
	defer f.Close()

	var (
		turns   []ir.Turn
		cur     *ir.Turn
		turnIdx int
		sid     = strings.TrimSuffix(filepath.Base(path), ".jsonl")
		lineNo  int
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
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		// Try buffered Cursor hook event first.
		var ev cursorBufferedRecord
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
					TurnID:         fmt.Sprintf("cursor-turn-%d", turnIdx),
					Name:           "cursor.turn",
					CWD:            ev.CWD,
					StartTime:      ts,
					EndTime:        ts,
					UserInput:      ev.Prompt,
					LastSourceLine: lineNo,
				}
			case "afterShellExecution":
				if cur == nil {
					turnIdx++
					cur = &ir.Turn{AgentName: AgentName, SessionID: sid, TurnID: fmt.Sprintf("cursor-turn-%d", turnIdx), Name: "cursor.turn", StartTime: ts, EndTime: ts}
				}
				cur.ToolCalls = append(cur.ToolCalls, ir.ToolCall{
					CallID:    fmt.Sprintf("shell-%d", lineNo),
					Name:      "shell",
					Arguments: ev.Command,
					Result:    ev.Output,
					IsError:   ev.ExitCode != nil && *ev.ExitCode != 0,
					StartTime: ts,
					EndTime:   ts,
				})
				cur.EndTime = ts
				cur.LastSourceLine = lineNo
			case "afterFileEdit":
				if cur == nil {
					turnIdx++
					cur = &ir.Turn{AgentName: AgentName, SessionID: sid, TurnID: fmt.Sprintf("cursor-turn-%d", turnIdx), Name: "cursor.turn", StartTime: ts, EndTime: ts}
				}
				cur.ToolCalls = append(cur.ToolCalls, ir.ToolCall{
					CallID:    fmt.Sprintf("edit-%d", lineNo),
					Name:      "file_edit",
					Arguments: ev.FilePath,
					Result:    ev.Summary,
					StartTime: ts,
					EndTime:   ts,
				})
				cur.EndTime = ts
				cur.LastSourceLine = lineNo
			case "afterMCPExecution":
				if cur == nil {
					turnIdx++
					cur = &ir.Turn{AgentName: AgentName, SessionID: sid, TurnID: fmt.Sprintf("cursor-turn-%d", turnIdx), Name: "cursor.turn", StartTime: ts, EndTime: ts}
				}
				name := ev.ToolName
				if name == "" {
					name = "mcp_tool"
				}
				cur.ToolCalls = append(cur.ToolCalls, ir.ToolCall{
					CallID:    fmt.Sprintf("mcp-%d", lineNo),
					Name:      name,
					Arguments: strings.TrimSpace(string(ev.ToolInput)),
					Result:    ev.Output,
					StartTime: ts,
					EndTime:   ts,
				})
				cur.EndTime = ts
				cur.LastSourceLine = lineNo
			}
			continue
		}

		// Otherwise parse generic transcript message line ({role, content, timestamp, model}).
		var msg cursorTranscriptLine
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		ts := parseTimestamp(msg.Timestamp)
		text := flattenMessageContent(msg.Content)
		switch strings.ToLower(msg.Role) {
		case "user":
			if strings.TrimSpace(text) == "" {
				continue
			}
			flushTurn()
			turnIdx++
			turnID := msg.ID
			if turnID == "" {
				turnID = fmt.Sprintf("cursor-turn-%d", turnIdx)
			}
			cur = &ir.Turn{
				AgentName:      AgentName,
				SessionID:      sid,
				TurnID:         turnID,
				Name:           "cursor.turn",
				StartTime:      ts,
				EndTime:        ts,
				UserInput:      text,
				LastSourceLine: lineNo,
			}
		case "assistant":
			if cur == nil {
				turnIdx++
				cur = &ir.Turn{AgentName: AgentName, SessionID: sid, TurnID: fmt.Sprintf("cursor-turn-%d", turnIdx), Name: "cursor.turn", StartTime: ts, EndTime: ts}
			}
			if strings.TrimSpace(text) != "" {
				cur.FinalOutput = text
				cur.LLMCalls = append(cur.LLMCalls, ir.LLMCall{
					ID:           fmt.Sprintf("cursor-llm-%d", lineNo),
					Model:        msg.Model,
					StartTime:    ts,
					EndTime:      ts,
					Output:       []ir.Message{{Role: "assistant", Content: text}},
					FinishReason: "stop",
				})
			}
			if !ts.IsZero() {
				cur.EndTime = ts
			}
			cur.LastSourceLine = lineNo
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan cursor transcript %s: %w", path, err)
	}
	flushTurn()

	// If we parsed a Cursor transcript file (not the buffer itself), merge any buffered tool events into the latest turn.
	if bufPath, err := a.bufferFilePath(sid); err == nil && bufPath != path {
		if buffered := a.readBufferedTools(bufPath); len(buffered) > 0 && len(turns) > 0 {
			turns[len(turns)-1].ToolCalls = append(turns[len(turns)-1].ToolCalls, buffered...)
		}
	}
	return turns, nil
}

func (a *Adapter) bufferFilePath(sessionID string) (string, error) {
	dir, err := a.bufferDir()
	if err != nil {
		return "", err
	}
	safe := strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(sessionID)
	return filepath.Join(dir, safe+".jsonl"), nil
}

func (a *Adapter) appendBufferedEvent(sessionID string, raw cursorRawEvent) error {
	p, err := a.bufferFilePath(sessionID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	rec := cursorBufferedRecord{
		Timestamp:      time.Now().UTC().Format(time.RFC3339Nano),
		ConversationID: sessionID,
		HookEventName:  raw.HookEventName,
		CWD:            raw.CWD,
		Prompt:         raw.Prompt,
		Command:        raw.Command,
		Output:         raw.Output,
		ExitCode:       raw.ExitCode,
		FilePath:       raw.FilePath,
		ToolName:       raw.ToolName,
		ToolInput:      raw.ToolInput,
	}
	if rec.HookEventName == "" {
		rec.HookEventName = raw.Event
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

func (a *Adapter) readBufferedTools(path string) []ir.ToolCall {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []ir.ToolCall
	scanner := bufio.NewScanner(f)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		var ev cursorBufferedRecord
		if json.Unmarshal(scanner.Bytes(), &ev) != nil {
			continue
		}
		ts := parseTimestamp(ev.Timestamp)
		switch ev.HookEventName {
		case "afterShellExecution":
			out = append(out, ir.ToolCall{
				CallID:    fmt.Sprintf("shell-%d", lineNo),
				Name:      "shell",
				Arguments: ev.Command,
				Result:    ev.Output,
				IsError:   ev.ExitCode != nil && *ev.ExitCode != 0,
				StartTime: ts,
				EndTime:   ts,
			})
		case "afterFileEdit":
			out = append(out, ir.ToolCall{
				CallID:    fmt.Sprintf("edit-%d", lineNo),
				Name:      "file_edit",
				Arguments: ev.FilePath,
				Result:    ev.Summary,
				StartTime: ts,
				EndTime:   ts,
			})
		case "afterMCPExecution":
			name := ev.ToolName
			if name == "" {
				name = "mcp_tool"
			}
			out = append(out, ir.ToolCall{
				CallID:    fmt.Sprintf("mcp-%d", lineNo),
				Name:      name,
				Arguments: strings.TrimSpace(string(ev.ToolInput)),
				Result:    ev.Output,
				StartTime: ts,
				EndTime:   ts,
			})
		}
	}
	return out
}

type cursorHookEntry struct {
	Command string `json:"command"`
}

type cursorRawEvent struct {
	ConversationID string          `json:"conversation_id"`
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	HookEventName  string          `json:"hook_event_name"`
	Event          string          `json:"event"`
	CWD            string          `json:"cwd"`
	WorkspaceRoots []string        `json:"workspace_roots"`
	Prompt         string          `json:"prompt"`
	Command        string          `json:"command"`
	Output         string          `json:"output"`
	ExitCode       *int            `json:"exit_code"`
	FilePath       string          `json:"file_path"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
}

type cursorBufferedRecord struct {
	Timestamp      string          `json:"timestamp"`
	ConversationID string          `json:"conversation_id"`
	HookEventName  string          `json:"hook_event_name"`
	CWD            string          `json:"cwd,omitempty"`
	Prompt         string          `json:"prompt,omitempty"`
	Command        string          `json:"command,omitempty"`
	Output         string          `json:"output,omitempty"`
	ExitCode       *int            `json:"exit_code,omitempty"`
	FilePath       string          `json:"file_path,omitempty"`
	Summary        string          `json:"summary,omitempty"`
	ToolName       string          `json:"tool_name,omitempty"`
	ToolInput      json.RawMessage `json:"tool_input,omitempty"`
}

type cursorTranscriptLine struct {
	ID        string          `json:"id"`
	Role      string          `json:"role"`
	Model     string          `json:"model"`
	Timestamp string          `json:"timestamp"`
	Content   json.RawMessage `json:"content"`
}

func flattenMessageContent(raw json.RawMessage) string {
	if len(raw) == 0 {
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
		return strings.Join(parts, "\n")
	}
	return strings.TrimSpace(string(raw))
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

func decodeCursorHooks(v any) []cursorHookEntry {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out []cursorHookEntry
	_ = json.Unmarshal(b, &out)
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
