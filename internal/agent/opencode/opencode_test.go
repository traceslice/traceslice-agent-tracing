package opencode

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
	"github.com/traceslice/traceslice-agent-tracing/internal/otlp"
)

func TestInstallCheckUninstall(t *testing.T) {
	home := t.TempDir()
	ad := &Adapter{HomeDir: home}
	t.Setenv(EnvOpenCodeConfigDir, "")

	opts := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}
	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	wantPath := filepath.Join(home, ".config", "opencode", "plugins", bridgeFilename)
	if res.ConfigPath != wantPath {
		t.Fatalf("got ConfigPath %s, want %s", res.ConfigPath, wantPath)
	}

	chk := ad.Check(opts)
	if !chk.Installed {
		t.Fatalf("expected Installed=true, got false (%s)", chk.Detail)
	}

	data, err := os.ReadFile(res.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	for _, needle := range []string{
		`"/usr/local/bin/traceslice-agent-tracing"`,
		`id: "traceslice-tracing"`,
		`async setup(ctx: any)`,
		`event?.data?.sessionID`,
		`api?.session?.message?.list`,
		`order: "asc"`,
		`api?.experimental?.session?.contextUsage`,
		`includeText: true`,
		`CONTEXT_USAGE_TIMEOUT_MS = 2500`,
		`matchesPluginDirectory`,
	} {
		if !strings.Contains(content, needle) {
			t.Fatalf("plugin missing expected snippet %q", needle)
		}
	}

	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if chk := ad.Check(opts); chk.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}
}

func TestParseHookStdinAndSnapshotParse(t *testing.T) {
	snapDir := t.TempDir()
	ad := &Adapter{SnapshotDir: snapDir}

	payload := `{
		"session_id": "ses_abc123",
		"cwd": "/repo/project",
		"hook_event_name": "session.idle",
		"messages": [
			{
				"info": {
					"id": "msg_u1",
					"sessionID": "ses_abc123",
					"role": "user",
					"time": {"created": 1766451600000}
				},
				"parts": [
					{"type": "text", "text": "Run tests"}
				]
			},
			{
				"info": {
					"id": "msg_a1",
					"sessionID": "ses_abc123",
					"role": "assistant",
					"providerID": "anthropic",
					"modelID": "claude-sonnet-4-5",
					"finish": "tool-calls",
					"time": {"created": 1766451601000, "completed": 1766451603000},
					"tokens": {"input": 200, "output": 50, "reasoning": 20, "cache": {"read": 800, "write": 100}}
				},
				"parts": [
					{"type": "reasoning", "text": "Let's run go test."},
					{
						"type": "tool",
						"tool": "bash",
						"callID": "call_bash_1",
						"state": {
							"status": "completed",
							"input": {"command": "go test ./..."},
							"output": "PASS",
							"time": {"start": 1766451601500, "end": 1766451602500}
						}
					}
				]
			},
			{
				"info": {
					"id": "msg_a2",
					"sessionID": "ses_abc123",
					"role": "assistant",
					"providerID": "anthropic",
					"modelID": "claude-sonnet-4-5",
					"finish": "stop",
					"time": {"created": 1766451603500, "completed": 1766451604500},
					"tokens": {"input": 250, "output": 30, "cache": {"read": 900, "write": 0}}
				},
				"parts": [
					{"type": "text", "text": "All tests passed."}
				]
			}
		]
	}`

	ev, err := ad.ParseHookStdin([]byte(payload))
	if err != nil {
		t.Fatalf("ParseHookStdin failed: %v", err)
	}
	if ev.SessionID != "ses_abc123" || ev.CWD != "/repo/project" {
		t.Fatalf("unexpected HookEvent: %+v", ev)
	}
	if ev.TranscriptPath == "" {
		t.Fatalf("expected snapshot TranscriptPath to be populated")
	}

	resolved, err := ad.ResolveTranscript(ev)
	if err != nil {
		t.Fatalf("ResolveTranscript failed: %v", err)
	}
	if resolved != ev.TranscriptPath {
		t.Fatalf("got %s, want %s", resolved, ev.TranscriptPath)
	}

	res, err := ad.ParseTranscriptWithOptions(resolved, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions failed: %v", err)
	}
	if len(res.Turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(res.Turns))
	}

	turn := res.Turns[0]
	if turn.AgentName != "opencode" || turn.SessionID != "ses_abc123" || turn.TurnID != "msg_u1:msg_a2" {
		t.Fatalf("unexpected turn identity: %+v", turn)
	}
	if turn.UserInput != "Run tests" || turn.FinalOutput != "All tests passed." {
		t.Fatalf("unexpected turn IO: in=%q out=%q", turn.UserInput, turn.FinalOutput)
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLMCalls, got %d", len(turn.LLMCalls))
	}
	if turn.LLMCalls[0].Usage.Input != 1100 || turn.LLMCalls[0].Usage.Output != 70 || turn.LLMCalls[0].Usage.CacheRead != 800 || turn.LLMCalls[0].Usage.CacheWrite != 100 || turn.LLMCalls[0].Usage.Reasoning != 20 {
		t.Fatalf("unexpected inclusive usage on LLMCalls[0]: %+v", turn.LLMCalls[0].Usage)
	}
	if turn.LLMCalls[0].FinishReason != "tool_calls" {
		t.Fatalf("expected finish_reason=tool_calls, got %q", turn.LLMCalls[0].FinishReason)
	}
	if len(turn.ToolCalls) != 1 {
		t.Fatalf("expected 1 ToolCall, got %d", len(turn.ToolCalls))
	}
	if turn.ToolCalls[0].CallID != "call_bash_1" || turn.ToolCalls[0].Name != "bash" || turn.ToolCalls[0].Result != "PASS" || turn.ToolCalls[0].IsError {
		t.Fatalf("unexpected ToolCall[0]: %+v", turn.ToolCalls[0])
	}
}

