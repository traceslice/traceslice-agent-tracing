package opencode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName            = "opencode"
	EnvOpenCodeConfigDir = "OPENCODE_CONFIG_DIR"
	bridgeFilename       = "traceslice-tracing.ts"
)

var unsafeFilenameRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Adapter implements agent.ContextualTranscriptAdapter for OpenCode.
// It installs a thin TypeScript plugin in ~/.config/opencode/plugins/traceslice-tracing.ts
// (or <project>/.opencode/plugins/traceslice-tracing.ts) that listens for `session.idle`,
// fetches session messages via OpenCode's injected client SDK, and pipes a JSON snapshot
// to `traceslice-agent-tracing hook opencode` — keeping the Go collector zero-CGO and SQLite-free.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests (ignored if ConfigDir or OPENCODE_CONFIG_DIR is set).
	HomeDir string
	// ConfigDir overrides $OPENCODE_CONFIG_DIR directly in tests.
	ConfigDir string
	// SnapshotDir overrides ~/.traceslice/state/opencode-snapshots in tests.
	SnapshotDir string
}

// New returns an OpenCode adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Name() string     { return AgentName }
func (a *Adapter) Mode() agent.Mode { return agent.ModeHookTranscript }

func (a *Adapter) configDir(opts agent.InstallOptions) (string, error) {
	if opts.Scope == "project" && opts.ProjectDir != "" {
		return filepath.Join(opts.ProjectDir, ".opencode"), nil
	}
	if a.ConfigDir != "" {
		return a.ConfigDir, nil
	}
	if env := strings.TrimSpace(os.Getenv(EnvOpenCodeConfigDir)); env != "" {
		return env, nil
	}
	if a.HomeDir != "" {
		return filepath.Join(a.HomeDir, ".config", "opencode"), nil
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "opencode"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return filepath.Join(home, ".config", "opencode"), nil
}

func (a *Adapter) pluginPath(opts agent.InstallOptions) (string, error) {
	dir, err := a.configDir(opts)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "plugins", bridgeFilename), nil
}

func (a *Adapter) snapshotDir() (string, error) {
	if a.SnapshotDir != "" {
		return a.SnapshotDir, nil
	}
	stateDir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "opencode-snapshots"), nil
}

func renderBridgePlugin(binaryPath string) string {
	return fmt.Sprintf(`%s
// Managed by traceslice-agent-tracing. Re-run `+"`traceslice-agent-tracing connect opencode`"+` to update.
import { spawn } from "node:child_process";

const TRACESLICE_BIN = %s;

const COMPLETION_EVENTS = new Set([
  "session.idle",
  "session.execution.succeeded",
  "session.execution.failed",
  "session.execution.interrupted",
]);

function extractSessionID(event: any): string {
  return (
    event?.sessionID ??
    event?.sessionId ??
    event?.properties?.sessionID ??
    event?.properties?.sessionId ??
    ""
  );
}

function isCompletionEvent(event: any): boolean {
  if (!event || typeof event.type !== "string") return false;
  if (COMPLETION_EVENTS.has(event.type)) return true;
  if (event.type === "session.status") {
    const st = event?.properties?.status?.type ?? event?.status?.type ?? "";
    return st === "idle";
  }
  return false;
}

async function fetchSessionMessages(client: any, sessionID: string): Promise<any[]> {
  if (!client?.session?.messages) return [];
  try {
    const res = await client.session.messages({ sessionID });
    const data = res?.data ?? res;
    if (Array.isArray(data)) return data;
  } catch {
    // Fallback to SDK v1 parameter shape
  }
  try {
    const res = await client.session.messages({ path: { id: sessionID } });
    const data = res?.data ?? res;
    if (Array.isArray(data)) return data;
  } catch {
    // Fail-open
  }
  return [];
}

async function exportSession(client: any, directory: string, event: any): Promise<void> {
  if (!isCompletionEvent(event)) return;
  const sessionID = extractSessionID(event);
  if (!sessionID) return;
  const messages = await fetchSessionMessages(client, sessionID);
  if (!Array.isArray(messages) || messages.length === 0) return;
  const payload = JSON.stringify({
    session_id: sessionID,
    cwd: directory || process.cwd(),
    hook_event_name: event.type,
    messages,
  });
  const child = spawn(TRACESLICE_BIN, ["hook", "opencode"], {
    stdio: ["pipe", "ignore", "ignore"],
    windowsHide: true,
  });
  child.on("error", () => {});
  child.stdin?.on("error", () => {});
  child.stdin?.end(payload);
  child.unref();
}

export default {
  id: "traceslice-tracing",
  async setup(ctx: any) {
    const ac = new AbortController();
    const client = ctx?.client;
    const directory = ctx?.location?.directory ?? ctx?.directory ?? process.cwd();

    const subscribe = ctx?.event?.subscribe ?? ctx?.client?.event?.subscribe;
    if (typeof subscribe === "function") {
      void (async () => {
        try {
          const stream = await subscribe.call(
            ctx?.event?.subscribe ? ctx.event : ctx.client.event,
            { signal: ac.signal },
          );
          const iterable = stream?.stream ?? stream;
          if (!iterable || typeof iterable[Symbol.asyncIterator] !== "function") return;
          for await (const raw of iterable) {
            try {
              const ev = raw?.payload ?? raw;
              await exportSession(client, directory, ev);
            } catch {
              // Fail-open: never interrupt OpenCode execution.
            }
          }
        } catch {
          // Ignore abort / stream errors.
        }
      })();
    }

    return () => {
      ac.abort();
    };
  },
};
`, agent.ManagedBridgeMarker(AgentName), agent.FormatJSStringLiteral(binaryPath))
}

