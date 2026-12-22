package zcode

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

func TestInstallCheckUninstallRealZCodeConfigSchema(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".zcode", "cli")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"plugins":{"enabled":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := NewWithHome(home)
	opts := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}

	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if res.ConfigPath != cfgPath {
		t.Fatalf("expected config path %s, got %s", cfgPath, res.ConfigPath)
	}
	if chk := ad.Check(opts); !chk.Installed {
		t.Fatalf("expected Installed=true, got %+v", chk)
	}

	// Verify real ZCode schema: hooks.enabled=true, hooks.events.Stop[0].hooks[0].type == "process"
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed["plugins"]; !ok {
		t.Fatalf("existing plugins config lost: %s", string(raw))
	}
	hooksMap := parsed["hooks"].(map[string]any)
	if enabled, _ := hooksMap["enabled"].(bool); !enabled {
		t.Fatalf("expected hooks.enabled=true: %s", string(raw))
	}
	eventsMap := hooksMap["events"].(map[string]any)
	stopJSON, _ := json.Marshal(eventsMap["Stop"])
	if !strings.Contains(string(stopJSON), `"type":"process"`) || !strings.Contains(string(stopJSON), `"args":["hook","zcode"]`) {
		t.Fatalf("unexpected ZCode Stop hook format: %s", string(stopJSON))
	}

	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if chk := ad.Check(opts); chk.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}
}

func TestInstallUninstallPreservesThirdPartyHooksAndUnknownFields(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".zcode", "cli")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.json")
	orig := `{
  "plugins": {"enabled": true},
  "hooks": {
    "enabled": true,
    "events": {
      "PreToolUse": [
        {
          "matcher": "Bash",
          "hooks": [
            {"type": "process", "command": "/opt/guard", "args": ["--strict"], "timeoutMs": 5000}
          ]
        }
      ],
      "Stop": [
        {
          "matcher": ".*",
          "description": "third-party stop hook",
          "hooks": [
            {
              "type": "process",
              "command": "/opt/third-party-stop",
              "args": ["--notify"],
              "timeoutMs": 10000,
              "cwd": "/tmp",
              "env": {"MODE": "prod"},
              "x_custom": true
            }
          ]
        }
      ]
    }
  }
}`
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := NewWithHome(home)
	opts1 := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}
	opts2 := agent.InstallOptions{BinaryPath: "/opt/bin/traceslice-agent-tracing", Scope: "global"}

	if _, err := ad.Install(opts1); err != nil {
		t.Fatalf("Install #1: %v", err)
	}
	if _, err := ad.Install(opts2); err != nil {
		t.Fatalf("Install #2: %v", err)
	}
	if chk := ad.Check(opts2); !chk.Installed {
		t.Fatalf("expected Installed=true, got %+v", chk)
	}

	afterInstallRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var afterInstall map[string]any
	decInstall := json.NewDecoder(bytes.NewReader(afterInstallRaw))
	decInstall.UseNumber()
	if err := decInstall.Decode(&afterInstall); err != nil {
		t.Fatal(err)
	}
	stopGroups := afterInstall["hooks"].(map[string]any)["events"].(map[string]any)["Stop"].([]any)
	if len(stopGroups) != 2 {
		t.Fatalf("expected 2 Stop groups after repeated Install, got %d: %s", len(stopGroups), string(afterInstallRaw))
	}

	if err := ad.Uninstall(opts2); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if chk := ad.Check(opts2); chk.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}

	afterUninstallRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var got, want map[string]any
	decGot := json.NewDecoder(bytes.NewReader(afterUninstallRaw))
	decGot.UseNumber()
	if err := decGot.Decode(&got); err != nil {
		t.Fatal(err)
	}
	decWant := json.NewDecoder(bytes.NewReader([]byte(orig)))
	decWant.UseNumber()
	if err := decWant.Decode(&want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("config.json after Uninstall mismatch:\ngot:  %s\nwant: %s", string(afterUninstallRaw), orig)
	}
}