func TestParseV2MessagesAndToolTiming(t *testing.T) {
	snapDir := t.TempDir()
	ad := &Adapter{SnapshotDir: snapDir}

	// OpenCode v2 flat message list shape: top-level id/role/model/time/tokens/content
	// with both inline tool part (durationMs) and split tool-call + role="tool" result.
	payload := `{
		"session_id": "ses_v2_001",
		"cwd": "/workspace/app",
		"hook_event_name": "session.execution.succeeded",
		"messages": [
			{
				"id": "msg_u1",
				"sessionID": "ses_v2_001",
				"role": "user",
				"time": {"created": 1766452000000},
				"content": "Inspect go.mod and run build"
			},
			{
				"id": "msg_a1",
				"sessionID": "ses_v2_001",
				"role": "assistant",
				"model": "anthropic/claude-sonnet-4-5",
				"finishReason": "tool_calls",
				"time": {"created": 1766452001000, "completed": 1766452003500},
				"tokens": {"input": 300, "output": 80, "reasoning": 40, "cache": {"read": 1000, "write": 50}},
				"content": [
					{"type": "reasoning", "text": "Need to read go.mod and run go build."},
					{
						"type": "tool",
						"name": "read",
						"callID": "call_read_1",
						"status": "completed",
						"input": {"path": "go.mod"},
						"output": "module example.com/app",
						"time": {"start": 1766452001200},
						"durationMs": 350
					},
					{
						"type": "tool-call",
						"toolName": "bash",
						"toolCallId": "call_bash_2",
						"args": {"command": "go build ./..."},
						"time": {"start": 1766452002000}
					}
				]
			},
			{
				"id": "msg_t1",
				"sessionID": "ses_v2_001",
				"role": "tool",
				"time": {"created": 1766452003200},
				"content": [
					{
						"type": "tool-result",
						"toolCallId": "call_bash_2",
						"result": "build failed: missing dep",
						"isError": true,
						"time": {"end": 1766452003200}
					}
				]
			},
			{
				"id": "msg_a2",
				"sessionID": "ses_v2_001",
				"role": "assistant",
				"model": {"providerID": "anthropic", "id": "claude-sonnet-4-5"},
				"finish_reason": "stop",
				"time": {"created": 1766452004000, "completed": 1766452005000},
				"tokens": {"inputTokens": 400, "outputTokens": 25, "cacheRead": 1200},
				"content": [
					{"type": "output_text", "text": "Build failed due to a missing dependency."}
				]
			}
		]
	}`

	ev, err := ad.ParseHookStdin([]byte(payload))
	if err != nil {
		t.Fatalf("ParseHookStdin failed: %v", err)
	}
	res, err := ad.ParseTranscriptWithOptions(ev.TranscriptPath, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions failed: %v", err)
	}
	if len(res.Turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(res.Turns))
	}

	turn := res.Turns[0]
	if turn.UserInput != "Inspect go.mod and run build" {
		t.Fatalf("unexpected UserInput: %q", turn.UserInput)
	}
	if turn.FinalOutput != "Build failed due to a missing dependency." {
		t.Fatalf("unexpected FinalOutput: %q", turn.FinalOutput)
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLMCalls, got %d", len(turn.LLMCalls))
	}
	llm0 := turn.LLMCalls[0]
	if llm0.Provider != "anthropic" || llm0.Model != "claude-sonnet-4-5" {
		t.Fatalf("unexpected provider/model: %s / %s", llm0.Provider, llm0.Model)
	}
	if llm0.Reasoning != "Need to read go.mod and run go build." {
		t.Fatalf("unexpected reasoning: %q", llm0.Reasoning)
	}
	if llm0.Usage.Input != 1350 || llm0.Usage.Output != 120 || llm0.Usage.Reasoning != 40 || llm0.Usage.CacheRead != 1000 || llm0.Usage.CacheWrite != 50 {
		t.Fatalf("unexpected llm0 usage: %+v", llm0.Usage)
	}
	llm1 := turn.LLMCalls[1]
	if llm1.Provider != "anthropic" || llm1.Model != "claude-sonnet-4-5" {
		t.Fatalf("unexpected llm1 provider/model: %s / %s", llm1.Provider, llm1.Model)
	}
	if llm1.Usage.Input != 1600 || llm1.Usage.Output != 25 || llm1.Usage.CacheRead != 1200 {
		t.Fatalf("unexpected llm1 usage: %+v", llm1.Usage)
	}

	if len(turn.ToolCalls) != 2 {
		t.Fatalf("expected 2 ToolCalls, got %d", len(turn.ToolCalls))
	}
	tc0 := turn.ToolCalls[0]
	if tc0.CallID != "call_read_1" || tc0.Name != "read" || tc0.Result != "module example.com/app" || tc0.IsError {
		t.Fatalf("unexpected tc0: %+v", tc0)
	}
	if gotDur := tc0.EndTime.Sub(tc0.StartTime); gotDur != 350*time.Millisecond {
		t.Fatalf("tc0 duration = %v, want 350ms", gotDur)
	}
	tc1 := turn.ToolCalls[1]
	if tc1.CallID != "call_bash_2" || tc1.Name != "bash" || !tc1.IsError || tc1.Result != "build failed: missing dep" {
		t.Fatalf("unexpected tc1: %+v", tc1)
	}
	if gotDur := tc1.EndTime.Sub(tc1.StartTime); gotDur != 1200*time.Millisecond {
		t.Fatalf("tc1 duration = %v, want 1200ms", gotDur)
	}
}

