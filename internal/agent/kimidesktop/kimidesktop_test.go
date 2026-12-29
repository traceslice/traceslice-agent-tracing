package kimidesktop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

func TestInstallCheckUninstallAndConfigIsolation(t *testing.T) {
	t.Setenv(EnvKimiDesktopDir, "")
	home := t.TempDir()
	ad := NewWithHome(home)

	opts := agent.InstallOptions{
		BinaryPath: "/usr/local/bin/traceslice-agent-tracing",
		Scope:      "global",
	}

	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if !strings.Contains(filepath.ToSlash(res.ConfigPath), "kimi-desktop/daimon-share/daimon/runtime/kimi-code/home/config.toml") {
		t.Fatalf("unexpected ConfigPath: %s", res.ConfigPath)
	}

	data, err := os.ReadFile(res.ConfigPath)
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	if !strings.Contains(string(data), "hook kimi-desktop") {
		t.Fatalf("config.toml missing 'hook kimi-desktop':\n%s", string(data))
	}

	if chk := ad.Check(opts); !chk.Installed {
		t.Fatalf("Check after Install: Installed=false (%s)", chk.Detail)
	}
	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if chk := ad.Check(opts); chk.Installed {
		t.Fatalf("Check after Uninstall: expected Installed=false")
	}
}

func TestParseHookStdinCamelCaseAndNumericTurnID(t *testing.T) {
	ad := New()
	payload := []byte(`{"hookEventName":"Stop","sessionId":"conv-abc","turnId":1,"cwd":"/tmp/proj","transcriptPath":"/tmp/wire.jsonl"}`)
	ev, err := ad.ParseHookStdin(payload)
	if err != nil {
		t.Fatalf("ParseHookStdin failed: %v", err)
	}
	if ev.SessionID != "conv-abc" || ev.TurnID != "1" || ev.TranscriptPath != "/tmp/wire.jsonl" || ev.CWD != "/tmp/proj" || ev.EventName != "Stop" {
		t.Fatalf("unexpected HookEvent: %+v", ev)
	}
}

