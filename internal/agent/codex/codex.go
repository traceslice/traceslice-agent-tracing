package codex

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName       = "codex"
	hookSubcommand  = "hook codex"
	maxHistoryChars = 128 * 1024
)

var (
	injectedContextTagRe = regexp.MustCompile(`</?(?:environment_context|user_instructions|skill|INSTRUCTIONS)\b`)
	agentsMDHeaderRe     = regexp.MustCompile(`(?m)^#\s*AGENTS\.md instructions for\b`)
	skillPromptFragRe    = regexp.MustCompile(`<skill>\s*<name>([^<\n]+)</name>`)
	skillDocRe           = regexp.MustCompile(`([A-Za-z0-9._@+-]+)/SKILL\.md\b`)
	skillScriptRe        = regexp.MustCompile(`\bskills/(?:\.[A-Za-z0-9._-]+/)?([A-Za-z0-9._@+-]+)/scripts/`)
	rolloutUUIDRe        = regexp.MustCompile(`([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`)
)

// Adapter implements agent.ContextualTranscriptAdapter for OpenAI Codex CLI.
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
	cmd := agent.FormatShellCommand(opts.BinaryPath, "hook", AgentName)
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

// ParseHookStdin decodes Codex's Stop hook stdin JSON payload, including turn_id when present.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	var raw struct {
		SessionID      string `json:"session_id"`
		ThreadID       string `json:"thread_id"`
		TurnID         string `json:"turn_id"`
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
		TurnID:         raw.TurnID,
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

// ParseTranscript parses a Codex rollout JSONL file and returns all turns (including unfinalized ones).
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		return nil, err
	}
	return res.Turns, nil
}