func TestContextUsageAttachedOnlyToLatestTurn(t *testing.T) {
	snapDir := t.TempDir()
	ad := &Adapter{SnapshotDir: snapDir}

	nowMs := time.Now().UTC().Add(-10 * time.Second).UnixMilli()
	payload := map[string]any{
		"session_id":      "ses_ctx_1",
		"cwd":             "/repo/demo",
		"hook_event_name": "session.execution.succeeded",
		"messages": []any{
			map[string]any{
				"id":      "u1",
				"role":    "user",
				"time":    map[string]any{"created": nowMs},
				"content": "First question",
			},
			map[string]any{
				"id":       "a1",
				"role":     "assistant",
				"provider": "openai",
				"model":    "gpt-5",
				"finish":   "stop",
				"time":     map[string]any{"created": nowMs + 100, "completed": nowMs + 500},
				"content":  []any{map[string]any{"type": "text", "text": "First answer"}},
			},
			map[string]any{
				"id":      "u2",
				"role":    "user",
				"time":    map[string]any{"created": nowMs + 1000},
				"content": "Second question",
			},
			map[string]any{
				"id":       "a2",
				"role":     "assistant",
				"provider": "openai",
				"model":    "gpt-5",
				"finish":   "stop",
				"time":     map[string]any{"created": nowMs + 1100, "completed": nowMs + 1500},
				"content":  []any{map[string]any{"type": "text", "text": "Second answer"}},
			},
		},
		"context_usage": map[string]any{
			"prompt": map[string]any{
				"system": []any{
					map[string]any{"id": "base", "text": "You are OpenCode."},
					map[string]any{"id": "rules", "text": "Always run tests."},
				},
				"tools": []any{
					map[string]any{
						"name":        "bash",
						"description": "Run shell commands",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"command": map[string]any{"type": "string"}},
						},
					},
					map[string]any{
						"id":   "read",
						"text": `{"name":"read","description":"Read a file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}`,
					},
				},
			},
		},
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := ad.ParseHookStdin(raw)
	if err != nil {
		t.Fatalf("ParseHookStdin: %v", err)
	}
	res, err := ad.ParseTranscriptWithOptions(ev.TranscriptPath, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions: %v", err)
	}
	if len(res.Turns) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(res.Turns))
	}

	// Turn 1 must NOT have SystemPrompt or ToolDefinitions.
	if res.Turns[0].SystemPrompt != "" || len(res.Turns[0].ToolDefinitions) != 0 {
		t.Fatalf("turn 0 should not have context metadata, got sys=%q tools=%d", res.Turns[0].SystemPrompt, len(res.Turns[0].ToolDefinitions))
	}

	// Turn 2 (latest) MUST have SystemPrompt and both ToolDefinitions with schema.
	latest := res.Turns[1]
	wantSys := "You are OpenCode.\n\nAlways run tests."
	if latest.SystemPrompt != wantSys {
		t.Fatalf("latest SystemPrompt = %q, want %q", latest.SystemPrompt, wantSys)
	}
	if len(latest.ToolDefinitions) != 2 {
		t.Fatalf("expected 2 ToolDefinitions on latest turn, got %d", len(latest.ToolDefinitions))
	}
	if latest.ToolDefinitions[0].Name != "bash" || latest.ToolDefinitions[0].Description != "Run shell commands" || latest.ToolDefinitions[0].Parameters == nil {
		t.Fatalf("unexpected ToolDefinitions[0]: %+v", latest.ToolDefinitions[0])
	}
	if latest.ToolDefinitions[1].Name != "read" || latest.ToolDefinitions[1].Description != "Read a file" || latest.ToolDefinitions[1].Parameters == nil {
		t.Fatalf("unexpected ToolDefinitions[1]: %+v", latest.ToolDefinitions[1])
	}

	// Verify OTLP exporter emits gen_ai.system_instructions and gen_ai.tool.definitions only for Turn 2.
	cfg := config.Default()
	cfg.Endpoint = "http://127.0.0.1:4318"
	cfg.APIKey = "ts_test"
	exp, err := otlp.NewExporter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req, exported, _ := exp.BuildRequest(res.Turns)
	if exported != 2 {
		t.Fatalf("expected 2 exported turns, got %d", exported)
	}
	var sysCount, toolDefCount int
	for _, rs := range req.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				for _, kv := range sp.Attributes {
					if kv.Key == "gen_ai.system_instructions" {
						sysCount++
					}
					if kv.Key == "gen_ai.tool.definitions" {
						toolDefCount++
					}
				}
			}
		}
	}
	if sysCount != 1 || toolDefCount != 1 {
		t.Fatalf("expected gen_ai.system_instructions=1 and gen_ai.tool.definitions=1, got sys=%d tools=%d", sysCount, toolDefCount)
	}
}