func TestParseWireV15TranscriptAndSkipInternalSessions(t *testing.T) {
	home := t.TempDir()
	ad := NewWithHome(home)

	// Create a normal conversation session and an internal ctitle session.
	sessionsRoot := filepath.Join(defaultKimiDesktopHome(home, false), "sessions", "wd_proj_123")

	convDir := filepath.Join(sessionsRoot, "conv-test123")
	convWire := filepath.Join(convDir, "agents", "main", "wire.jsonl")
	if err := os.MkdirAll(filepath.Dir(convWire), 0o755); err != nil {
		t.Fatal(err)
	}
	stateJSON := `{"id":"conv-test123","cwd":"/Users/test/proj","custom":{"sessionKind":"conversation"}}`
	if err := os.WriteFile(filepath.Join(convDir, "state.json"), []byte(stateJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	wireLines := strings.Join([]string{
		`{"type":"metadata","protocol_version":"1.5","created_at":1798025843000}`,
		`{"type":"profile.bind","agentId":"main","modelAlias":"k3d2-flash","thinkingEffort":"high","systemPrompt":"You are Kimi Work.","time":1798025843100}`,
		`{"type":"turn.prompt","agentId":"main","input":[{"type":"text","text":"<meta awareness=\"low\" timestamp=\"2026-12-23 19:37\" />\nInspect project"}],"promptId":"msg_1","turnId":0,"time":1798025843770}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"step.begin","uuid":"s1","turnId":"0","step":1},"time":1798025843785}`,
		`{"type":"llm.tools_snapshot","agentId":"main","tools":[{"name":"Bash","description":"Run shell command","parameters":{"type":"object"}},{"name":"Read","description":"Read a file","parameters":{"type":"object"}}],"time":1798025843790}`,
		`{"type":"usage.record","agentId":"main","model":"k3d2-flash","usage":{"inputOther":137,"output":306,"inputCacheRead":19239,"inputCacheCreation":0},"usageScope":"turn","time":1798025845000}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"content.part","uuid":"p1","turnId":"0","step":1,"part":{"type":"think","think":"Let me list files."}},"time":1798025845010}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"tool.call","uuid":"tc1","turnId":"0","step":1,"toolCallId":"tool_1","name":"Bash","args":{"command":"ls"},"argsRaw":"{\"command\":\"ls\"}"},"time":1798025845020}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"tool.result","parentUuid":"tc1","toolCallId":"tool_1","result":{"output":"README.md\ngo.mod","durationMs":150}},"time":1798025845200}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"step.end","uuid":"s1","turnId":"0","step":1,"finishReason":"tool_use","rawFinishReason":"tool_calls","model":"k3d2-flash","provider":"openai","usage":{"inputOther":137,"output":306,"inputCacheRead":19239,"inputCacheCreation":0}},"time":1798025845210}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"step.begin","uuid":"s2","turnId":"0","step":2},"time":1798025845220}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"content.part","uuid":"p2","turnId":"0","step":2,"part":{"type":"text","text":"This is a Go project."}},"time":1798025846000}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"step.end","uuid":"s2","turnId":"0","step":2,"finishReason":"end_turn","rawFinishReason":"stop","model":"k3d2-flash","provider":"openai","usage":{"inputOther":200,"output":50,"inputCacheRead":19500,"inputCacheCreation":0}},"time":1798025846010}`,
		`{"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed","replyModel":{"provider":"openai","model":"k3d2-flash"},"time":1798025846020}`,
		`{"type":"prompt.completed","agentId":"main","promptId":"msg_1","reason":"completed","time":1798025846025}`,
	}, "\n") + "\n"
	if err := os.WriteFile(convWire, []byte(wireLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// Internal ctitle session that should be skipped.
	ctitleDir := filepath.Join(sessionsRoot, "ctitle-01a2")
	ctitleWire := filepath.Join(ctitleDir, "agents", "main", "wire.jsonl")
	if err := os.MkdirAll(filepath.Dir(ctitleWire), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctitleDir, "state.json"), []byte(`{"id":"ctitle-01a2","custom":{"sessionKind":"conversation-title"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ctitleWire, []byte(wireLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// ResolveTranscript without session ID should skip ctitle-* and find conv-test123.
	resolved, err := ad.ResolveTranscript(agent.HookEvent{})
	if err != nil {
		t.Fatalf("ResolveTranscript failed: %v", err)
	}
	if resolved != convWire {
		t.Fatalf("expected %s, got %s", convWire, resolved)
	}

	// Parsing ctitle session directly should return 0 turns.
	ctitleRes, err := ad.ParseTranscriptWithOptions(ctitleWire, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions(ctitle) failed: %v", err)
	}
	if len(ctitleRes.Turns) != 0 {
		t.Fatalf("expected 0 turns for ctitle session, got %d", len(ctitleRes.Turns))
	}

	// Parsing conv session should yield 1 rich turn with 2 LLM steps and 1 tool call.
	res, err := ad.ParseTranscriptWithOptions(convWire, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions failed: %v", err)
	}
	if len(res.Turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(res.Turns))
	}
	turn := res.Turns[0]
	if turn.AgentName != AgentName {
		t.Fatalf("AgentName = %q, want %q", turn.AgentName, AgentName)
	}
	if turn.SessionID != "conv-test123" || turn.CWD != "/Users/test/proj" {
		t.Fatalf("unexpected session metadata: session=%q cwd=%q", turn.SessionID, turn.CWD)
	}
	if turn.UserInput != "Inspect project" {
		t.Fatalf("UserInput = %q, want %q", turn.UserInput, "Inspect project")
	}
	if turn.FinalOutput != "This is a Go project." {
		t.Fatalf("FinalOutput = %q, want %q", turn.FinalOutput, "This is a Go project.")
	}
	if turn.SystemPrompt != "You are Kimi Work." {
		t.Fatalf("SystemPrompt = %q, want %q", turn.SystemPrompt, "You are Kimi Work.")
	}
	if turn.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want %q", turn.ReasoningEffort, "high")
	}
	if len(turn.ToolDefinitions) != 2 || turn.ToolDefinitions[0].Name != "Bash" || turn.ToolDefinitions[1].Name != "Read" {
		t.Fatalf("unexpected Turn.ToolDefinitions: %+v", turn.ToolDefinitions)
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLMCalls, got %d", len(turn.LLMCalls))
	}
	if len(turn.LLMCalls[0].ToolDefinitions) != 2 || len(turn.LLMCalls[1].ToolDefinitions) != 2 {
		t.Fatalf("expected 2 ToolDefinitions on both LLMCalls, got %d and %d", len(turn.LLMCalls[0].ToolDefinitions), len(turn.LLMCalls[1].ToolDefinitions))
	}
	if turn.LLMCalls[0].Model != "k3d2-flash" || turn.LLMCalls[0].Provider != "moonshot" {
		t.Fatalf("unexpected step 1 model/provider: %s/%s", turn.LLMCalls[0].Model, turn.LLMCalls[0].Provider)
	}
	if turn.LLMCalls[0].Usage.Input != 19376 || turn.LLMCalls[0].Usage.Output != 306 || turn.LLMCalls[0].Usage.CacheRead != 19239 {
		t.Fatalf("unexpected step 1 usage: %+v", turn.LLMCalls[0].Usage)
	}
	if turn.LLMCalls[0].Reasoning != "Let me list files." {
		t.Fatalf("unexpected step 1 reasoning: %q", turn.LLMCalls[0].Reasoning)
	}
	if turn.LLMCalls[0].FinishReason != "tool_calls" || turn.LLMCalls[1].FinishReason != "stop" {
		t.Fatalf("unexpected finish reasons: %q, %q", turn.LLMCalls[0].FinishReason, turn.LLMCalls[1].FinishReason)
	}
	if len(turn.ToolCalls) != 1 {
		t.Fatalf("expected 1 ToolCall, got %d", len(turn.ToolCalls))
	}
	tc := turn.ToolCalls[0]
	if tc.Name != "Bash" || tc.CallID != "tool_1" || tc.Result != "README.md\ngo.mod" || tc.IsError {
		t.Fatalf("unexpected ToolCall: %+v", tc)
	}
}
