package hermes

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/otlp"
)

func TestInstallCheckUninstallGlobalAndProfile(t *testing.T) {
	home := t.TempDir()
	// Pre-populate an existing Hermes config.yaml with unrelated settings and disabled entry.
	cfgPath := filepath.Join(home, ".hermes", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	initialCfg := `model:
  default: anthropic/claude-sonnet-4
plugins:
  enabled:
    - security-guidance
  disabled:
    - traceslice-tracing
`
	if err := os.WriteFile(cfgPath, []byte(initialCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := &Adapter{HomeDir: home}
	opts := agent.InstallOptions{
		BinaryPath: "/usr/local/bin/traceslice-agent-tracing",
		Scope:      "global",
	}

	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if !strings.HasSuffix(res.ConfigPath, filepath.Join(".hermes", "plugins", "traceslice-tracing", "__init__.py")) {
		t.Fatalf("unexpected ConfigPath: %s", res.ConfigPath)
	}

	chk := ad.Check(opts)
	if !chk.Installed {
		t.Fatalf("Check after Install = false: %s", chk.Detail)
	}

	// Verify config.yaml preserved existing keys, added traceslice-tracing to enabled, and removed it from disabled.
	cfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfgStr := string(cfgBytes)
	if !strings.Contains(cfgStr, "claude-sonnet-4") || !strings.Contains(cfgStr, "security-guidance") {
		t.Fatalf("existing config keys were lost:\n%s", cfgStr)
	}
	if !strings.Contains(cfgStr, "traceslice-tracing") {
		t.Fatalf("traceslice-tracing missing from config.yaml:\n%s", cfgStr)
	}
	if strings.Contains(cfgStr, "disabled:") {
		t.Fatalf("expected traceslice-tracing to be removed from plugins.disabled:\n%s", cfgStr)
	}

	// Uninstall should clean up managed files and remove traceslice-tracing from plugins.enabled while preserving security-guidance.
	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if chk2 := ad.Check(opts); chk2.Installed {
		t.Fatalf("Check after Uninstall = true")
	}
	cfgBytes2, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfgStr2 := string(cfgBytes2)
	if strings.Contains(cfgStr2, "traceslice-tracing") {
		t.Fatalf("traceslice-tracing still present in config.yaml after Uninstall:\n%s", cfgStr2)
	}
	if !strings.Contains(cfgStr2, "security-guidance") {
		t.Fatalf("unrelated enabled plugin removed on Uninstall:\n%s", cfgStr2)
	}

	// Profile-scoped install
	profOpts := agent.InstallOptions{
		BinaryPath: "/usr/local/bin/traceslice-agent-tracing",
		Scope:      "global",
		Profile:    "work",
	}
	profRes, err := ad.Install(profOpts)
	if err != nil {
		t.Fatalf("Profile Install failed: %v", err)
	}
	if !strings.Contains(profRes.ConfigPath, filepath.Join("profiles", "work", "plugins", "traceslice-tracing")) {
		t.Fatalf("unexpected profile ConfigPath: %s", profRes.ConfigPath)
	}
	if chkP := ad.Check(profOpts); !chkP.Installed {
		t.Fatalf("Profile Check failed: %s", chkP.Detail)
	}
}

func TestParseHookStdinAndTranscriptWithOTLP(t *testing.T) {
	tmp := t.TempDir()
	ad := &Adapter{SnapshotDir: filepath.Join(tmp, "snapshots")}

	now := float64(time.Now().Unix())
	payload := map[string]any{
		"schema_version":   1,
		"agent":            "hermes-cli",
		"agent_version":    "1.2.3",
		"session_id":       "sess-hermes-001",
		"turn_id":          "turn-001",
		"cwd":              "/tmp/demo",
		"platform":         "cli",
		"started_at":       now - 3.0,
		"ended_at":         now,
		"user_input":       "Check the weather and load skill",
		"final_output":     "Done checking!",
		"system_prompt":    "You are Hermes, a helpful AI agent.",
		"reasoning_effort": "high",
		"tool_definitions": []map[string]any{
			{
				"name":        "terminal",
				"description": "Run shell commands",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
			},
			{
				"name":        "skill_view",
				"description": "Load a skill",
			},
		},
		"llm_calls": []map[string]any{
			{
				"id":             "api-req-1",
				"api_call_count": 1,
				"provider":       "anthropic",
				"model":          "claude-sonnet-4",
				"response_model": "claude-sonnet-4-20250514",
				"api_mode":       "anthropic_messages",
				"started_at":     now - 2.9,
				"ended_at":       now - 1.5,
				"input":          []map[string]any{{"role": "user", "content": "Check the weather and load skill"}},
				"output": []map[string]any{{
					"role":      "assistant",
					"reasoning": "I should view the weather skill first.",
					"tool_calls": []map[string]any{{
						"id":        "call_1",
						"name":      "skill_view",
						"arguments": `{"name":"weather-check"}`,
					}},
				}},
				"usage": map[string]any{
					"input_tokens":       100,
					"cache_read_tokens":  400,
					"cache_write_tokens": 50,
					"prompt_tokens":      550,
					"output_tokens":      80,
					"reasoning_tokens":   20,
					"total_tokens":       630,
				},
				"finish_reason": "tool_calls",
				"reasoning":     "I should view the weather skill first.",
			},
			{
				"id":             "api-req-2",
				"api_call_count": 2,
				"provider":       "anthropic",
				"model":          "claude-sonnet-4",
				"started_at":     now - 1.0,
				"ended_at":       now - 0.1,
				"input": []map[string]any{
					{"role": "user", "content": "Check the weather and load skill"},
					{"role": "tool", "tool_call_id": "call_1", "content": "Skill loaded"},
				},
				"output": []map[string]any{{"role": "assistant", "content": "Done checking!"}},
				"usage": map[string]any{
					"input_tokens":      200,
					"cache_read_tokens": 300,
					"output_tokens":     40,
				},
				"finish_reason": "stop",
			},
		},
		"tool_calls": []map[string]any{
			{
				"call_id":    "call_1",
				"name":       "skill_view",
				"arguments":  `{"name":"weather-check"}`,
				"result":     "Skill loaded",
				"is_error":   false,
				"started_at": now - 1.4,
				"ended_at":   now - 1.1,
			},
		},
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := ad.ParseHookStdin(raw)
	if err != nil {
		t.Fatalf("ParseHookStdin failed: %v", err)
	}
	if ev.SessionID != "sess-hermes-001" || ev.TurnID != "turn-001" {
		t.Fatalf("unexpected HookEvent: %+v", ev)
	}

	resolved, err := ad.ResolveTranscript(agent.HookEvent{})
	if err != nil {
		t.Fatalf("ResolveTranscript failed: %v", err)
	}
	if resolved != ev.TranscriptPath {
		t.Fatalf("ResolveTranscript = %s, want %s", resolved, ev.TranscriptPath)
	}

	res, err := ad.ParseTranscriptWithOptions(ev.TranscriptPath, agent.ParseOptions{})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions failed: %v", err)
	}
	if len(res.Turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(res.Turns))
	}

	turn := res.Turns[0]
	if turn.AgentName != "hermes-cli" || turn.AgentVersion != "1.2.3" {
		t.Fatalf("unexpected agent identity: %s %s", turn.AgentName, turn.AgentVersion)
	}
	if turn.Name != "hermes-cli.turn #1" {
		t.Fatalf("unexpected root span name: %q, want %q", turn.Name, "hermes-cli.turn #1")
	}
	if turn.Metadata["hermes-cli.turn_number"] != "1" {
		t.Fatalf("unexpected turn_number metadata: %+v", turn.Metadata)
	}
	if turn.SystemPrompt != "You are Hermes, a helpful AI agent." {
		t.Fatalf("unexpected SystemPrompt: %q", turn.SystemPrompt)
	}
	if len(turn.ToolDefinitions) != 2 || turn.ToolDefinitions[0].Name != "terminal" {
		t.Fatalf("unexpected ToolDefinitions: %+v", turn.ToolDefinitions)
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLMCalls, got %d", len(turn.LLMCalls))
	}
	// Call 1: prompt_tokens=550 inclusive
	if turn.LLMCalls[0].Usage.Input != 550 || turn.LLMCalls[0].Usage.CacheRead != 400 || turn.LLMCalls[0].Usage.CacheWrite != 50 || turn.LLMCalls[0].Usage.Reasoning != 20 {
		t.Fatalf("unexpected Call 1 usage: %+v", turn.LLMCalls[0].Usage)
	}
	// Call 2: prompt_tokens omitted, computed as 200+300=500 inclusive
	if turn.LLMCalls[1].Usage.Input != 500 || turn.LLMCalls[1].Usage.Total != 540 {
		t.Fatalf("unexpected Call 2 usage: %+v", turn.LLMCalls[1].Usage)
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].SkillName != "weather-check" {
		t.Fatalf("unexpected ToolCalls: %+v", turn.ToolCalls)
	}

	// Verify OTLP export carries gen_ai.system_instructions and gen_ai.tool.definitions.
	cfg := config.Default()
	cfg.Endpoint = "http://127.0.0.1:4318"
	cfg.APIKey = "ts_write_test"
	exp, err := otlp.NewExporter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req, exported, skipped := exp.BuildRequest(res.Turns)
	if exported != 1 || skipped != 0 {
		t.Fatalf("BuildRequest exported=%d skipped=%d", exported, skipped)
	}
	spans := req.ResourceSpans[0].ScopeSpans[0].Spans
	// 1 root + 2 LLM + 1 Tool = 4 spans
	if len(spans) != 4 {
		t.Fatalf("expected 4 spans, got %d", len(spans))
	}
	var foundSysPrompt, foundToolDefs bool
	for _, sp := range spans {
		for _, attr := range sp.Attributes {
			if attr.Key == "gen_ai.system_instructions" && strings.Contains(attr.Value.GetStringValue(), "You are Hermes") {
				foundSysPrompt = true
			}
			if attr.Key == "gen_ai.tool.definitions" && strings.Contains(attr.Value.GetStringValue(), `"terminal"`) {
				foundToolDefs = true
			}
		}
	}
	if !foundSysPrompt {
		t.Fatal("expected gen_ai.system_instructions in OTLP spans")
	}
	if !foundToolDefs {
		t.Fatal("expected gen_ai.tool.definitions in OTLP spans")
	}
}