func TestContextUsageDegradation(t *testing.T) {
	baseMsgs := []any{
		map[string]any{"id": "u1", "role": "user", "time": map[string]any{"created": 1766452000000}, "content": "hi"},
		map[string]any{"id": "a1", "role": "assistant", "finish": "stop", "time": map[string]any{"created": 1766452001000, "completed": 1766452002000}, "content": "hello"},
	}

	cases := []struct {
		name    string
		payload map[string]any
		wantLog string
	}{
		{
			name: "incompatible context_usage format",
			payload: map[string]any{
				"session_id":    "ses_deg_1",
				"messages":      baseMsgs,
				"context_usage": map[string]any{"unexpected_field": 42},
			},
			wantLog: "incompatible format",
		},
		{
			name: "oversized system_prompt",
			payload: map[string]any{
				"session_id":    "ses_deg_2",
				"messages":      baseMsgs,
				"system_prompt": strings.Repeat("x", maxSystemPromptBytes+10),
			},
			wantLog: "system_prompt exceeds size limit",
		},
		{
			name: "oversized tool_definitions",
			payload: map[string]any{
				"session_id": "ses_deg_3",
				"messages":   baseMsgs,
				"tool_definitions": []ir.ToolDefinition{
					{Name: "huge", Description: strings.Repeat("y", maxToolDefsBytes+10)},
				},
			},
			wantLog: "tool_definitions exceeds size limit",
		},
		{
			name: "plugin timeout diagnostics",
			payload: map[string]any{
				"session_id": "ses_deg_4",
				"messages":   baseMsgs,
				"diagnostics": map[string]any{
					"context_usage_status": "timeout",
					"context_usage_error":  "contextUsage timed out after 2500ms",
				},
			},
			wantLog: "contextUsage degraded",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ad := &Adapter{SnapshotDir: t.TempDir()}
			raw, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatal(err)
			}
			ev, err := ad.ParseHookStdin(raw)
			if err != nil {
				t.Fatalf("ParseHookStdin: %v", err)
			}
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
			res, err := ad.ParseTranscriptWithOptions(ev.TranscriptPath, agent.ParseOptions{
				IncludeUnfinalized: false,
				Logger:             logger,
			})
			if err != nil {
				t.Fatalf("ParseTranscriptWithOptions failed on degraded context: %v", err)
			}
			if len(res.Turns) != 1 {
				t.Fatalf("expected 1 normal turn despite context degradation, got %d", len(res.Turns))
			}
			if res.Turns[0].SystemPrompt != "" || len(res.Turns[0].ToolDefinitions) != 0 {
				t.Fatalf("expected degraded context to be empty, got sys=%q tools=%d", res.Turns[0].SystemPrompt, len(res.Turns[0].ToolDefinitions))
			}
			if !strings.Contains(logBuf.String(), tc.wantLog) {
				t.Fatalf("expected warning log containing %q, got %q", tc.wantLog, logBuf.String())
			}
		})
	}
}

