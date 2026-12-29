package kimi

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName      = "kimi"
	EnvKimiHome    = "KIMI_CODE_HOME"
	hookSubcommand = "hook kimi"
)

var (
	tomlArrayTableHeaderRe = regexp.MustCompile(`^\s*\[\[([^\]]+)\]\]\s*(?:#.*)?$`)
	tomlTableHeaderRe      = regexp.MustCompile(`^\s*\[([^\]\[]+)\]\s*(?:#.*)?$`)
	tomlKeyValueRe         = regexp.MustCompile(`^\s*([A-Za-z0-9_-]+)\s*=\s*(.*)$`)
	kimiMetaTagRe          = regexp.MustCompile(`(?s)^\s*<meta\b[^>]*/>\s*`)
)

// Adapter implements agent.ContextualTranscriptAdapter for Moonshot AI's Kimi Code CLI
// (and can be configured for Kimi Desktop's embedded kimi-code runtime).
type Adapter struct {
	// AgentNameOverride overrides the reported agent name and hook subcommand (defaults to "kimi").
	AgentNameOverride string
	// EnvHomeOverride overrides the home-dir environment variable (defaults to "KIMI_CODE_HOME").
	EnvHomeOverride string
	// DefaultDirFunc resolves the default Kimi home directory when KimiHome/env are unset.
	// It receives the resolved user home directory (which may be HomeDir in tests).
	DefaultDirFunc func(home string) string
	// DisplayName is used in install notes (defaults to "Kimi Code CLI").
	DisplayName string
	// SkipInternalSessions skips Kimi Desktop internal sessions such as ctitle-* (conversation-title).
	SkipInternalSessions bool
	// HomeDir overrides os.UserHomeDir() in tests (ignored if KimiHome or env var is set).
	HomeDir string
	// KimiHome overrides $KIMI_CODE_HOME directly in tests.
	KimiHome string
}

// New returns a Kimi Code CLI adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Name() string {
	if a.AgentNameOverride != "" {
		return a.AgentNameOverride
	}
	return AgentName
}

func (a *Adapter) hookSubcmd() string {
	return "hook " + a.Name()
}

func (a *Adapter) envHomeVar() string {
	if a.EnvHomeOverride != "" {
		return a.EnvHomeOverride
	}
	return EnvKimiHome
}

func (a *Adapter) displayName() string {
	if a.DisplayName != "" {
		return a.DisplayName
	}
	return "Kimi Code CLI"
}

func (a *Adapter) Mode() agent.Mode { return agent.ModeHookTranscript }

func (a *Adapter) kimiDir(opts agent.InstallOptions) (string, error) {
	if opts.Scope == "project" && opts.ProjectDir != "" && a.DefaultDirFunc == nil {
		return filepath.Join(opts.ProjectDir, ".kimi-code"), nil
	}
	if a.KimiHome != "" {
		return a.KimiHome, nil
	}
	if env := strings.TrimSpace(os.Getenv(a.envHomeVar())); env != "" {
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
	if a.DefaultDirFunc != nil {
		return a.DefaultDirFunc(home), nil
	}
	return filepath.Join(home, ".kimi-code"), nil
}

// Install registers a Stop hook in the Kimi config.toml.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	dir, err := a.kimiDir(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return agent.InstallResult{}, fmt.Errorf("create %s config dir: %w", a.Name(), err)
	}

	configPath := filepath.Join(dir, "config.toml")
	cmd := agent.FormatShellCommand(opts.BinaryPath, "hook", a.Name())
	if err := upsertKimiStopHookFor(configPath, cmd, a.hookSubcmd()); err != nil {
		return agent.InstallResult{}, err
	}

	return agent.InstallResult{
		ConfigPath: configPath,
		Notes: []string{
			"Registered Stop hook in " + configPath,
			"Start a new " + a.displayName() + " session to begin exporting traces.",
		},
	}, nil
}

// Uninstall removes the traceslice Stop hook from Kimi's config.toml.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	dir, err := a.kimiDir(opts)
	if err != nil {
		return err
	}
	return removeKimiStopHookFor(filepath.Join(dir, "config.toml"), a.hookSubcmd())
}

// Check verifies whether Kimi's config.toml contains our Stop hook.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	dir, err := a.kimiDir(opts)
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	configPath := filepath.Join(dir, "config.toml")
	ok, err := hasKimiStopHookFor(configPath, a.hookSubcmd())
	if err != nil {
		return agent.CheckResult{ConfigPath: configPath, Detail: err.Error()}
	}
	if !ok {
		return agent.CheckResult{ConfigPath: configPath, Detail: "Stop hook not registered"}
	}
	return agent.CheckResult{Installed: true, ConfigPath: configPath, Detail: "Stop hook registered"}
}

// ParseHookStdin decodes Kimi Code CLI / Kimi Desktop hook stdin JSON payload
// (supports both v1 snake_case and v2 camelCase fields).
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse %s hook stdin: %w", a.Name(), err)
	}
	sessionID := firstNonEmpty(asString(raw["session_id"]), asString(raw["sessionId"]))
	turnID := firstNonEmpty(asIDString(raw["turn_id"]), asIDString(raw["turnId"]))
	tp := firstNonEmpty(
		asString(raw["transcript_path"]),
		asString(raw["transcriptPath"]),
		asString(raw["wire_path"]),
		asString(raw["wirePath"]),
	)
	cwd := asString(raw["cwd"])
	evName := firstNonEmpty(
		asString(raw["hook_event_name"]),
		asString(raw["hookEventName"]),
		asString(raw["event"]),
	)
	return agent.HookEvent{
		SessionID:      sessionID,
		TurnID:         turnID,
		TranscriptPath: tp,
		CWD:            cwd,
		EventName:      evName,
	}, nil
}