// Install writes the managed OpenCode TypeScript plugin to ~/.config/opencode/plugins/traceslice-tracing.ts
// (or <project>/.opencode/plugins/traceslice-tracing.ts for project scope).
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	p, err := a.pluginPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := agent.WriteManagedBridgeFile(p, renderBridgePlugin(opts.BinaryPath)); err != nil {
		return agent.InstallResult{}, err
	}
	return agent.InstallResult{
		ConfigPath: p,
		Notes: []string{
			"Installed OpenCode tracing plugin at " + p,
			"Restart OpenCode to load the plugin and begin exporting traces.",
		},
	}, nil
}

// Uninstall removes the managed OpenCode tracing plugin.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	p, err := a.pluginPath(opts)
	if err != nil {
		return err
	}
	return agent.RemoveManagedBridgeFile(p, agent.ManagedBridgeMarker(AgentName))
}

// Check verifies whether the managed OpenCode tracing plugin is installed.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	p, err := a.pluginPath(opts)
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	ok, detail := agent.CheckManagedBridgeFile(p, agent.ManagedBridgeMarker(AgentName))
	return agent.CheckResult{
		Installed:  ok,
		ConfigPath: p,
		Detail:     detail,
	}
}

type hookPayload struct {
	SessionID      string            `json:"session_id"`
	CWD            string            `json:"cwd"`
	HookEventName  string            `json:"hook_event_name"`
	TranscriptPath string            `json:"transcript_path"`
	Messages       []sessionMessage  `json:"messages"`
}

// ParseHookStdin decodes the OpenCode plugin payload and persists any inline session snapshot
// so the standard collector pipeline (state deduplication, retry, manual sync) works seamlessly.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw hookPayload
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse opencode hook stdin: %w", err)
	}

	tp := raw.TranscriptPath
	if tp == "" && len(raw.Messages) > 0 {
		snapDir, err := a.snapshotDir()
		if err != nil {
			return agent.HookEvent{}, fmt.Errorf("resolve opencode snapshot dir: %w", err)
		}
		sid := sanitizeSessionID(raw.SessionID)
		snapPath := filepath.Join(snapDir, sid+".json")
		if err := agent.WriteManagedBridgeFile(snapPath, string(data)); err != nil {
			return agent.HookEvent{}, fmt.Errorf("write opencode snapshot: %w", err)
		}
		tp = snapPath
	}

	return agent.HookEvent{
		SessionID:      raw.SessionID,
		TranscriptPath: tp,
		CWD:            raw.CWD,
		EventName:      raw.HookEventName,
	}, nil
}

// ResolveTranscript locates the OpenCode session snapshot JSON file.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}
	snapDir, err := a.snapshotDir()
	if err != nil {
		return "", err
	}
	if ev.SessionID != "" {
		candidate := filepath.Join(snapDir, sanitizeSessionID(ev.SessionID)+".json")
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("opencode session snapshot not found for session %q", ev.SessionID)
}

// ParseTranscript parses an OpenCode session snapshot JSON file into normalized IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	return res.Turns, err
}

type sessionMessage struct {
	Info  messageInfo   `json:"info"`
	Parts []messagePart `json:"parts"`
}

type messageInfo struct {
	ID         string         `json:"id"`
	SessionID  string         `json:"sessionID"`
	Role       string         `json:"role"`
	ProviderID string         `json:"providerID"`
	ModelID    string         `json:"modelID"`
	Finish     string         `json:"finish"`
	Time       *messageTime   `json:"time"`
	Tokens     *messageTokens `json:"tokens"`
	Error      any            `json:"error"`
}

type messageTime struct {
	Created   float64 `json:"created"`
	Completed float64 `json:"completed"`
}