func TestPluginRuntimeV2PaginationContextAndProjectFilter(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping TypeScript plugin runtime test")
	}

	tmp := t.TempDir()
	outDir := filepath.Join(tmp, "captured")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a tiny real executable as mock TRACESLICE_BIN so Node's spawn() works
	// identically on macOS, Linux, and Windows (Node 22+ rejects spawning .cmd without shell).
	mockBin := filepath.Join(tmp, "mock-traceslice")
	if runtime.GOOS == "windows" {
		mockBin += ".exe"
	}
	mockSrc := filepath.Join(tmp, "mock_capture.go")
	mockCode := `package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

func main() {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(1)
	}
	dir := os.Getenv("CAPTURE_DIR")
	name := fmt.Sprintf("%d-%d.json", time.Now().UnixNano(), os.Getpid())
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(mockSrc, []byte(mockCode), 0o644); err != nil {
		t.Fatal(err)
	}
	buildCmd := exec.Command("go", "build", "-o", mockBin, mockSrc)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build mock binary: %v\n%s", err, string(out))
	}

	ad := &Adapter{HomeDir: tmp}
	t.Setenv(EnvOpenCodeConfigDir, "")
	res, err := ad.Install(agent.InstallOptions{BinaryPath: mockBin, Scope: "global"})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}

	pluginURL := "file://" + filepath.ToSlash(res.ConfigPath)
	if runtime.GOOS == "windows" && !strings.HasPrefix(filepath.ToSlash(res.ConfigPath), "/") {
		pluginURL = "file:///" + filepath.ToSlash(res.ConfigPath)
	}

	harness := `
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import plugin from ` + agent.FormatJSStringLiteral(pluginURL) + `;

const captureDir = process.env.CAPTURE_DIR;

async function waitForFiles(count, timeoutMs = 6000) {
  const start = Date.now();
  while (Date.now() - start < timeoutMs) {
    const files = fs.readdirSync(captureDir).filter(f => f.endsWith(".json")).sort();
    if (files.length >= count) return files;
    await new Promise(r => setTimeout(r, 30));
  }
  throw new Error("timed out waiting for " + count + " captured payloads");
}

// 1. Test cross-project filtering + 3-page asc pagination + contextUsage includeText=true
const listCalls = [];
const contextCalls = [];
const events = [
  // Event from ANOTHER project -> must be filtered out!
  {
    directory: "/projects/other-repo",
    payload: { type: "session.execution.succeeded", data: { sessionID: "ses_other" } },
  },
  // Event from THIS project -> must paginate 3 pages and fetch contextUsage
  {
    directory: "/projects/my-repo",
    payload: { type: "session.execution.succeeded", data: { sessionID: "ses_ok" } },
  },
  // Event where contextUsage throws -> must degrade and still export
  {
    directory: "/projects/my-repo",
    payload: { type: "session.execution.succeeded", data: { sessionID: "ses_ctx_err" } },
  },
];