// ResolveTranscript locates the Kimi wire.jsonl file from the hook event or under <kimiDir>/sessions.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}
	dir, err := a.kimiDir(agent.InstallOptions{})
	if err != nil {
		return "", err
	}
	sessionsRoot := filepath.Join(dir, "sessions")
	if ev.SessionID != "" {
		if found := findWireFileForSession(sessionsRoot, ev.SessionID); found != "" {
			return found, nil
		}
	}
	if latest := findLatestWireFile(sessionsRoot, a.SkipInternalSessions); latest != "" {
		return latest, nil
	}
	return "", fmt.Errorf("%s wire.jsonl not found under %s", a.Name(), sessionsRoot)
}

func findWireFileForSession(sessionsRoot, sessionID string) string {
	var best string
	var bestMod time.Time
	_ = filepath.WalkDir(sessionsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Name() != "wire.jsonl" {
			return nil
		}
		norm := filepath.ToSlash(path)
		if !strings.Contains(norm, "/"+sessionID+"/") {
			return nil
		}
		// Prefer main agent wire.jsonl over subagent wire.jsonl.
		if strings.HasSuffix(norm, "/agents/main/wire.jsonl") {
			best = path
			return filepath.SkipAll
		}
		if info, statErr := d.Info(); statErr == nil && info.ModTime().After(bestMod) {
			bestMod = info.ModTime()
			best = path
		}
		return nil
	})
	return best
}

func findLatestWireFile(sessionsRoot string, skipInternal bool) string {
	var best string
	var bestMod time.Time
	_ = filepath.WalkDir(sessionsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Name() != "wire.jsonl" {
			return nil
		}
		norm := filepath.ToSlash(path)
		if !strings.HasSuffix(norm, "/agents/main/wire.jsonl") {
			return nil
		}
		if skipInternal && isInternalSessionPath(norm) {
			return nil
		}
		if info, statErr := d.Info(); statErr == nil && info.ModTime().After(bestMod) {
			bestMod = info.ModTime()
			best = path
		}
		return nil
	})
	return best
}

func isInternalSessionPath(normPath string) bool {
	return strings.Contains(normPath, "/ctitle-")
}

// ParseTranscript parses a Kimi wire.jsonl file into normalized IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	return res.Turns, err
}