type messageTokens struct {
	Input     int64         `json:"input"`
	Output    int64         `json:"output"`
	Reasoning int64         `json:"reasoning"`
	Total     int64         `json:"total"`
	Cache     *messageCache `json:"cache"`
}

type messageCache struct {
	Read  int64 `json:"read"`
	Write int64 `json:"write"`
}

type messagePart struct {
	Type   string     `json:"type"`
	Text   string     `json:"text"`
	Tool   string     `json:"tool"`
	CallID string     `json:"callID"`
	State  *toolState `json:"state"`
}

type toolState struct {
	Status string         `json:"status"`
	Input  any            `json:"input"`
	Output string         `json:"output"`
	Error  string         `json:"error"`
	Time   *toolStateTime `json:"time"`
}

type toolStateTime struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// ParseTranscriptWithOptions parses an OpenCode session snapshot JSON file with hook/sync options.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("read opencode snapshot %s: %w", path, err)
	}

	var (
		sessionID string
		cwd       string
		messages  []sessionMessage
	)

	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal(data, &messages); err != nil {
			return agent.ParseResult{}, fmt.Errorf("parse opencode messages array: %w", err)
		}
	} else {
		var wrapper hookPayload
		if err := json.Unmarshal(data, &wrapper); err != nil {
			return agent.ParseResult{}, fmt.Errorf("parse opencode snapshot: %w", err)
		}
		sessionID = wrapper.SessionID
		cwd = wrapper.CWD
		messages = wrapper.Messages
	}

	if sessionID == "" {
		for _, m := range messages {
			if m.Info.SessionID != "" {
				sessionID = m.Info.SessionID
				break
			}
		}
	}
	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}

	type activeTurn struct {
		turn         ir.Turn
		userMsgID    string
		lastAssistID string
		finalized    bool
	}

	var (
		res     agent.ParseResult
		turns   []*activeTurn
		cur     *activeTurn
		history []ir.Message
		turnIdx int
	)

	for i, msg := range messages {
		role := strings.ToLower(strings.TrimSpace(msg.Info.Role))
		created := parseEpoch(0)
		completed := parseEpoch(0)
		if msg.Info.Time != nil {
			created = parseEpoch(msg.Info.Time.Created)
			completed = parseEpoch(msg.Info.Time.Completed)
		}

		switch role {
		case "user":
			if cur != nil {
				cur.finalized = true
			}
			turnIdx++
			userText := extractUserText(msg.Parts)
			uid := msg.Info.ID
			if uid == "" {
				uid = fmt.Sprintf("%s-msg-%d", sessionID, i+1)
			}
			t := &activeTurn{
				turn: ir.Turn{
					AgentName:      AgentName,
					SessionID:      sessionID,
					TurnID:         uid,
					Name:           fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
					CWD:            cwd,
					StartTime:      created,
					UserInput:      userText,
					LastSourceLine: i + 1,
				},
				userMsgID: uid,
			}
			history = append(history, ir.Message{Role: "user", Content: userText})
			turns = append(turns, t)
			cur = t

		case "assistant":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = i + 1
			if msg.Info.ID != "" {
				cur.lastAssistID = msg.Info.ID
			}

			var (
				textParts      []string
				reasoningParts []string
				msgToolCalls   []ir.MessageToolCall
				turnToolCalls  []ir.ToolCall
				hasPendingTool bool
			)

			for _, p := range msg.Parts {
				switch p.Type {
				case "text":
					if strings.TrimSpace(p.Text) != "" {
						textParts = append(textParts, p.Text)
					}
				case "reasoning":
					if strings.TrimSpace(p.Text) != "" {
						reasoningParts = append(reasoningParts, p.Text)
					}
				case "tool":
					args := ""
					result := ""
					errMsg := ""
					isErr := false
					tStart := created
					tEnd := completed
					if p.State != nil {
						args = stringifyValue(p.State.Input)
						result = p.State.Output
						errMsg = p.State.Error
						status := strings.ToLower(strings.TrimSpace(p.State.Status))
						if status == "error" || errMsg != "" {
							isErr = true
							if result == "" {
								result = errMsg
							}
						}
						if status == "pending" || status == "running" {
							hasPendingTool = true
						}
						if p.State.Time != nil {
							if ts := parseEpoch(p.State.Time.Start); !ts.IsZero() {
								tStart = ts
							}
							if te := parseEpoch(p.State.Time.End); !te.IsZero() {
								tEnd = te
							}
						}
					}
					if tEnd.IsZero() {
						tEnd = tStart
					}
					msgToolCalls = append(msgToolCalls, ir.MessageToolCall{
						ID:        p.CallID,
						Name:      p.Tool,
						Arguments: args,
					})
					turnToolCalls = append(turnToolCalls, ir.ToolCall{
						CallID:       p.CallID,
						Name:         p.Tool,
						Arguments:    args,
						Result:       result,
						IsError:      isErr,
						ErrorMessage: errMsg,
						StartTime:    tStart,
						EndTime:      tEnd,
					})
				}
			}

			text := strings.TrimSpace(strings.Join(textParts, "\n"))
			reasoning := strings.TrimSpace(strings.Join(reasoningParts, "\n"))
			endTime := completed
			if endTime.IsZero() {
				endTime = created
			}
			outMsg := ir.Message{
				Role:      "assistant",
				Content:   text,
				Reasoning: reasoning,
				ToolCalls: msgToolCalls,
			}
			llm := ir.LLMCall{
				ID:           firstNonEmpty(msg.Info.ID, fmt.Sprintf("%s-llm-%d", cur.userMsgID, len(cur.turn.LLMCalls)+1)),
				Provider:     msg.Info.ProviderID,
				Model:        msg.Info.ModelID,
				StartTime:    created,
				EndTime:      endTime,
				Input:        append([]ir.Message(nil), history...),
				Output:       []ir.Message{outMsg},
				Usage:        normalizeOpenCodeUsage(msg.Info.Tokens),
				FinishReason: normalizeOpenCodeFinish(msg.Info.Finish, len(msgToolCalls) > 0),
				Reasoning:    reasoning,
			}
			cur.turn.LLMCalls = append(cur.turn.LLMCalls, llm)
			cur.turn.ToolCalls = append(cur.turn.ToolCalls, turnToolCalls...)
			history = append(history, outMsg)
			for _, tc := range turnToolCalls {
				history = append(history, ir.Message{
					Role:       "tool",
					ToolCallID: tc.CallID,
					Content:    tc.Result,
				})
			}

			if text != "" {
				cur.turn.FinalOutput = text
			}
			if !endTime.IsZero() {
				cur.turn.EndTime = endTime
			}
			if msg.Info.Error != nil {
				cur.turn.Aborted = true
				cur.turn.StatusMessage = stringifyValue(msg.Info.Error)
			}
			if !hasPendingTool && (!completed.IsZero() || msg.Info.Finish != "") {
				cur.finalized = true
			}
		}
	}

	for _, t := range turns {
		if t.lastAssistID != "" {
			t.turn.TurnID = t.userMsgID + ":" + t.lastAssistID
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

func extractUserText(parts []messagePart) string {
	var out []string
	for _, p := range parts {
		if (p.Type == "" || p.Type == "text") && strings.TrimSpace(p.Text) != "" {
			out = append(out, p.Text)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func normalizeOpenCodeUsage(t *messageTokens) ir.TokenUsage {
	if t == nil {
		return ir.TokenUsage{}
	}
	var cacheRead, cacheWrite int64
	if t.Cache != nil {
		cacheRead = t.Cache.Read
		cacheWrite = t.Cache.Write
	}
	input := t.Input
	// OpenCode reports non-cached input separately from cache.read and cache.write.
	if cacheRead+cacheWrite > 0 {
		if t.Total == 0 || t.Total >= t.Input+t.Output+t.Reasoning+cacheRead+cacheWrite {
			input = t.Input + cacheRead + cacheWrite
		}
	}
	output := t.Output
	if t.Reasoning > 0 && (t.Total == 0 || t.Total >= input+t.Output+t.Reasoning) {
		output = t.Output + t.Reasoning
	}
	total := t.Total
	if total == 0 {
		total = input + output
	}
	return ir.TokenUsage{
		Input:      input,
		Output:     output,
		Total:      total,
		CacheRead:  cacheRead,
		CacheWrite: cacheWrite,
		Reasoning:  t.Reasoning,
	}
}

func normalizeOpenCodeFinish(finish string, hasToolCalls bool) string {
	switch strings.ToLower(strings.TrimSpace(finish)) {
	case "tool-calls", "tool_calls", "tool_use":
		return "tool_calls"
	case "stop", "end_turn":
		return "stop"
	case "length", "max_tokens":
		return "length"
	case "":
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	default:
		return finish
	}
}

func parseEpoch(v float64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	if v > 1e12 {
		sec := int64(v) / 1000
		nsec := (int64(v) % 1000) * int64(time.Millisecond)
		return time.Unix(sec, nsec).UTC()
	}
	sec := int64(v)
	nsec := int64((v - float64(sec)) * float64(time.Second))
	return time.Unix(sec, nsec).UTC()
}

func sanitizeSessionID(sid string) string {
	s := strings.TrimSpace(sid)
	if s == "" {
		return "unknown-session"
	}
	s = unsafeFilenameRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "._-")
	if s == "" {
		return "unknown-session"
	}
	return s
}

func stringifyValue(v any) string {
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