const cleanup1 = await plugin.setup({
  location: { directory: "/projects/my-repo" },
  event: {
    subscribe() {
      return (async function* () {
        for (const ev of events) yield ev;
      })();
    },
  },
  client: {
    session: {
      message: {
        async list(params) {
          listCalls.push(params);
          if (params.sessionID === "ses_ok") {
            if (!params.cursor) {
              assert.equal(params.order, "asc", "page 1 must pass order=asc");
              return { data: [{ id: "u1", role: "user", content: "hi" }], cursor: { next: "cur_2" } };
            }
            if (params.cursor === "cur_2") {
              assert.equal(params.order, undefined, "cursor page must NOT pass order");
              return { data: [{ id: "a1", role: "assistant", content: "step 1", finish: "tool_calls" }], cursor: { next: "cur_3" } };
            }
            if (params.cursor === "cur_3") {
              return { data: [{ id: "a2", role: "assistant", content: "done", finish: "stop" }], cursor: { next: null } };
            }
          }
          if (params.sessionID === "ses_ctx_err") {
            return { data: [{ id: "u1", role: "user", content: "q" }, { id: "a1", role: "assistant", content: "a", finish: "stop" }], cursor: { next: null } };
          }
          throw new Error("unexpected sessionID: " + params.sessionID);
        },
      },
    },
    experimental: {
      session: {
        async contextUsage(params) {
          contextCalls.push(params);
          assert.equal(params.includeText, true);
          if (params.sessionID === "ses_ctx_err") {
            throw new Error("experimental endpoint disabled");
          }
          return {
            prompt: {
              system: [{ id: "base", text: "System prompt from v2" }],
              tools: [{ name: "bash", description: "Run bash", inputSchema: { type: "object" } }],
            },
          };
        },
      },
    },
  },
});

const files = await waitForFiles(2);
cleanup1();

// Verify ses_other was NEVER queried!
assert.equal(listCalls.some(c => c.sessionID === "ses_other"), false, "other project event must be filtered out");

const payloads = files.map(f => JSON.parse(fs.readFileSync(path.join(captureDir, f), "utf8")));
const okPayload = payloads.find(p => p.session_id === "ses_ok");
assert.ok(okPayload, "missing ses_ok payload");
assert.equal(okPayload.messages.length, 3, "expected 3 paginated messages");
assert.deepEqual(okPayload.messages.map(m => m.id), ["u1", "a1", "a2"]);
assert.equal(okPayload.system_prompt, "System prompt from v2");
assert.equal(okPayload.tool_definitions.length, 1);
assert.equal(okPayload.tool_definitions[0].name, "bash");
assert.equal(okPayload.diagnostics.pages_fetched, 3);
assert.equal(okPayload.diagnostics.context_usage_status, "ok");

const errPayload = payloads.find(p => p.session_id === "ses_ctx_err");
assert.ok(errPayload, "missing ses_ctx_err payload");
assert.equal(errPayload.messages.length, 2);
assert.equal(errPayload.system_prompt, undefined);
assert.equal(errPayload.diagnostics.context_usage_status, "error");

// 2. Test contextUsage 2.5s timeout degradation (must still export normal trace)
const t0 = Date.now();
const cleanup2 = await plugin.setup({
  location: { directory: "/projects/my-repo" },
  event: {
    subscribe() {
      return (async function* () {
        yield { directory: "/projects/my-repo", payload: { type: "session.idle", data: { sessionID: "ses_timeout" } } };
      })();
    },
  },
  client: {
    session: {
      message: {
        async list() {
          return { data: [{ id: "u1", role: "user", content: "slow ctx" }, { id: "a1", role: "assistant", content: "ok", finish: "stop" }], cursor: { next: null } };
        },
      },
    },
    experimental: {
      session: {
        contextUsage() {
          return new Promise(() => {}); // hangs forever
        },
      },
    },
  },
});

const filesAfterTimeout = await waitForFiles(3, 6000);
cleanup2();
const elapsed = Date.now() - t0;
assert.ok(elapsed >= 2300 && elapsed < 5500, "timeout should trigger near 2.5s, got " + elapsed + "ms");
const timeoutPayload = filesAfterTimeout
  .map(f => JSON.parse(fs.readFileSync(path.join(captureDir, f), "utf8")))
  .find(p => p.session_id === "ses_timeout");