func TestParseModelIORollout(t *testing.T) {
	rollout := strings.Join([]string{
		`{"type":"model_io","sessionId":"sess_1","turnId":"turn_1","traceId":"tr_1","requestId":"req_1","querySource":"main_turn","startedAt":"2026-12-21T10:00:00.000Z","completedAt":"2026-12-21T10:00:02.500Z","durationMs":2500,"model":{"modelId":"GLM-5.3","providerId":"account:bigmodel"},"request":{"messages":[{"role":"system","content":"You are ZCode."},{"role":"user","content":"check tests"}]},"response":{"responseId":"resp_1","modelId":"GLM-5.3","finishReason":"tool-calls","text":"Running tests.","reasoningText":"Let me run go test","toolCalls":[{"id":"call_1","name":"Bash","input":{"command":"go test ./..."}}],"usage":{"inputTokens":2000,"outputTokens":100,"totalTokens":2100,"cacheReadTokens":1500,"cacheWriteTokens":0}}}`,
		`{"type":"model_io","sessionId":"sess_1","turnId":"turn_1","traceId":"tr_1","requestId":"req_2","querySource":"main_turn","startedAt":"2026-12-21T10:00:04.000Z","completedAt":"2026-12-21T10:00:05.000Z","durationMs":1000,"model":{"modelId":"GLM-5.3","providerId":"account:bigmodel"},"request":{"messages":[{"role":"system","content":"You are ZCode."},{"role":"user","content":"check tests"},{"role":"assistant","content":"Running tests."},{"role":"tool","toolCallId":"call_1","toolName":"Bash","isError":false,"content":"ok all packages"}]},"response":{"responseId":"resp_2","modelId":"GLM-5.3","finishReason":"stop","text":"All tests passed.","usage":{"inputTokens":2200,"outputTokens":40,"totalTokens":2240,"cacheReadTokens":1800}}}`,
		`{"type":"model_io","sessionId":"sess_1","turnId":"turn_1","traceId":"tr_1","requestId":"req_title","querySource":"session_title","startedAt":"2026-12-21T10:00:06.000Z","completedAt":"2026-12-21T10:00:07.000Z","model":{"modelId":"GLM-5.3"},"request":{"messages":[{"role":"user","content":"generate title"}]},"response":{"finishReason":"stop","text":"Test Check Session"}}`,
		`{"type":"model_io","sessionId":"sess_1","turnId":"turn_2","traceId":"tr_2","requestId":"req_3","querySource":"main_turn","startedAt":"2026-12-21T10:01:00.000Z","completedAt":"2026-12-21T10:01:01.000Z","durationMs":1000,"model":{"modelId":"GLM-5.3","providerId":"account:bigmodel"},"request":{"messages":[{"role":"user","content":"follow up"}]},"response":{"responseId":"resp_3","modelId":"GLM-5.3","finishReason":"stop","text":"Done."}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "model-io-sess_1.jsonl")
	if err := os.WriteFile(p, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(turns))
	}
	turn := turns[0]
	if turn.Name != "zcode.turn #1" || turn.Metadata["zcode.turn_number"] != "1" || turn.Metadata["zcode_trace_id"] != "tr_1" {
		t.Fatalf("unexpected turn 0 name/meta: name=%q meta=%v", turn.Name, turn.Metadata)
	}
	if turns[1].Name != "zcode.turn #2" || turns[1].Metadata["zcode.turn_number"] != "2" || turns[1].Metadata["zcode_trace_id"] != "tr_2" {
		t.Fatalf("unexpected turn 1 name/meta: name=%q meta=%v", turns[1].Name, turns[1].Metadata)
	}
	if turn.SessionID != "sess_1" || turn.TurnID != "turn_1" || turn.UserInput != "check tests" || turn.FinalOutput != "All tests passed." {
		t.Fatalf("unexpected turn: %+v", turn)
	}
	if turn.SystemPrompt != "You are ZCode." {
		t.Fatalf("expected system prompt, got %q", turn.SystemPrompt)
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLM calls (session_title skipped), got %d", len(turn.LLMCalls))
	}
	if turn.LLMCalls[0].Provider != "zhipu" || turn.LLMCalls[0].FinishReason != "tool_calls" || turn.LLMCalls[0].Usage.Input != 2000 || turn.LLMCalls[0].Usage.CacheRead != 1500 {
		t.Fatalf("unexpected llm[0]: %+v", turn.LLMCalls[0])
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Name != "Bash" || turn.ToolCalls[0].Result != "ok all packages" || turn.ToolCalls[0].IsError {
		t.Fatalf("unexpected tool calls: %+v", turn.ToolCalls)
	}
	// Tool call should have StartTime=10:00:02.500Z and EndTime=10:00:04.000Z (1.5s)
	if d := turn.ToolCalls[0].EndTime.Sub(turn.ToolCalls[0].StartTime).Milliseconds(); d != 1500 {
		t.Fatalf("expected tool duration 1500ms, got %dms", d)
	}
}

func TestParseModelIOExtractsToolDefinitionsAndBodySystemFallback(t *testing.T) {
	rollout := strings.Join([]string{
		`{"type":"model_io","sessionId":"sess_tools","turnId":"turn_1","requestId":"req_1","querySource":"main_turn","startedAt":"2026-12-21T10:00:00Z","completedAt":"2026-12-21T10:00:01Z","model":{"modelId":"GLM-5.3","providerId":"zhipu"},"request":{"toolNames":["Bash","Read","ExtraTool"],"body":{"system":[{"type":"text","text":"You are ZCode."}],"tools":[{"name":"Bash","description":"Run shell command","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}},{"name":"Read","description":"Read file","input_schema":{"type":"object"}}]},"messages":[{"role":"user","content":"hello"}]},"response":{"responseId":"resp_1","finishReason":"stop","text":"hi"}}`,
		`{"type":"model_io","sessionId":"sess_tools","turnId":"turn_2","requestId":"req_2","querySource":"main_turn","startedAt":"2026-12-21T10:01:00Z","completedAt":"2026-12-21T10:01:01Z","model":{"modelId":"GLM-5.3","providerId":"zhipu"},"request":{"toolNames":["Bash","Write"],"messages":[{"role":"user","content":"second"}]},"response":{"responseId":"resp_2","finishReason":"stop","text":"done"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "model-io-tools.jsonl")
	if err := os.WriteFile(p, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(turns))
	}

	t0 := turns[0]
	if t0.SystemPrompt != "You are ZCode." {
		t.Fatalf("expected body.system fallback, got %q", t0.SystemPrompt)
	}
	if len(t0.LLMCalls) != 1 || len(t0.LLMCalls[0].ToolDefinitions) != 3 {
		t.Fatalf("expected 3 tool defs (2 body + 1 extra toolName), got %+v", t0.LLMCalls[0].ToolDefinitions)
	}
	if t0.LLMCalls[0].ToolDefinitions[0].Name != "Bash" || t0.LLMCalls[0].ToolDefinitions[0].Description != "Run shell command" || t0.LLMCalls[0].ToolDefinitions[0].Parameters == nil {
		t.Fatalf("unexpected Bash tool def: %+v", t0.LLMCalls[0].ToolDefinitions[0])
	}
	if t0.LLMCalls[0].ToolDefinitions[2].Name != "ExtraTool" {
		t.Fatalf("expected ExtraTool from toolNames, got %+v", t0.LLMCalls[0].ToolDefinitions[2])
	}
	if len(t0.ToolDefinitions) != 3 {
		t.Fatalf("expected 3 turn tool defs, got %d", len(t0.ToolDefinitions))
	}

	t1 := turns[1]
	if len(t1.LLMCalls) != 1 || len(t1.LLMCalls[0].ToolDefinitions) != 2 || t1.LLMCalls[0].ToolDefinitions[1].Name != "Write" {
		t.Fatalf("expected fallback to toolNames when body.tools absent, got %+v", t1.LLMCalls[0].ToolDefinitions)
	}
}