// ParseTranscriptWithOptions parses both legacy and modern Codex rollout JSONL files,
// handling object/string base_instructions, task_started/task_complete/turn_aborted turn boundaries,
// item_completed.UserMessage extraction, injected-context filtering, response_id/token_count step grouping,
// real span timing reconstruction, and diagnostic logging on malformed records.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("open codex rollout %s: %w", path, err)
	}
	defer f.Close()

	var (
		sessionID         string
		cliVersion        string
		cwd               string
		modelProvider     = "openai"
		baseInstructions  string
		parentThreadID    string
		isSubagentThread  bool
		currentModel      string
		reasoningEffort   string
		developerMessages []string
		injectedContext   []string
		toolDefinitions   []ir.ToolDefinition
		seenTaskLifecycle bool

		parsedTurns []*parsedTurn
		cur         *parsedTurn
		step        *modelStep
		toolByID    = map[string]*ir.ToolCall{}
		stepByResp  = map[string]*modelStep{}
		lastTS      time.Time
		lineNo      int
		warnings    int
	)

	warn := func(msg string, args ...any) {
		warnings++
		if opts.Logger != nil {
			opts.Logger.Warn(msg, args...)
		}
	}

	collectUnique := func(dst *[]string, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		for _, existing := range *dst {
			if existing == val {
				return
			}
		}
		*dst = append(*dst, val)
	}

	ensureTurn := func(ts time.Time) *parsedTurn {
		if cur == nil {
			cur = &parsedTurn{
				startTime:    ts,
				endTime:      ts,
				boundaryTime: ts,
				model:        currentModel,
				effort:       reasoningEffort,
				cwd:          cwd,
			}
		}
		return cur
	}

	closeStep := func(ts time.Time, usage *ir.TokenUsage, usageSource string) {
		if step == nil {
			return
		}
		if !ts.IsZero() && ts.After(step.endTime) {
			step.endTime = ts
		}
		if usage != nil && (!step.hasUsage || (usageSource == "token_usage_record" && step.usageSource != "token_usage_record")) {
			step.usage = *usage
			step.hasUsage = true
			step.usageSource = usageSource
		}
		cur.steps = append(cur.steps, step)
		if !step.endTime.IsZero() && step.endTime.After(cur.boundaryTime) {
			cur.boundaryTime = step.endTime
		}
		step = nil
	}

	ensureStep := func(ts time.Time, responseID string) *modelStep {
		t := ensureTurn(ts)
		if responseID != "" {
			if existing, ok := stepByResp[responseID]; ok {
				if !ts.IsZero() && ts.After(existing.endTime) {
					existing.endTime = ts
				}
				return existing
			}
			if step != nil && step.responseID != "" && step.responseID != responseID {
				closeStep(ts, nil, "")
			}
		}
		if step == nil {
			start := ts
			estimated := false
			if !t.boundaryTime.IsZero() && (start.IsZero() || t.boundaryTime.Before(start)) {
				start = t.boundaryTime
				estimated = true
			}
			step = &modelStep{
				responseID:      responseID,
				startTime:       start,
				endTime:         ts,
				timingEstimated: estimated,
				model:           t.model,
				toolDefs:        cloneToolDefinitions(toolDefinitions),
			}
			if responseID != "" {
				stepByResp[responseID] = step
			}
		} else {
			if responseID != "" && step.responseID == "" {
				step.responseID = responseID
				stepByResp[responseID] = step
			}
			if !ts.IsZero() && ts.After(step.endTime) {
				step.endTime = ts
			}
		}
		return step
	}

	finishTurn := func(ts time.Time, completed, aborted bool) {
		if cur == nil {
			return
		}
		closeStep(ts, nil, "")
		if !ts.IsZero() && ts.After(cur.endTime) {
			cur.endTime = ts
		}
		if cur.endTime.IsZero() {
			cur.endTime = cur.startTime
		}
		cur.completed = completed
		cur.aborted = aborted
		if cur.userInput == "" {
			cur.userInput = cur.userInputFallback
		}
		if cur.finalOutput == "" {
			for i := len(cur.steps) - 1; i >= 0; i-- {
				if strings.TrimSpace(cur.steps[i].text) != "" {
					cur.finalOutput = cur.steps[i].text
					break
				}
			}
		}
		isEmpty := cur.turnID == "" && cur.userInput == "" && cur.finalOutput == "" && len(cur.steps) == 0
		if !isEmpty {
			cur.devMsgCount = len(developerMessages)
			cur.injectedCount = len(injectedContext)
			cur.toolDefs = append([]ir.ToolDefinition(nil), toolDefinitions...)
			parsedTurns = append(parsedTurns, cur)
		}
		cur = nil
		step = nil
		toolByID = map[string]*ir.ToolCall{}
		stepByResp = map[string]*modelStep{}
	}

	// handleTokenUsageRecord attaches authoritative per-response token usage identified by response_id.
	// It binds to an existing step (open or already closed by a preceding token_count) without
	// creating duplicate LLM spans, and only opens a new step for an unseen response_id.
	handleTokenUsageRecord := func(ts time.Time, responseID, model string, raw *rawTokenUsage, line int) {
		if cur == nil {
			return
		}
		usage, ok := normalizeSingleUsage(raw)
		if !ok {
			return
		}
		if responseID != "" {
			if target, exists := stepByResp[responseID]; exists {
				if !target.hasUsage || target.usageSource != "token_usage_record" {
					target.usage = usage
					target.hasUsage = true
					target.usageSource = "token_usage_record"
				}
				if model != "" && target.model == "" {
					target.model = model
				}
				if step == target {
					closeStep(ts, nil, "")
				}
				cur.lastLine = line
				return
			}
		}
		if step != nil {
			if responseID != "" && step.responseID == "" {
				step.responseID = responseID
				stepByResp[responseID] = step
			}
			if model != "" && step.model == "" {
				step.model = model
			}
			closeStep(ts, &usage, "token_usage_record")
			cur.lastLine = line
			return
		}
		// If token_count closed the step slightly before token_usage_record arrived, upgrade it in place.
		if len(cur.steps) > 0 {
			last := cur.steps[len(cur.steps)-1]
			if last.responseID == "" && (!last.hasUsage || last.usageSource == "token_count") {
				if responseID != "" {
					last.responseID = responseID
					stepByResp[responseID] = last
				}
				if model != "" && last.model == "" {
					last.model = model
				}
				last.usage = usage
				last.hasUsage = true
				last.usageSource = "token_usage_record"
				cur.lastLine = line
				return
			}
		}
		// Unseen response_id with no preceding response_item: create a dedicated step for it.
		s := ensureStep(ts, responseID)
		if model != "" && s.model == "" {
			s.model = model
		}
		closeStep(ts, &usage, "token_usage_record")
		cur.lastLine = line
	}

	// handleTokenCount processes legacy/supplementary event_msg.token_count records.
	// It closes an open step or backfills a closed step lacking usage, and NEVER synthesizes
	// a new empty LLM step when the response was already recorded by token_usage_record.
	handleTokenCount := func(ts time.Time, responseID string, raw *rawTokenUsage, line int) {
		if cur == nil {
			return
		}
		usage, ok := normalizeSingleUsage(raw)
		if !ok {
			return
		}
		if responseID != "" {
			if target, exists := stepByResp[responseID]; exists {
				if !target.hasUsage {
					target.usage = usage
					target.hasUsage = true
					target.usageSource = "token_count"
				}
				if step == target {
					closeStep(ts, nil, "")
				}
				cur.lastLine = line
				return
			}
		}
		if step != nil {
			closeStep(ts, &usage, "token_count")
			cur.lastLine = line
			return
		}
		if len(cur.steps) > 0 && !cur.steps[len(cur.steps)-1].hasUsage {
			last := cur.steps[len(cur.steps)-1]
			last.usage = usage
			last.hasUsage = true
			last.usageSource = "token_count"
			cur.lastLine = line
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
			warn("codex rollout line unmarshal failed", "file", filepath.Base(path), "line", lineNo, "err", err)
			continue
		}
		ts := parseTimestamp(rec.Timestamp)
		if ts.IsZero() {
			ts = lastTS
		} else {
			lastTS = ts
		}

		switch rec.Type {
		case "session_meta":
			var meta sessionMetaPayload
			if err := json.Unmarshal(rec.Payload, &meta); err != nil {
				warn("codex session_meta unmarshal failed", "file", filepath.Base(path), "line", lineNo, "err", err)
				continue
			}
			if meta.ID != "" {
				sessionID = meta.ID
			} else if meta.SessionID != "" {
				sessionID = meta.SessionID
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
			if bi := extractBaseInstructions(meta.BaseInstructions); bi != "" {
				baseInstructions = bi
			}
			if meta.ParentThreadID != "" {
				parentThreadID = meta.ParentThreadID
				isSubagentThread = true
			}
			if meta.ThreadSource == "subagent" {
				isSubagentThread = true
			}

		case "turn_context":
			var tc turnContextPayload
			if err := json.Unmarshal(rec.Payload, &tc); err != nil {
				warn("codex turn_context unmarshal failed", "file", filepath.Base(path), "line", lineNo, "err", err)
				continue
			}
			t := ensureTurn(ts)
			if tc.Model != "" {
				currentModel = tc.Model
				t.model = tc.Model
			}
			if tc.CWD != "" {
				cwd = tc.CWD
				t.cwd = tc.CWD
			}
			eff := tc.Effort
			if eff == "" {
				eff = tc.ReasoningEffort
			}
			if eff != "" {
				reasoningEffort = eff
				t.effort = eff
			}
			if tc.TurnID != "" && t.turnID == "" {
				t.turnID = tc.TurnID
			}
			t.lastLine = lineNo

		case "token_usage_record":
			var tur tokenUsageRecordPayload
			if err := json.Unmarshal(rec.Payload, &tur); err != nil {
				warn("codex token_usage_record unmarshal failed", "file", filepath.Base(path), "line", lineNo, "err", err)
				continue
			}
			handleTokenUsageRecord(ts, tur.ResponseID, tur.Model, tur.effectiveUsage(), lineNo)

		case "event_msg":
			var ev eventMsgPayload
			if err := json.Unmarshal(rec.Payload, &ev); err != nil {
				warn("codex event_msg unmarshal failed", "file", filepath.Base(path), "line", lineNo, "err", err)
				continue
			}

			switch ev.Type {
			case "task_started":
				seenTaskLifecycle = true
				if cur != nil {
					finishTurn(ts, false, false)
				}
				cur = &parsedTurn{
					turnID:       ev.TurnID,
					startTime:    ts,
					endTime:      ts,
					boundaryTime: ts,
					model:        currentModel,
					effort:       reasoningEffort,
					cwd:          cwd,
					lastLine:     lineNo,
				}

			case "user_message":
				msg := strings.TrimSpace(ev.Message)
				if msg == "" {
					continue
				}
				// In legacy rollouts without task_started, a new user_message starts a new turn.
				if !seenTaskLifecycle && cur != nil && (cur.userInput != "" || len(cur.steps) > 0) {
					finishTurn(ts, true, false)
				}
				t := ensureTurn(ts)
				if t.userInput == "" {
					t.userInput = msg
				}
				if !ts.IsZero() && ts.After(t.boundaryTime) && len(t.steps) == 0 {
					t.boundaryTime = ts
				}
				t.lastLine = lineNo

			case "item_completed":
				if ev.Item == nil {
					continue
				}
				if ev.Item.Type == "UserMessage" {
					text := strings.TrimSpace(extractContentText(ev.Item.Content))
					if text != "" {
						if !seenTaskLifecycle && cur != nil && (cur.userInput != "" || len(cur.steps) > 0) {
							finishTurn(ts, true, false)
						}
						t := ensureTurn(ts)
						if ev.TurnID != "" && t.turnID == "" {
							t.turnID = ev.TurnID
						}
						// item_completed UserMessage is the canonical real user prompt.
						t.userInput = text
						if !ts.IsZero() && ts.After(t.boundaryTime) && len(t.steps) == 0 {
							t.boundaryTime = ts
						}
						t.lastLine = lineNo
					}
				}

			case "agent_message":
				if cur != nil && strings.TrimSpace(ev.Message) != "" {
					cur.finalOutput = ev.Message
					if !ts.IsZero() && ts.After(cur.endTime) {
						cur.endTime = ts
					}
					cur.lastLine = lineNo
				}

			case "token_usage_record":
				handleTokenUsageRecord(ts, ev.ResponseID, "", ev.singleUsage(), lineNo)

			case "token_count":
				handleTokenCount(ts, ev.ResponseID, ev.singleUsage(), lineNo)

			case "task_complete", "turn_complete":
				if cur != nil {
					if ev.TurnID != "" && cur.turnID == "" {
						cur.turnID = ev.TurnID
					}
					if strings.TrimSpace(ev.LastAgentMessage) != "" && cur.finalOutput == "" {
						cur.finalOutput = ev.LastAgentMessage
					}
					cur.lastLine = lineNo
					finishTurn(ts, true, false)
				}

			case "turn_aborted":
				if cur != nil {
					if ev.TurnID != "" && cur.turnID == "" {
						cur.turnID = ev.TurnID
					}
					cur.lastLine = lineNo
					finishTurn(ts, true, true)
				}

			default:
				if cur == nil {
					continue
				}
				if (ev.Type == "mcp_tool_call_begin" || ev.Type == "mcp_tool_call_end") && ev.CallID != "" {
					if tc, ok := toolByID[ev.CallID]; ok && ev.Invocation != nil && ev.Invocation.Server != "" && ev.Invocation.Tool != "" {
						tc.Name = ev.Invocation.Server + "." + ev.Invocation.Tool
					}
				}
				if ev.Type == "web_search_end" && ev.CallID != "" {
					tc, ok := toolByID[ev.CallID]
					if !ok {
						s := ensureStep(ts, "")
						tc = &ir.ToolCall{
							CallID:    ev.CallID,
							Name:      "web_search",
							StartTime: ts,
							EndTime:   ts,
						}
						s.toolCalls = append(s.toolCalls, tc)
						toolByID[tc.CallID] = tc
					}
					if tc.Arguments == "" {
						if len(ev.Action) > 0 && string(ev.Action) != "null" {
							tc.Arguments = strings.TrimSpace(string(ev.Action))
						} else if ev.Query != "" {
							b, _ := json.Marshal(map[string]string{"query": ev.Query})
							tc.Arguments = string(b)
						}
					}
				}
				if ev.CallID != "" && strings.HasSuffix(ev.Type, "_end") {
					if tc, ok := toolByID[ev.CallID]; ok {
						if !ts.IsZero() && ts.After(tc.EndTime) {
							tc.EndTime = ts
						}
						if ev.Status == "failed" || ev.Status == "declined" || (ev.ExitCode != nil && *ev.ExitCode != 0) || hasNonEmptyRaw(ev.Error) || hasNonEmptyRaw(ev.CodexErrorInfo) {
							tc.IsError = true
							tc.ErrorMessage = extractToolError(ev)
						}
						if tc.Result == "" {
							tc.Result = extractEventToolOutput(ev)
						}
						if !ts.IsZero() && ts.After(cur.boundaryTime) {
							cur.boundaryTime = ts
						}
					}
				}
			}

		case "response_item":
			var item responseItemPayload
			if err := json.Unmarshal(rec.Payload, &item); err != nil {
				warn("codex response_item unmarshal failed", "file", filepath.Base(path), "line", lineNo, "err", err)
				continue
			}
			t := ensureTurn(ts)

			switch item.Type {
			case "message":
				text := extractContentText(item.Content)
				switch item.Role {
				case "developer":
					collectUnique(&developerMessages, text)
				case "user":
					if text != "" {
						for _, sk := range extractPromptSkills(text) {
							collectUnique(&t.promptSkills, sk)
						}
						if isInjectedContext(text) {
							collectUnique(&injectedContext, text)
						} else if t.userInputFallback == "" {
							t.userInputFallback = text
						}
					}
				case "assistant":
					s := ensureStep(ts, item.ResponseID)
					if strings.TrimSpace(text) != "" {
						if s.text != "" {
							s.text += "\n" + text
						} else {
							s.text = text
						}
						t.finalOutput = s.text
					}
				}
				if !ts.IsZero() && ts.After(t.endTime) {
					t.endTime = ts
				}
				t.lastLine = lineNo

			case "reasoning":
				reasoning := extractReasoning(item.ContentRaw, item.Summary)
				if reasoning != "" {
					s := ensureStep(ts, item.ResponseID)
					if s.reasoning != "" {
						s.reasoning += "\n" + reasoning
					} else {
						s.reasoning = reasoning
					}
				}
				t.lastLine = lineNo

			case "function_call", "custom_tool_call":
				s := ensureStep(ts, item.ResponseID)
				args := item.Arguments
				if args == "" {
					args = item.Input
				}
				tc := &ir.ToolCall{
					CallID:    item.CallID,
					Name:      item.Name,
					SkillName: detectSkillFromToolCall(item.Name, args),
					Arguments: args,
					StartTime: ts,
					EndTime:   ts,
				}
				s.toolCalls = append(s.toolCalls, tc)
				if tc.CallID != "" {
					toolByID[tc.CallID] = tc
				}
				if !ts.IsZero() && ts.After(t.endTime) {
					t.endTime = ts
				}
				t.lastLine = lineNo

			case "local_shell_call":
				s := ensureStep(ts, item.ResponseID)
				callID := item.CallID
				if callID == "" {
					callID = item.ID
				}
				if callID == "" {
					callID = fmt.Sprintf("local_shell_%d", lineNo)
				}
				args := strings.TrimSpace(string(item.Action))
				if args == "null" {
					args = ""
				}
				tc := &ir.ToolCall{
					CallID:    callID,
					Name:      "local_shell",
					SkillName: detectSkillFromToolCall("local_shell", args),
					Arguments: args,
					StartTime: ts,
					EndTime:   ts,
				}
				s.toolCalls = append(s.toolCalls, tc)
				toolByID[callID] = tc
				t.lastLine = lineNo

			case "web_search_call":
				callID := item.ID
				if callID == "" {
					callID = item.CallID
				}
				if callID == "" {
					callID = fmt.Sprintf("web_search_%d", lineNo)
				}
				args := strings.TrimSpace(string(item.Action))
				if args == "null" {
					args = ""
				}
				if existing, ok := toolByID[callID]; ok {
					if existing.Arguments == "" {
						existing.Arguments = args
					}
					if !ts.IsZero() && ts.After(existing.EndTime) {
						existing.EndTime = ts
					}
				} else {
					s := ensureStep(ts, item.ResponseID)
					tc := &ir.ToolCall{
						CallID:    callID,
						Name:      "web_search",
						Arguments: args,
						StartTime: ts,
						EndTime:   ts,
					}
					s.toolCalls = append(s.toolCalls, tc)
					toolByID[callID] = tc
				}
				t.lastLine = lineNo

			case "function_call_output", "custom_tool_call_output":
				outText := rawOutputToString(item.Output)
				if tc, ok := toolByID[item.CallID]; ok {
					if tc.Result == "" {
						tc.Result = outText
					}
					if !ts.IsZero() && ts.After(tc.EndTime) {
						tc.EndTime = ts
					}
				}
				if !ts.IsZero() {
					if ts.After(t.endTime) {
						t.endTime = ts
					}
					if ts.After(t.boundaryTime) {
						t.boundaryTime = ts
					}
				}
				t.lastLine = lineNo

			case "additional_tools", "tool_search_output":
				toolDefinitions = mergeToolDefinitions(toolDefinitions, extractToolDefinitions(item.Tools))
				t.lastLine = lineNo
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return agent.ParseResult{}, fmt.Errorf("scan codex rollout %s: %w", path, err)
	}
	if cur != nil {
		finishTurn(lastTS, false, false)
	}

	// Fallback SessionID so distinct rollouts can never collide on empty/"unknown".
	if sessionID == "" {
		sessionID = fallbackSessionID(path)
	}

	var (
		out                []ir.Turn
		skippedUnfinalized int
		history            []ir.Message
	)

	for i, pt := range parsedTurns {
		turnNumber := i + 1
		superseded := i < len(parsedTurns)-1
		turnID := pt.turnID
		if turnID == "" {
			turnID = fmt.Sprintf("turn-%d", turnNumber)
		}

		finalized := opts.IncludeUnfinalized ||
			pt.completed ||
			superseded ||
			(opts.StoppedTurnID != "" && pt.turnID == opts.StoppedTurnID) ||
			(!seenTaskLifecycle && (pt.userInput != "" || pt.finalOutput != "" || len(pt.steps) > 0))

		if !finalized {
			skippedUnfinalized++
			continue
		}

		// Build multi-turn bounded LLM history & flatten step tool calls.
		var turnMsgs []ir.Message
		if pt.userInput != "" {
			turnMsgs = append(turnMsgs, ir.Message{Role: "user", Content: pt.userInput})
		}

		var llmCalls []ir.LLMCall
		var toolCalls []ir.ToolCall

		for stepIdx, st := range pt.steps {
			outMsg := ir.Message{
				Role:      "assistant",
				Content:   st.text,
				Reasoning: st.reasoning,
			}
			var stepToolMsgs []ir.Message
			var earliestToolStart time.Time

			for _, tc := range st.toolCalls {
				if !tc.StartTime.IsZero() && (earliestToolStart.IsZero() || tc.StartTime.Before(earliestToolStart)) {
					earliestToolStart = tc.StartTime
				}
				if tc.EndTime.IsZero() || tc.EndTime.Before(tc.StartTime) {
					if !st.endTime.Before(tc.StartTime) {
						tc.EndTime = st.endTime
					} else {
						tc.EndTime = tc.StartTime
					}
				}
				toolCalls = append(toolCalls, *tc)
				outMsg.ToolCalls = append(outMsg.ToolCalls, ir.MessageToolCall{
					ID:        tc.CallID,
					Name:      tc.Name,
					Arguments: tc.Arguments,
				})
				toolOut := tc.Result
				if toolOut == "" && tc.ErrorMessage != "" {
					toolOut = tc.ErrorMessage
				}
				stepToolMsgs = append(stepToolMsgs, ir.Message{
					Role:       "tool",
					ToolCallID: tc.CallID,
					Content:    toolOut,
				})
			}

			finishReason := "stop"
			if len(st.toolCalls) > 0 {
				finishReason = "tool_calls"
			}

			genStart := st.startTime
			if genStart.IsZero() {
				genStart = pt.startTime
			}
			genEnd := st.endTime
			if !earliestToolStart.IsZero() && (genEnd.IsZero() || earliestToolStart.Before(genEnd)) {
				genEnd = earliestToolStart
			}
			if genEnd.IsZero() || genEnd.Before(genStart) {
				genEnd = genStart
			}

			callID := st.responseID
			if callID == "" {
				callID = fmt.Sprintf("%s-step-%d", turnID, stepIdx)
			}
			model := st.model
			if model == "" {
				model = pt.model
			}

			var outSlice []ir.Message
			if outMsg.Content != "" || outMsg.Reasoning != "" || len(outMsg.ToolCalls) > 0 {
				outSlice = []ir.Message{outMsg}
			}

			llmMeta := map[string]string{
				"codex.step_index": strconv.Itoa(stepIdx),
			}
			if st.responseID != "" {
				llmMeta["codex.response_id"] = st.responseID
			}

			llmCalls = append(llmCalls, ir.LLMCall{
				ID:              callID,
				Provider:        modelProvider,
				Model:           model,
				StartTime:       genStart,
				EndTime:         genEnd,
				TimingEstimated: st.timingEstimated,
				Input:           boundedHistory(history, turnMsgs, maxHistoryChars),
				Output:          outSlice,
				ToolDefinitions: st.toolDefs,
				Usage:           st.usage,
				FinishReason:    finishReason,
				Reasoning:       st.reasoning,
				Metadata:        llmMeta,
			})

			if len(outSlice) > 0 {
				turnMsgs = append(turnMsgs, outMsg)
			}
			turnMsgs = append(turnMsgs, stepToolMsgs...)
		}

		history = append(history, turnMsgs...)

		meta := map[string]string{
			"codex.turn_id":                   turnID,
			"codex.turn_number":               strconv.Itoa(turnNumber),
			"codex.developer_message_count":   strconv.Itoa(pt.devMsgCount),
			"codex.injected_context_count":    strconv.Itoa(pt.injectedCount),
			"codex.tool_call_count":           strconv.Itoa(len(toolCalls)),
			"codex.base_instructions_present": strconv.FormatBool(baseInstructions != ""),
		}
		if isSubagentThread {
			meta["codex.is_subagent"] = "true"
		}
		if parentThreadID != "" {
			meta["codex.parent_thread_id"] = parentThreadID
		}

		statusMsg := ""
		if pt.aborted {
			statusMsg = "Turn interrupted by user"
		}

		out = append(out, ir.Turn{
			AgentName:       AgentName,
			AgentVersion:    cliVersion,
			SessionID:       sessionID,
			TurnID:          turnID,
			Name:            fmt.Sprintf("codex.turn #%d", turnNumber),
			CWD:             pt.cwd,
			StartTime:       pt.startTime,
			EndTime:         pt.endTime,
			UserInput:       pt.userInput,
			FinalOutput:     pt.finalOutput,
			SystemPrompt:    baseInstructions,
			ReasoningEffort: pt.effort,
			Aborted:         pt.aborted,
			StatusMessage:   statusMsg,
			PromptSkills:    pt.promptSkills,
			ToolDefinitions: pt.toolDefs,
			LLMCalls:        llmCalls,
			ToolCalls:       toolCalls,
			Metadata:        meta,
			LastSourceLine:  pt.lastLine,
		})
	}

	return agent.ParseResult{
		Turns:              out,
		SkippedUnfinalized: skippedUnfinalized,
		Warnings:           warnings,
	}, nil
}

// --- Internal turn/step accumulation structs ---

type parsedTurn struct {
	turnID            string
	startTime         time.Time
	endTime           time.Time
	boundaryTime      time.Time
	model             string
	effort            string
	cwd               string
	userInput         string
	userInputFallback string
	finalOutput       string
	promptSkills      []string
	toolDefs          []ir.ToolDefinition
	steps             []*modelStep
	completed         bool
	aborted           bool
	devMsgCount       int
	injectedCount     int
	lastLine          int
}

type modelStep struct {
	responseID      string
	model           string
	startTime       time.Time
	endTime         time.Time
	timingEstimated bool
	text            string
	reasoning       string
	toolDefs        []ir.ToolDefinition
	toolCalls       []*ir.ToolCall
	usage           ir.TokenUsage
	hasUsage        bool
	usageSource     string // "token_usage_record" or "token_count"
}

// --- JSONL schema types ---

type rolloutRecord struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type sessionMetaPayload struct {
	ID               string          `json:"id"`
	SessionID        string          `json:"session_id"`
	CWD              string          `json:"cwd"`
	CLIVersion       string          `json:"cli_version"`
	ModelProvider    string          `json:"model_provider"`
	BaseInstructions json.RawMessage `json:"base_instructions"`
	ParentThreadID   string          `json:"parent_thread_id"`
	ThreadSource     string          `json:"thread_source"`
}

type turnContextPayload struct {
	TurnID          string `json:"turn_id"`
	CWD             string `json:"cwd"`
	Model           string `json:"model"`
	Effort          string `json:"effort"`
	ReasoningEffort string `json:"reasoning_effort"`
}

type rawTokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

type tokenUsageRecordPayload struct {
	ResponseID     string         `json:"response_id"`
	Model          string         `json:"model"`
	Usage          *rawTokenUsage `json:"usage"`
	TokenUsage     *rawTokenUsage `json:"token_usage"`
	LastTokenUsage *rawTokenUsage `json:"last_token_usage"`
}

func (p tokenUsageRecordPayload) effectiveUsage() *rawTokenUsage {
	if p.Usage != nil {
		return p.Usage
	}
	if p.TokenUsage != nil {
		return p.TokenUsage
	}
	return p.LastTokenUsage
}

type eventMsgPayload struct {
	Type             string          `json:"type"`
	TurnID           string          `json:"turn_id"`
	ResponseID       string          `json:"response_id"`
	CallID           string          `json:"call_id"`
	Message          string          `json:"message"`
	LastAgentMessage string          `json:"last_agent_message"`
	Text             string          `json:"text"`
	Status           string          `json:"status"`
	Query            string          `json:"query"`
	Stdout           string          `json:"stdout"`
	Stderr           string          `json:"stderr"`
	AggregatedOutput string          `json:"aggregated_output"`
	ExitCode         *int            `json:"exit_code"`
	Error            json.RawMessage `json:"error"`
	CodexErrorInfo   json.RawMessage `json:"codex_error_info"`
	Result           json.RawMessage `json:"result"`
	Action           json.RawMessage `json:"action"`
	Usage            *rawTokenUsage  `json:"usage"`
	Info             *struct {
		LastTokenUsage  *rawTokenUsage `json:"last_token_usage"`
		TotalTokenUsage *rawTokenUsage `json:"total_token_usage"`
	} `json:"info"`
	Item *struct {
		Type    string         `json:"type"`
		ID      string         `json:"id"`
		Kind    string         `json:"kind"`
		Content []contentBlock `json:"content"`
	} `json:"item"`
	Invocation *struct {
		Server string `json:"server"`
		Tool   string `json:"tool"`
	} `json:"invocation"`
}

func (e eventMsgPayload) singleUsage() *rawTokenUsage {
	if e.Info != nil && e.Info.LastTokenUsage != nil {
		return e.Info.LastTokenUsage
	}
	if e.Usage != nil {
		return e.Usage
	}
	return nil
}

type responseItemPayload struct {
	Type       string            `json:"type"`
	ID         string            `json:"id"`
	ResponseID string            `json:"response_id"`
	Role       string            `json:"role"`
	Content    []contentBlock    `json:"-"`
	ContentRaw json.RawMessage   `json:"content"`
	Summary    []json.RawMessage `json:"summary"`
	Name       string            `json:"name"`
	Arguments  string            `json:"arguments"`
	Input      string            `json:"input"`
	CallID     string            `json:"call_id"`
	Output     json.RawMessage   `json:"output"`
	Action     json.RawMessage   `json:"action"`
	Tools      []json.RawMessage `json:"tools"`
}

func (r *responseItemPayload) UnmarshalJSON(data []byte) error {
	type alias responseItemPayload
	var aux alias
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*r = responseItemPayload(aux)
	if len(r.ContentRaw) > 0 && r.ContentRaw[0] == '[' {
		_ = json.Unmarshal(r.ContentRaw, &r.Content)
	}
	return nil
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// --- Parsing helpers ---

func extractBaseInstructions(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return strings.TrimSpace(asStr)
	}
	var asObj struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &asObj) == nil {
		return strings.TrimSpace(asObj.Text)
	}
	return ""
}

func normalizeSingleUsage(u *rawTokenUsage) (ir.TokenUsage, bool) {
	if u == nil {
		return ir.TokenUsage{}, false
	}
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.CachedInputTokens < 0 || u.ReasoningOutputTokens < 0 {
		return ir.TokenUsage{}, false
	}
	if u.InputTokens == 0 && u.OutputTokens == 0 && u.TotalTokens == 0 {
		return ir.TokenUsage{}, false
	}
	if u.CachedInputTokens > u.InputTokens || u.ReasoningOutputTokens > u.OutputTokens {
		return ir.TokenUsage{}, false
	}
	total := u.TotalTokens
	if total <= 0 {
		total = u.InputTokens + u.OutputTokens
	}
	return ir.TokenUsage{
		Input:     u.InputTokens,
		Output:    u.OutputTokens,
		Total:     total,
		CacheRead: u.CachedInputTokens,
		Reasoning: u.ReasoningOutputTokens,
	}, true
}

func isInjectedContext(text string) bool {
	trimmed := strings.TrimSpace(text)
	return injectedContextTagRe.MatchString(trimmed) || agentsMDHeaderRe.MatchString(trimmed)
}

func extractPromptSkills(text string) []string {
	if !strings.Contains(text, "<skill>") {
		return nil
	}
	var out []string
	for _, m := range skillPromptFragRe.FindAllStringSubmatch(text, -1) {
		name := strings.TrimSpace(m[1])
		if name != "" && len(name) <= 64 && !strings.HasPrefix(name, ".") {
			out = append(out, name)
		}
	}
	return out
}

func detectSkillFromToolCall(toolName, args string) string {
	switch toolName {
	case "exec_command", "exec", "shell", "local_shell", "bash", "js", "read_mcp_resource":
	default:
		return ""
	}
	for _, re := range []*regexp.Regexp{skillDocRe, skillScriptRe} {
		if m := re.FindStringSubmatch(args); len(m) > 1 {
			name := strings.TrimSpace(m[1])
			if name != "" && len(name) <= 64 && !strings.HasPrefix(name, ".") {
				return name
			}
		}
	}
	return ""
}

func extractContentText(blocks []contentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "" || b.Type == "input_text" || b.Type == "output_text" || b.Type == "text" {
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func extractReasoning(contentRaw json.RawMessage, summary []json.RawMessage) string {
	if len(contentRaw) > 0 && string(contentRaw) != "null" {
		var s string
		if json.Unmarshal(contentRaw, &s) == nil && strings.TrimSpace(s) != "" {
			return s
		}
		var arr []contentBlock
		if json.Unmarshal(contentRaw, &arr) == nil {
			if t := extractContentText(arr); t != "" {
				return t
			}
		}
	}
	var parts []string
	for _, raw := range summary {
		var s string
		if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
			parts = append(parts, s)
			continue
		}
		var blk contentBlock
		if json.Unmarshal(raw, &blk) == nil && strings.TrimSpace(blk.Text) != "" {
			parts = append(parts, blk.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func rawOutputToString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}

func hasNonEmptyRaw(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != `""`
}

func extractToolError(ev eventMsgPayload) string {
	if hasNonEmptyRaw(ev.Error) {
		return rawOutputToString(ev.Error)
	}
	if hasNonEmptyRaw(ev.CodexErrorInfo) {
		return rawOutputToString(ev.CodexErrorInfo)
	}
	if ev.AggregatedOutput != "" {
		return ev.AggregatedOutput
	}
	if ev.Stderr != "" {
		return ev.Stderr
	}
	if ev.ExitCode != nil {
		return fmt.Sprintf("Exit code: %d", *ev.ExitCode)
	}
	return ev.Status
}

func extractEventToolOutput(ev eventMsgPayload) string {
	if ev.AggregatedOutput != "" {
		return ev.AggregatedOutput
	}
	if ev.Stdout != "" {
		return ev.Stdout
	}
	return rawOutputToString(ev.Result)
}

func extractToolDefinitions(rawTools []json.RawMessage) []ir.ToolDefinition {
	return extractToolDefinitionsWithPrefix(rawTools, "")
}

func extractToolDefinitionsWithPrefix(rawTools []json.RawMessage, prefix string) []ir.ToolDefinition {
	var out []ir.ToolDefinition
	for _, raw := range rawTools {
		var entry struct {
			Type        string            `json:"type"`
			Namespace   string            `json:"namespace"`
			Name        string            `json:"name"`
			Description string            `json:"description"`
			Parameters  any               `json:"parameters"`
			Tools       []json.RawMessage `json:"tools"`
			Function    *struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Parameters  any    `json:"parameters"`
			} `json:"function"`
		}
		if json.Unmarshal(raw, &entry) != nil {
			continue
		}

		curPrefix := joinToolNamespace(prefix, entry.Namespace)

		if entry.Type == "namespace" || len(entry.Tools) > 0 {
			nextPrefix := joinToolNamespace(curPrefix, entry.Name)
			out = mergeToolDefinitions(out, extractToolDefinitionsWithPrefix(entry.Tools, nextPrefix))
			continue
		}

		name := strings.TrimSpace(entry.Name)
		desc := entry.Description
		params := entry.Parameters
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
		}
		if name == "" {
			continue
		}

		out = mergeToolDefinitions(out, []ir.ToolDefinition{{
			Name:        joinToolNamespace(curPrefix, name),
			Description: desc,
			Parameters:  params,
		}})
	}
	return out
}

func joinToolNamespace(prefix, name string) string {
	prefix = strings.TrimSpace(prefix)
	name = strings.TrimSpace(name)
	if name == "" {
		return prefix
	}
	if prefix == "" {
		return name
	}
	if strings.HasPrefix(name, prefix+".") {
		return name
	}
	return prefix + "." + name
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
	out := make([]ir.ToolDefinition, len(defs))
	copy(out, defs)
	return out
}

func fallbackSessionID(path string) string {
	base := filepath.Base(path)
	if m := rolloutUUIDRe.FindStringSubmatch(base); len(m) > 1 {
		return m[1]
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	sum := sha256.Sum256([]byte(abs))
	return "file-" + hex.EncodeToString(sum[:8])
}

func boundedHistory(earlier, current []ir.Message, maxChars int) []ir.Message {
	all := make([]ir.Message, 0, len(earlier)+len(current))
	all = append(all, earlier...)
	all = append(all, current...)
	if maxChars <= 0 || len(all) == 0 {
		return all
	}
	used := 0
	start := len(all)
	for start > 0 {
		b, _ := json.Marshal(all[start-1])
		if used+len(b) > maxChars {
			break
		}
		used += len(b)
		start--
	}
	if start == 0 {
		return all
	}
	out := make([]ir.Message, 0, len(all)-start+1)
	out = append(out, ir.Message{
		Role:    "system",
		Content: fmt.Sprintf("[%d earlier message(s) omitted: conversation exceeds %d bytes]", start, maxChars),
	})
	out = append(out, all[start:]...)
	return out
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

// --- hooks.json & config.toml helpers ---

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

func upsertStopHook(hooksPath, cmd string) error {
	root, err := readJSONMap(hooksPath)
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
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