// ParseTranscriptWithOptions parses a Kimi wire.jsonl file with hook/sync options.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("open kimi transcript %s: %w", path, err)
	}
	defer f.Close()

	meta := loadSessionStateMeta(path)
	sessionID := meta.SessionID
	if sessionID == "" {
		sessionID = inferSessionIDFromPath(path)
	}
	if a.SkipInternalSessions && (meta.SessionKind == "conversation-title" || strings.HasPrefix(sessionID, "ctitle-")) {
		return agent.ParseResult{}, nil
	}
	cwd := meta.CWD
	defaultModel := meta.Model
	agentName := a.Name()

	type activeTurn struct {
		turn          ir.Turn
		rawTurnID     string
		currentStep   *ir.LLMCall
		stepText      strings.Builder
		stepReasoning strings.Builder
		stepToolCalls []ir.MessageToolCall
		toolIndex     map[string]int // tool_call_id -> index in turn.ToolCalls
		finalized     bool
	}

	var (
		res             agent.ParseResult
		turns           []*activeTurn
		cur             *activeTurn
		history         []ir.Message
		turnCount       int
		systemPrompt    string
		reasoningEffort string
		currentTools    []ir.ToolDefinition
	)

	flushStep := func(t *activeTurn, endTime time.Time) {
		if t == nil || t.currentStep == nil {
			return
		}
		step := t.currentStep
		if step.EndTime.IsZero() && !endTime.IsZero() {
			step.EndTime = endTime
		}
		if step.EndTime.IsZero() {
			step.EndTime = step.StartTime
		}
		text := strings.TrimSpace(t.stepText.String())
		reasoning := strings.TrimSpace(t.stepReasoning.String())
		step.Reasoning = reasoning
		if text != "" || reasoning != "" || len(t.stepToolCalls) > 0 {
			outMsg := ir.Message{
				Role:      "assistant",
				Content:   text,
				Reasoning: reasoning,
				ToolCalls: append([]ir.MessageToolCall(nil), t.stepToolCalls...),
			}
			step.Output = []ir.Message{outMsg}
			history = append(history, outMsg)
			if text != "" {
				t.turn.FinalOutput = text
			}
		}
		if step.FinishReason == "" {
			if len(t.stepToolCalls) > 0 {
				step.FinishReason = "tool_calls"
			} else if text != "" {
				step.FinishReason = "stop"
			}
		}
		t.turn.LLMCalls = append(t.turn.LLMCalls, *step)
		t.currentStep = nil
		t.stepText.Reset()
		t.stepReasoning.Reset()
		t.stepToolCalls = nil
	}

	ensureStep := func(t *activeTurn, ts time.Time, model string) {
		if t.currentStep != nil {
			if model != "" && t.currentStep.Model == "" {
				t.currentStep.Model = model
				t.currentStep.Provider = inferProvider(model)
			}
			return
		}
		m := model
		if m == "" {
			m = defaultModel
		}
		stepID := fmt.Sprintf("%s-step-%d", t.turn.TurnID, len(t.turn.LLMCalls)+1)
		t.currentStep = &ir.LLMCall{
			ID:              stepID,
			Provider:        inferProvider(m),
			Model:           m,
			StartTime:       ts,
			Input:           append([]ir.Message(nil), history...),
			ToolDefinitions: cloneToolDefinitions(currentTools),
		}
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		evType, payload, ts, ok := parseWireLine([]byte(line))
		if !ok {
			res.Warnings++
			continue
		}
		if evType == "" {
			continue
		}

		switch evType {
		case "TurnBegin":
			if cur != nil {
				flushStep(cur, ts)
				if cur.turn.EndTime.IsZero() {
					cur.turn.EndTime = ts
				}
				cur.finalized = true
			}
			turnCount++
			userText := extractUserInput(payload)
			turnID := firstNonEmpty(
				jsonStringField(payload, "turn_id"),
				fmt.Sprintf("%s-turn-%d", sessionID, turnCount),
			)
			if m := jsonStringField(payload, "model"); m != "" {
				defaultModel = m
			}
			t := &activeTurn{
				turn: ir.Turn{
					AgentName:      agentName,
					SessionID:      sessionID,
					TurnID:         turnID,
					Name:           fmt.Sprintf("%s.turn #%d", agentName, turnCount),
					CWD:            cwd,
					StartTime:      ts,
					UserInput:      userText,
					LastSourceLine: lineNo,
				},
				rawTurnID: turnID,
				toolIndex: make(map[string]int),
			}
			if userText != "" {
				history = append(history, ir.Message{Role: "user", Content: userText})
			}
			turns = append(turns, t)
			cur = t

		case "StepBegin":
			if cur == nil {
				continue
			}
			flushStep(cur, ts)
			cur.turn.LastSourceLine = lineNo
			model := firstNonEmpty(jsonStringField(payload, "model"), defaultModel)
			if model != "" {
				defaultModel = model
			}
			ensureStep(cur, ts, model)

		case "ContentPart":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = lineNo
			ensureStep(cur, ts, defaultModel)
			partType := strings.ToLower(jsonStringField(payload, "type"))
			switch partType {
			case "think", "thinking", "reasoning":
				txt := firstNonEmpty(jsonStringField(payload, "think"), jsonStringField(payload, "thinking"), jsonStringField(payload, "text"))
				if txt != "" {
					cur.stepReasoning.WriteString(txt)
				}
			default:
				txt := firstNonEmpty(jsonStringField(payload, "text"), jsonStringField(payload, "content"))
				if txt != "" {
					cur.stepText.WriteString(txt)
				}
			}
			if !ts.IsZero() {
				cur.currentStep.EndTime = ts
			}

		case "ToolCall":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = lineNo
			ensureStep(cur, ts, defaultModel)
			callID, name, args := extractToolCall(payload)
			if name == "" {
				continue
			}
			if callID == "" {
				callID = fmt.Sprintf("call-%d-%d", turnCount, len(cur.turn.ToolCalls)+1)
			}
			cur.stepToolCalls = append(cur.stepToolCalls, ir.MessageToolCall{
				ID:        callID,
				Name:      name,
				Arguments: args,
			})
			idx := len(cur.turn.ToolCalls)
			cur.turn.ToolCalls = append(cur.turn.ToolCalls, ir.ToolCall{
				CallID:    callID,
				Name:      name,
				Arguments: args,
				StartTime: ts,
			})
			cur.toolIndex[callID] = idx
			if !ts.IsZero() {
				cur.currentStep.EndTime = ts
			}

		case "ToolResult":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = lineNo
			// Tool results arrive after the assistant step emitted tool calls.
			flushStep(cur, ts)
			callID, output, isErr, errMsg := extractToolResult(payload)
			if idx, found := cur.toolIndex[callID]; found {
				cur.turn.ToolCalls[idx].Result = output
				cur.turn.ToolCalls[idx].IsError = isErr
				cur.turn.ToolCalls[idx].ErrorMessage = errMsg
				cur.turn.ToolCalls[idx].EndTime = ts
			} else if callID != "" {
				cur.turn.ToolCalls = append(cur.turn.ToolCalls, ir.ToolCall{
					CallID:       callID,
					Name:         firstNonEmpty(jsonStringField(payload, "tool_name"), jsonStringField(payload, "name"), "tool"),
					Result:       output,
					IsError:      isErr,
					ErrorMessage: errMsg,
					StartTime:    ts,
					EndTime:      ts,
				})
			}
			history = append(history, ir.Message{
				Role:       "tool",
				ToolCallID: callID,
				Content:    output,
			})

		case "StatusUpdate":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = lineNo
			if usage, hasUsage := extractTokenUsage(payload); hasUsage {
				if cur.currentStep != nil {
					cur.currentStep.Usage = mergeUsage(cur.currentStep.Usage, usage)
				} else if len(cur.turn.LLMCalls) > 0 {
					last := &cur.turn.LLMCalls[len(cur.turn.LLMCalls)-1]
					last.Usage = mergeUsage(last.Usage, usage)
				}
			}

		case "StepInterrupted":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = lineNo
			flushStep(cur, ts)
			cur.turn.Aborted = true
			cur.turn.StatusMessage = firstNonEmpty(jsonStringField(payload, "reason"), "interrupted")
			cur.turn.EndTime = ts
			cur.finalized = true

		case "TurnEnd":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = lineNo
			flushStep(cur, ts)
			if !ts.IsZero() {
				cur.turn.EndTime = ts
			}
			cur.finalized = true

		// --- Kimi wire protocol v1.5 (kimi-code-v2 / Kimi Desktop) ---

		case "profile.bind":
			if m := firstNonEmpty(jsonStringField(payload, "modelAlias"), jsonStringField(payload, "model")); m != "" {
				defaultModel = m
			}
			if sp := strings.TrimSpace(jsonStringField(payload, "systemPrompt")); sp != "" {
				systemPrompt = sp
				if cur != nil {
					cur.turn.SystemPrompt = sp
				}
			}
			if effort := strings.TrimSpace(jsonStringField(payload, "thinkingEffort")); effort != "" {
				reasoningEffort = effort
				if cur != nil {
					cur.turn.ReasoningEffort = effort
				}
			}

		case "llm.tools_snapshot":
			if defs := extractToolDefinitions(payload["tools"]); len(defs) > 0 {
				currentTools = defs
				if cur != nil {
					cur.turn.ToolDefinitions = cloneToolDefinitions(defs)
					if cur.currentStep != nil {
						cur.currentStep.ToolDefinitions = cloneToolDefinitions(defs)
					}
				}
			}

		case "turn.prompt":
			if cur != nil {
				flushStep(cur, ts)
				if cur.turn.EndTime.IsZero() {
					cur.turn.EndTime = ts
				}
				cur.finalized = true
			}
			turnCount++
			userText := cleanKimiUserText(extractUserInput(payload))
			rawTurnID := asIDString(payload["turnId"])
			turnID := firstNonEmpty(
				func() string {
					if rawTurnID != "" {
						return fmt.Sprintf("%s-turn-%s", sessionID, rawTurnID)
					}
					return ""
				}(),
				jsonStringField(payload, "promptId"),
				fmt.Sprintf("%s-turn-%d", sessionID, turnCount),
			)
			t := &activeTurn{
				turn: ir.Turn{
					AgentName:       agentName,
					SessionID:       sessionID,
					TurnID:          turnID,
					Name:            fmt.Sprintf("%s.turn #%d", agentName, turnCount),
					CWD:             cwd,
					StartTime:       ts,
					UserInput:       userText,
					SystemPrompt:    systemPrompt,
					ReasoningEffort: reasoningEffort,
					ToolDefinitions: cloneToolDefinitions(currentTools),
					LastSourceLine:  lineNo,
				},
				rawTurnID: rawTurnID,
				toolIndex: make(map[string]int),
			}
			if userText != "" {
				history = append(history, ir.Message{Role: "user", Content: userText})
			}
			turns = append(turns, t)
			cur = t

		case "usage.record":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = lineNo
			if m := jsonStringField(payload, "model"); m != "" {
				defaultModel = m
				if cur.currentStep != nil && cur.currentStep.Model == "" {
					cur.currentStep.Model = m
					cur.currentStep.Provider = inferProvider(m)
				}
			}
			if usage, hasUsage := extractTokenUsage(payload); hasUsage {
				if cur.currentStep != nil {
					cur.currentStep.Usage = mergeUsage(cur.currentStep.Usage, usage)
				} else if len(cur.turn.LLMCalls) > 0 {
					last := &cur.turn.LLMCalls[len(cur.turn.LLMCalls)-1]
					last.Usage = mergeUsage(last.Usage, usage)
				}
			}

		case "context.append_loop_event":
			if cur == nil {
				continue
			}
			loopEv, ok := payload["event"].(map[string]any)
			if !ok {
				continue
			}
			cur.turn.LastSourceLine = lineNo
			switch asString(loopEv["type"]) {
			case "step.begin":
				flushStep(cur, ts)
				model := firstNonEmpty(jsonStringField(loopEv, "model"), defaultModel)
				if model != "" {
					defaultModel = model
				}
				ensureStep(cur, ts, model)

			case "content.part":
				ensureStep(cur, ts, defaultModel)
				part, _ := loopEv["part"].(map[string]any)
				if part == nil {
					part = loopEv
				}
				partType := strings.ToLower(jsonStringField(part, "type"))
				switch partType {
				case "think", "thinking", "reasoning":
					txt := firstNonEmpty(jsonStringField(part, "think"), jsonStringField(part, "thinking"), jsonStringField(part, "text"))
					if txt != "" {
						cur.stepReasoning.WriteString(txt)
					}
				default:
					txt := firstNonEmpty(jsonStringField(part, "text"), jsonStringField(part, "content"))
					if txt != "" {
						cur.stepText.WriteString(txt)
					}
				}
				if !ts.IsZero() {
					cur.currentStep.EndTime = ts
				}

			case "tool.call":
				ensureStep(cur, ts, defaultModel)
				callID, name, args := extractV2ToolCall(loopEv)
				if name == "" {
					continue
				}
				if callID == "" {
					callID = fmt.Sprintf("call-%d-%d", turnCount, len(cur.turn.ToolCalls)+1)
				}
				cur.stepToolCalls = append(cur.stepToolCalls, ir.MessageToolCall{
					ID:        callID,
					Name:      name,
					Arguments: args,
				})
				idx := len(cur.turn.ToolCalls)
				cur.turn.ToolCalls = append(cur.turn.ToolCalls, ir.ToolCall{
					CallID:    callID,
					Name:      name,
					Arguments: args,
					StartTime: ts,
				})
				cur.toolIndex[callID] = idx
				if !ts.IsZero() {
					cur.currentStep.EndTime = ts
				}

			case "tool.result":
				flushStep(cur, ts)
				callID, output, isErr, errMsg, durMs := extractV2ToolResult(loopEv)
				if idx, found := cur.toolIndex[callID]; found {
					tc := &cur.turn.ToolCalls[idx]
					tc.Result = output
					tc.IsError = isErr
					tc.ErrorMessage = errMsg
					tc.EndTime = ts
					if durMs > 0 && !ts.IsZero() && (tc.StartTime.IsZero() || tc.StartTime.After(ts)) {
						tc.StartTime = ts.Add(-time.Duration(durMs) * time.Millisecond)
					}
				} else if callID != "" {
					startTime := ts
					if durMs > 0 && !ts.IsZero() {
						startTime = ts.Add(-time.Duration(durMs) * time.Millisecond)
					}
					cur.turn.ToolCalls = append(cur.turn.ToolCalls, ir.ToolCall{
						CallID:       callID,
						Name:         firstNonEmpty(jsonStringField(loopEv, "toolName"), jsonStringField(loopEv, "name"), "tool"),
						Result:       output,
						IsError:      isErr,
						ErrorMessage: errMsg,
						StartTime:    startTime,
						EndTime:      ts,
					})
				}
				history = append(history, ir.Message{
					Role:       "tool",
					ToolCallID: callID,
					Content:    output,
				})

			case "step.end":
				model := jsonStringField(loopEv, "model")
				if model != "" {
					defaultModel = model
				}
				finishReason := firstNonEmpty(
					jsonStringField(loopEv, "rawFinishReason"),
					jsonStringField(loopEv, "providerFinishReason"),
					jsonStringField(loopEv, "finishReason"),
				)
				usage, hasUsage := extractTokenUsage(loopEv)

				var target *ir.LLMCall
				if cur.currentStep != nil {
					target = cur.currentStep
				} else if len(cur.turn.LLMCalls) > 0 {
					target = &cur.turn.LLMCalls[len(cur.turn.LLMCalls)-1]
				}
				if target != nil {
					if model != "" {
						target.Model = model
						target.Provider = inferProvider(model)
					}
					if finishReason != "" {
						target.FinishReason = finishReason
					}
					if hasUsage {
						target.Usage = mergeUsage(target.Usage, usage)
					}
				}
				if cur.currentStep != nil {
					flushStep(cur, ts)
				}
			}

		case "turn.ended":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = lineNo
			if rm, ok := payload["replyModel"].(map[string]any); ok {
				if m := asString(rm["model"]); m != "" {
					defaultModel = m
					for i := range cur.turn.LLMCalls {
						if cur.turn.LLMCalls[i].Model == "" {
							cur.turn.LLMCalls[i].Model = m
							cur.turn.LLMCalls[i].Provider = inferProvider(m)
						}
					}
				}
			}
			reason := jsonStringField(payload, "reason")
			if reason == "interrupted" || reason == "cancelled" || reason == "aborted" {
				cur.turn.Aborted = true
				cur.turn.StatusMessage = reason
			}
			flushStep(cur, ts)
			if !ts.IsZero() {
				cur.turn.EndTime = ts
			}
			cur.finalized = true

		case "prompt.completed":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = lineNo
			if !cur.finalized {
				flushStep(cur, ts)
				if !ts.IsZero() {
					cur.turn.EndTime = ts
				}
				cur.finalized = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return res, fmt.Errorf("scan %s transcript: %w", agentName, err)
	}

	if cur != nil && cur.currentStep != nil {
		flushStep(cur, cur.turn.EndTime)
	}

	for _, t := range turns {
		if t.turn.EndTime.IsZero() {
			t.turn.EndTime = lastTurnTimestamp(t.turn)
		}
		if t.turn.StartTime.IsZero() {
			t.turn.StartTime = t.turn.EndTime
		}
		stoppedMatch := opts.StoppedTurnID != "" && (opts.StoppedTurnID == t.turn.TurnID || (t.rawTurnID != "" && opts.StoppedTurnID == t.rawTurnID))
		if !t.finalized && !opts.IncludeUnfinalized && !stoppedMatch {
			res.SkippedUnfinalized++
			continue
		}
		res.Turns = append(res.Turns, t.turn)
	}
	return res, nil
}

type sessionStateMeta struct {
	SessionID   string
	CWD         string
	Model       string
	SessionKind string
}

func loadSessionStateMeta(wirePath string) sessionStateMeta {
	// Expected layout: <sessions>/<workDirKey>/<sessionId>/agents/main/wire.jsonl
	// state.json sits at <sessions>/<workDirKey>/<sessionId>/state.json
	candidates := []string{
		filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(wirePath))), "state.json"),
		filepath.Join(filepath.Dir(wirePath), "state.json"),
	}
	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var raw struct {
			SessionID string `json:"session_id"`
			ID        string `json:"id"`
			CWD       string `json:"cwd"`
			WorkDir   string `json:"work_dir"`
			Model     string `json:"model"`
			Custom    struct {
				SessionKind string `json:"sessionKind"`
			} `json:"custom"`
		}
		if json.Unmarshal(data, &raw) == nil {
			return sessionStateMeta{
				SessionID:   firstNonEmpty(raw.SessionID, raw.ID),
				CWD:         firstNonEmpty(raw.CWD, raw.WorkDir),
				Model:       raw.Model,
				SessionKind: raw.Custom.SessionKind,
			}
		}
	}
	return sessionStateMeta{}
}