assert.ok(timeoutPayload, "missing ses_timeout payload");
assert.equal(timeoutPayload.messages.length, 2);
assert.equal(timeoutPayload.diagnostics.context_usage_status, "timeout");

// 3. Test real OpenCode v2.6+ server plugin ctx shape (API directly on ctx, using ctx.session.context + session.hook("context"))
// Also verifies that when session.hook("context") already cached metadata, a hanging experimental.session.contextUsage does NOT block export.
let contextHookFn = null;
let hookDisposed = false;
const tV26Start = Date.now();
const cleanup3 = await plugin.setup({
  location: { directory: "/projects/my-repo" },
  event: {
    subscribe() {
      return (async function* () {
        if (contextHookFn) {
          contextHookFn({
            sessionID: "ses_v26_ctx",
            system: [{ text: "You are OpenCode v2.6." }, { text: "Follow project rules." }],
            tools: {
              shell: {
                description: "Run shell command",
                input: { type: "object", properties: { command: { type: "string" } } },
              },
              read: {
                description: "Read file",
                input: { type: "object", properties: { path: { type: "string" } } },
              },
            },
          });
        }
        yield {
          type: "session.execution.succeeded",
          location: { directory: "/projects/my-repo" },
          data: { sessionID: "ses_v26_ctx" },
        };
      })();
    },
  },
  session: {
    async hook(name, fn) {
      if (name === "context") {
        contextHookFn = fn;
      }
      return { dispose() { hookDisposed = true; } };
    },
    async context(params) {
      assert.equal(params.sessionID, "ses_v26_ctx");
      return [
        { id: "msg_u1", type: "user", text: "hi", time: { created: 1798025663861 } },
        {
          id: "msg_a1",
          type: "assistant",
          model: { id: "deepseek-flash", providerID: "deepseek" },
          finish: "stop",
          time: { created: 1798025663867, completed: 1798025664942 },
          content: [{ type: "text", text: "Hello!" }],
        },
      ];
    },
  },
  experimental: {
    session: {
      contextUsage() {
        return new Promise(() => {}); // hangs forever - must NOT be awaited when hook cache is populated
      },
    },
  },
});

const filesAfterV26 = await waitForFiles(4);
cleanup3();
const v26Elapsed = Date.now() - tV26Start;
assert.ok(v26Elapsed < 1500, "cached hook context must bypass slow experimental contextUsage, got " + v26Elapsed + "ms");
assert.equal(hookDisposed, true, "context hook must be disposed on cleanup");
const v26Payload = filesAfterV26
  .map(f => JSON.parse(fs.readFileSync(path.join(captureDir, f), "utf8")))
  .find(p => p.session_id === "ses_v26_ctx");
assert.ok(v26Payload, "missing ses_v26_ctx payload");
assert.equal(v26Payload.messages.length, 2);
assert.equal(v26Payload.diagnostics.api_mode, "v2-context");
assert.equal(v26Payload.diagnostics.context_usage_status, "ok");
assert.equal(v26Payload.system_prompt, "You are OpenCode v2.6.\n\nFollow project rules.");
assert.equal(v26Payload.tool_definitions.length, 2);
assert.equal(v26Payload.tool_definitions[0].name, "shell");
assert.deepEqual(v26Payload.tool_definitions[0].parameters, { type: "object", properties: { command: { type: "string" } } });

// 4. Test OpenCode App multi-location scenario: event has NO directory field;
// wrong-directory plugin instance must skip via session.get().directory so only the owning instance exports.
let wrongDirContextCalls = 0;
const cleanup4Wrong = await plugin.setup({
  location: { directory: "/Users/me" },
  event: {
    subscribe() {
      return (async function* () {
        yield { type: "session.execution.succeeded", data: { sessionID: "ses_app_multi" } };
      })();
    },
  },
  session: {
    async get() {
      return { id: "ses_app_multi", directory: "/projects/my-repo" };
    },
    async context() {
      wrongDirContextCalls++;
      return [
        { id: "u1", type: "user", text: "hi" },
        { id: "a1", type: "assistant", finish: "stop", content: [{ type: "text", text: "ok" }] },
      ];
    },
  },
});