func inferSessionIDFromPath(wirePath string) string {
	norm := filepath.ToSlash(wirePath)
	parts := strings.Split(norm, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == "agents" && i > 0 {
			return parts[i-1]
		}
	}
	base := strings.TrimSuffix(filepath.Base(wirePath), filepath.Ext(wirePath))
	if base != "" && base != "wire" {
		return base
	}
	return filepath.Base(filepath.Dir(wirePath))
}

func parseWireLine(data []byte) (string, map[string]any, time.Time, bool) {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", nil, time.Time{}, false
	}
	ts := parseTimestamp(raw["timestamp"])
	if ts.IsZero() {
		ts = parseTimestamp(raw["time"])
	}
	// Format 1: {"timestamp": 1700000000.123, "message": {"type": "TurnBegin", "payload": {...}}}
	if msg, ok := raw["message"].(map[string]any); ok {
		evType := asString(msg["type"])
		payload, _ := msg["payload"].(map[string]any)
		if payload == nil {
			payload = msg
		}
		if ts.IsZero() {
			ts = parseTimestamp(msg["timestamp"])
		}
		return evType, payload, ts, true
	}
	// Format 2: JSON-RPC notification {"method": "event", "params": {"type": "...", "payload": {...}}}
	if params, ok := raw["params"].(map[string]any); ok {
		evType := asString(params["type"])
		payload, _ := params["payload"].(map[string]any)
		if payload == nil {
			payload = params
		}
		if ts.IsZero() {
			ts = parseTimestamp(params["timestamp"])
		}
		return evType, payload, ts, true
	}
	// Format 3: flat {"type": "TurnBegin", "payload": {...}}
	evType := asString(raw["type"])
	payload, _ := raw["payload"].(map[string]any)
	if payload == nil {
		payload = raw
	}
	return evType, payload, ts, true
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
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return parseTimestamp(f)
		}
	}
	return time.Time{}
}

func extractUserInput(payload map[string]any) string {
	if s := jsonStringField(payload, "user_input"); s != "" {
		return s
	}
	if s := jsonStringField(payload, "text"); s != "" {
		return s
	}
	if s := jsonStringField(payload, "input"); s != "" {
		return s
	}
	// Handle array of content parts in user_input (v1) or input (v1.5).
	for _, key := range []string{"user_input", "input"} {
		if parts, ok := payload[key].([]any); ok {
			var sb strings.Builder
			for _, p := range parts {
				if m, ok := p.(map[string]any); ok {
					if t := firstNonEmpty(asString(m["text"]), asString(m["content"])); t != "" {
						if sb.Len() > 0 {
							sb.WriteString("\n")
						}
						sb.WriteString(t)
					}
				} else if s, ok := p.(string); ok {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(s)
				}
			}
			if res := strings.TrimSpace(sb.String()); res != "" {
				return res
			}
		}
	}
	return ""
}

func cleanKimiUserText(text string) string {
	cleaned := strings.TrimSpace(kimiMetaTagRe.ReplaceAllString(text, ""))
	if cleaned != "" {
		return cleaned
	}
	return strings.TrimSpace(text)
}

func extractToolDefinitions(v any) []ir.ToolDefinition {
	items, ok := v.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	defs := make([]ir.ToolDefinition, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name := strings.TrimSpace(asString(m["name"]))
		if name == "" {
			continue
		}
		defs = append(defs, ir.ToolDefinition{
			Name:        name,
			Description: asString(m["description"]),
			Parameters:  m["parameters"],
		})
	}
	if len(defs) == 0 {
		return nil
	}
	return defs
}