await new Promise((r) => setTimeout(r, 150));
cleanup4Wrong();
assert.equal(wrongDirContextCalls, 0, "wrong-directory instance must skip export when session.get().directory mismatches");
`
	harnessPath := filepath.Join(tmp, "harness.mjs")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(nodeBin, harnessPath)
	cmd.Env = append(os.Environ(), "CAPTURE_DIR="+outDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node plugin runtime harness failed: %v\noutput:\n%s", err, string(out))
	}
}

func TestOpenCodeV26ToolTimingAndStateContent(t *testing.T) {
	snapDir := t.TempDir()
	ad := &Adapter{SnapshotDir: snapDir}

	payload := `{
		"session_id": "ses_v26_timing",
		"cwd": "/repo/project",
		"hook_event_name": "session.execution.succeeded",
		"messages": [
			{
				"id": "msg_u1",
				"type": "user",
				"text": "list files",
				"time": {"created": 1798026151100}
			},
			{
				"id": "msg_a1",
				"type": "assistant",
				"model": {"id": "deepseek-flash", "providerID": "deepseek"},
				"finish": "tool-calls",
				"time": {"created": 1798026151142, "firstToken": 1798026151834, "streamed": 1798026152162, "completed": 1798026152202},
				"content": [
					{
						"type": "tool",
						"id": "call_shell_1",
						"name": "shell",
						"time": {"created": 1798026151937, "ran": 1798026152159, "completed": 1798026152193},
						"state": {
							"status": "completed",
							"input": {"command": "ls"},
							"content": [{"type": "text", "text": "README.md\ngo.mod"}]
						}
					}
				]
			},
			{
				"id": "msg_a2",
				"type": "assistant",
				"model": {"id": "deepseek-flash", "providerID": "deepseek"},
				"finish": "stop",
				"time": {"created": 1798026152210, "completed": 1798026152500},
				"content": [{"type": "text", "text": "Done"}]
			}
		]
	}`

	ev, err := ad.ParseHookStdin([]byte(payload))
	if err != nil {
		t.Fatalf("ParseHookStdin: %v", err)
	}
	res, err := ad.ParseTranscriptWithOptions(ev.TranscriptPath, agent.ParseOptions{})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions: %v", err)
	}
	if len(res.Turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(res.Turns))
	}
	if len(res.Turns[0].ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(res.Turns[0].ToolCalls))
	}
	tc := res.Turns[0].ToolCalls[0]
	if gotDur := tc.EndTime.Sub(tc.StartTime); gotDur != 34*time.Millisecond {
		t.Fatalf("tool duration = %v, want 34ms (ran->completed)", gotDur)
	}
	if tc.Result != "README.md\ngo.mod" {
		t.Fatalf("tool result = %q, want %q", tc.Result, "README.md\ngo.mod")
	}
}

func TestMalformedContextMetadataDoesNotBlockExport(t *testing.T) {
	snapDir := t.TempDir()
	ad := &Adapter{SnapshotDir: snapDir}

	payload := `{
		"session_id": "ses_malformed_ctx",
		"cwd": "/repo/project",
		"hook_event_name": "session.execution.succeeded",
		"system_prompt": {"unexpected": "object"},
		"tool_definitions": "not-an-array",
		"messages": [
			{"id": "u1", "type": "user", "text": "hello", "time": {"created": 1798026151100}},
			{"id": "a1", "type": "assistant", "finish": "stop", "time": {"created": 1798026151150, "completed": 1798026151500}, "content": [{"type": "text", "text": "hi"}]}
		]
	}`

	ev, err := ad.ParseHookStdin([]byte(payload))
	if err != nil {
		t.Fatalf("ParseHookStdin should not fail on malformed optional context metadata: %v", err)
	}
	res, err := ad.ParseTranscriptWithOptions(ev.TranscriptPath, agent.ParseOptions{})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions should not fail on malformed optional context metadata: %v", err)
	}
	if len(res.Turns) != 1 || res.Turns[0].FinalOutput != "hi" {
		t.Fatalf("expected 1 normal turn despite malformed context metadata, got %+v", res.Turns)
	}
	if res.Turns[0].SystemPrompt != "" || len(res.Turns[0].ToolDefinitions) != 0 {
		t.Fatalf("expected malformed context metadata to degrade to empty, got sys=%q tools=%d", res.Turns[0].SystemPrompt, len(res.Turns[0].ToolDefinitions))
	}
}