func cloneToolDefinitions(defs []ir.ToolDefinition) []ir.ToolDefinition {
	if len(defs) == 0 {
		return nil
	}
	out := make([]ir.ToolDefinition, len(defs))
	copy(out, defs)
	return out
}

func extractV2ToolCall(ev map[string]any) (callID, name, args string) {
	callID = firstNonEmpty(jsonStringField(ev, "toolCallId"), jsonStringField(ev, "id"), jsonStringField(ev, "tool_call_id"))
	name = firstNonEmpty(jsonStringField(ev, "name"), jsonStringField(ev, "toolName"))
	args = jsonStringField(ev, "argsRaw")
	if args == "" {
		if v, ok := ev["args"]; ok {
			args = stringifyJSONValue(v)
		} else if v, ok := ev["arguments"]; ok {
			args = stringifyJSONValue(v)
		}
	}
	return callID, name, args
}

func extractV2ToolResult(ev map[string]any) (callID, output string, isErr bool, errMsg string, durationMs int64) {
	callID = firstNonEmpty(jsonStringField(ev, "toolCallId"), jsonStringField(ev, "id"), jsonStringField(ev, "tool_call_id"))
	if resObj, ok := ev["result"].(map[string]any); ok {
		if b, ok := resObj["isError"].(bool); ok {
			isErr = b
		} else if b, ok := resObj["is_error"].(bool); ok {
			isErr = b
		}
		durationMs = asInt64(resObj["durationMs"])
		output = extractReturnOutput(resObj["output"])
		if output == "" {
			output = firstNonEmpty(asString(resObj["message"]), asString(resObj["error"]))
		}
		if isErr {
			errMsg = firstNonEmpty(asString(resObj["error"]), asString(resObj["message"]), output)
		}
		return callID, output, isErr, errMsg, durationMs
	}
	if b, ok := ev["isError"].(bool); ok {
		isErr = b
	}
	output = extractReturnOutput(ev["output"])
	if output == "" {
		output = firstNonEmpty(jsonStringField(ev, "content"), jsonStringField(ev, "error"))
	}
	if isErr {
		errMsg = firstNonEmpty(jsonStringField(ev, "error"), output)
	}
	return callID, output, isErr, errMsg, asInt64(ev["durationMs"])
}

func extractToolCall(payload map[string]any) (callID, name, args string) {
	callID = firstNonEmpty(jsonStringField(payload, "id"), jsonStringField(payload, "tool_call_id"))
	if fn, ok := payload["function"].(map[string]any); ok {
		name = asString(fn["name"])
		args = stringifyJSONValue(fn["arguments"])
	}
	if name == "" {
		name = firstNonEmpty(jsonStringField(payload, "name"), jsonStringField(payload, "tool_name"))
	}
	if args == "" {
		if v, ok := payload["arguments"]; ok {
			args = stringifyJSONValue(v)
		} else if v, ok := payload["input"]; ok {
			args = stringifyJSONValue(v)
		}
	}
	return callID, name, args
}

func extractToolResult(payload map[string]any) (callID, output string, isErr bool, errMsg string) {
	callID = firstNonEmpty(jsonStringField(payload, "tool_call_id"), jsonStringField(payload, "id"))
	if rv, ok := payload["return_value"].(map[string]any); ok {
		isErr, _ = rv["is_error"].(bool)
		output = extractReturnOutput(rv["output"])
		if output == "" {
			output = asString(rv["message"])
		}
		if isErr {
			errMsg = firstNonEmpty(asString(rv["message"]), output)
		}
		return callID, output, isErr, errMsg
	}
	isErr, _ = payload["is_error"].(bool)
	output = extractReturnOutput(payload["output"])
	if output == "" {
		output = firstNonEmpty(jsonStringField(payload, "content"), jsonStringField(payload, "result"))
	}
	if isErr {
		errMsg = firstNonEmpty(jsonStringField(payload, "error"), output)
	}
	return callID, output, isErr, errMsg
}

func extractReturnOutput(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case []any:
		var sb strings.Builder
		for _, item := range val {
			if m, ok := item.(map[string]any); ok {
				if t := firstNonEmpty(asString(m["text"]), asString(m["content"])); t != "" {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(t)
				}
			} else if s, ok := item.(string); ok {
				if sb.Len() > 0 {
					sb.WriteString("\n")
				}
				sb.WriteString(s)
			}
		}
		return sb.String()
	case map[string]any:
		return stringifyJSONValue(val)
	}
	return ""
}

func extractTokenUsage(payload map[string]any) (ir.TokenUsage, bool) {
	raw, ok := payload["token_usage"].(map[string]any)
	if !ok {
		raw, ok = payload["usage"].(map[string]any)
	}
	if !ok || len(raw) == 0 {
		return ir.TokenUsage{}, false
	}

	inputOther := firstPositive(asInt64(raw["input_other"]), asInt64(raw["inputOther"]))
	cacheRead := firstPositive(asInt64(raw["input_cache_read"]), asInt64(raw["inputCacheRead"]), asInt64(raw["cache_read_input_tokens"]), asInt64(raw["cached_tokens"]))
	cacheWrite := firstPositive(asInt64(raw["input_cache_creation"]), asInt64(raw["inputCacheCreation"]), asInt64(raw["cache_creation_input_tokens"]), asInt64(raw["cache_write_input_tokens"]))
	output := firstPositive(asInt64(raw["output"]), asInt64(raw["output_tokens"]), asInt64(raw["completion_tokens"]))
	reasoning := firstPositive(asInt64(raw["reasoning"]), asInt64(raw["reasoning_tokens"]))

	input := firstPositive(asInt64(raw["input_tokens"]), asInt64(raw["prompt_tokens"]))
	if input == 0 && (inputOther > 0 || cacheRead > 0 || cacheWrite > 0) {
		// Kimi wire protocol reports input_other (uncached), input_cache_read, and input_cache_creation separately.
		input = inputOther + cacheRead + cacheWrite
	} else if input > 0 && inputOther == 0 && cacheRead+cacheWrite > 0 && input < cacheRead+cacheWrite {
		input += cacheRead + cacheWrite
	}
	if output > 0 && reasoning > 0 && output < reasoning {
		output += reasoning
	}
	total := firstPositive(asInt64(raw["total"]), asInt64(raw["total_tokens"]))
	if total == 0 {
		total = input + output
	}
	if input == 0 && output == 0 && total == 0 {
		return ir.TokenUsage{}, false
	}
	return ir.TokenUsage{
		Input:      input,
		Output:     output,
		Total:      total,
		CacheRead:  cacheRead,
		CacheWrite: cacheWrite,
		Reasoning:  reasoning,
	}, true
}

func mergeUsage(prev, next ir.TokenUsage) ir.TokenUsage {
	if next.Input == 0 && next.Output == 0 && next.Total == 0 {
		return prev
	}
	// StatusUpdate inside the same step may report cumulative or final usage for that step.
	if next.Input >= prev.Input && next.Output >= prev.Output {
		return next
	}
	return ir.TokenUsage{
		Input:      prev.Input + next.Input,
		Output:     prev.Output + next.Output,
		Total:      prev.Total + next.Total,
		CacheRead:  prev.CacheRead + next.CacheRead,
		CacheWrite: prev.CacheWrite + next.CacheWrite,
		Reasoning:  prev.Reasoning + next.Reasoning,
	}
}

func inferProvider(model string) string {
	lower := strings.ToLower(strings.TrimSpace(model))
	switch {
	case lower == "":
		return "moonshot"
	case strings.Contains(lower, "/"):
		return strings.SplitN(lower, "/", 2)[0]
	case strings.HasPrefix(lower, "kimi") || strings.HasPrefix(lower, "moonshot") || strings.HasPrefix(lower, "k2") || strings.HasPrefix(lower, "k3"):
		return "moonshot"
	case strings.HasPrefix(lower, "claude"):
		return "anthropic"
	case strings.HasPrefix(lower, "gpt") || strings.HasPrefix(lower, "o1") || strings.HasPrefix(lower, "o3"):
		return "openai"
	default:
		return "moonshot"
	}
}

func lastTurnTimestamp(t ir.Turn) time.Time {
	best := t.StartTime
	for _, c := range t.LLMCalls {
		if c.EndTime.After(best) {
			best = c.EndTime
		}
		if c.StartTime.After(best) {
			best = c.StartTime
		}
	}
	for _, tc := range t.ToolCalls {
		if tc.EndTime.After(best) {
			best = tc.EndTime
		}
		if tc.StartTime.After(best) {
			best = tc.StartTime
		}
	}
	return best
}

func stringifyJSONValue(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

func jsonStringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	return asString(m[key])
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asIDString(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case float64:
		return strconv.FormatInt(int64(val), 10)
	case int64:
		return strconv.FormatInt(val, 10)
	case int:
		return strconv.Itoa(val)
	case json.Number:
		return val.String()
	}
	return ""
}

func asInt64(v any) int64 {
	switch val := v.(type) {
	case float64:
		return int64(val)
	case int64:
		return val
	case int:
		return int64(val)
	case json.Number:
		n, _ := val.Int64()
		return n
	}
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstPositive(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

// --- Kimi config.toml [[hooks]] editing ---

type tomlBlock struct {
	isHooks bool
	lines   []string
	event   string
	command string
}

func parseTOMLBlocks(content string) (preamble []string, blocks []tomlBlock) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	// Remove trailing empty line caused by final newline so round-tripping stays clean.
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	var cur *tomlBlock
	for _, line := range lines {
		if m := tomlArrayTableHeaderRe.FindStringSubmatch(line); m != nil {
			if cur != nil {
				blocks = append(blocks, *cur)
			}
			tableName := strings.TrimSpace(m[1])
			cur = &tomlBlock{
				isHooks: tableName == "hooks",
				lines:   []string{line},
			}
			continue
		}
		if tomlTableHeaderRe.MatchString(line) {
			if cur != nil {
				blocks = append(blocks, *cur)
			}
			cur = &tomlBlock{
				isHooks: false,
				lines:   []string{line},
			}
			continue
		}
		if cur == nil {
			preamble = append(preamble, line)
			continue
		}
		cur.lines = append(cur.lines, line)
		if cur.isHooks {
			if kv := tomlKeyValueRe.FindStringSubmatch(line); kv != nil {
				k := strings.TrimSpace(kv[1])
				v := parseTOMLStringValue(kv[2])
				if k == "event" {
					cur.event = v
				} else if k == "command" {
					cur.command = v
				}
			}
		}
	}
	if cur != nil {
		blocks = append(blocks, *cur)
	}
	return preamble, blocks
}

func parseTOMLStringValue(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && s[0] == '"' {
		// Find closing unescaped quote.
		for i := 1; i < len(s); i++ {
			if s[i] == '\\' {
				i++
				continue
			}
			if s[i] == '"' {
				if unq, err := strconv.Unquote(s[:i+1]); err == nil {
					return unq
				}
				return s[1:i]
			}
		}
	}
	if len(s) >= 2 && s[0] == '\'' {
		if idx := strings.IndexByte(s[1:], '\''); idx >= 0 {
			return s[1 : 1+idx]
		}
	}
	if idx := strings.IndexByte(s, '#'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

func formatKimiHookBlock(cmd string) tomlBlock {
	return tomlBlock{
		isHooks: true,
		event:   "Stop",
		command: cmd,
		lines: []string{
			"[[hooks]]",
			`event = "Stop"`,
			"command = " + strconv.Quote(cmd),
			"timeout = 10",
		},
	}
}

func renderTOMLBlocks(preamble []string, blocks []tomlBlock) string {
	var parts []string
	trimmedPreamble := trimTrailingEmptyLines(preamble)
	if len(trimmedPreamble) > 0 {
		parts = append(parts, strings.Join(trimmedPreamble, "\n"))
	}
	for _, b := range blocks {
		trimmed := trimTrailingEmptyLines(b.lines)
		if len(trimmed) > 0 {
			parts = append(parts, strings.Join(trimmed, "\n"))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n\n") + "\n"
}

func trimTrailingEmptyLines(lines []string) []string {
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return lines[:end]
}

func isTracesliceKimiHookFor(b tomlBlock, subcmd string) bool {
	return b.isHooks && agent.MatchesHookCommand(b.command, subcmd)
}

func upsertKimiStopHook(configPath, cmd string) error {
	return upsertKimiStopHookFor(configPath, cmd, hookSubcommand)
}

func upsertKimiStopHookFor(configPath, cmd, subcmd string) error {
	var content string
	if data, err := os.ReadFile(configPath); err == nil {
		content = string(data)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", configPath, err)
	}

	preamble, blocks := parseTOMLBlocks(content)
	newBlock := formatKimiHookBlock(cmd)

	replaced := false
	out := make([]tomlBlock, 0, len(blocks)+1)
	for _, b := range blocks {
		if isTracesliceKimiHookFor(b, subcmd) {
			if !replaced {
				out = append(out, newBlock)
				replaced = true
			}
			continue
		}
		out = append(out, b)
	}
	if !replaced {
		out = append(out, newBlock)
	}

	rendered := renderTOMLBlocks(preamble, out)
	return writeFileAtomic(configPath, []byte(rendered), 0o644)
}

func removeKimiStopHook(configPath string) error {
	return removeKimiStopHookFor(configPath, hookSubcommand)
}

func removeKimiStopHookFor(configPath, subcmd string) error {
	data, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", configPath, err)
	}
	preamble, blocks := parseTOMLBlocks(string(data))
	out := make([]tomlBlock, 0, len(blocks))
	for _, b := range blocks {
		if isTracesliceKimiHookFor(b, subcmd) {
			continue
		}
		out = append(out, b)
	}
	rendered := renderTOMLBlocks(preamble, out)
	return writeFileAtomic(configPath, []byte(rendered), 0o644)
}

func hasKimiStopHook(configPath string) (bool, error) {
	return hasKimiStopHookFor(configPath, hookSubcommand)
}

func hasKimiStopHookFor(configPath, subcmd string) (bool, error) {
	data, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", configPath, err)
	}
	_, blocks := parseTOMLBlocks(string(data))
	for _, b := range blocks {
		if isTracesliceKimiHookFor(b, subcmd) && (b.event == "" || b.event == "Stop") {
			return true, nil
		}
	}
	return false, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".traceslice-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
