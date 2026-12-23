package kimi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

func TestInstallCheckUninstall(t *testing.T) {
	home := t.TempDir()
	ad := &Adapter{HomeDir: home}
	t.Setenv(EnvKimiHome, "")

	// Seed existing user config.toml with another hook to verify preservation.
	kimiDir := filepath.Join(home, ".kimi-code")
	if err := os.MkdirAll(kimiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `default_model = "kimi-code/k2.5"

[[hooks]]
event = "PreToolUse"
matcher = "shell"
command = "echo user-hook"
`
	if err := os.WriteFile(filepath.Join(kimiDir, "config.toml"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}
	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if res.ConfigPath != filepath.Join(kimiDir, "config.toml") {
		t.Fatalf("unexpected ConfigPath: %s", res.ConfigPath)
	}

	chk := ad.Check(opts)
	if !chk.Installed {
		t.Fatalf("expected Installed=true, got false (%s)", chk.Detail)
	}

	raw, err := os.ReadFile(res.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, `default_model = "kimi-code/k2.5"`) {
		t.Fatalf("lost existing top-level config:\n%s", text)
	}
	if !strings.Contains(text, `command = "echo user-hook"`) {
		t.Fatalf("lost existing user hook:\n%s", text)
	}

	// Re-install with updated binary path should replace rather than duplicate.
	opts2 := agent.InstallOptions{BinaryPath: "/opt/traceslice/traceslice-agent-tracing", Scope: "global"}
	if _, err := ad.Install(opts2); err != nil {
		t.Fatalf("re-Install failed: %v", err)
	}
	raw2, err := os.ReadFile(res.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw2), "hook kimi") != 1 {
		t.Fatalf("expected exactly 1 traceslice hook after upgrade, got:\n%s", string(raw2))
	}
	if !strings.Contains(string(raw2), "/opt/traceslice/traceslice-agent-tracing hook kimi") {
		t.Fatalf("expected upgraded binary path, got:\n%s", string(raw2))
	}

	// Uninstall removes only our hook.
	if err := ad.Uninstall(opts2); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if chk := ad.Check(opts2); chk.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}
	raw3, err := os.ReadFile(res.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw3), `command = "echo user-hook"`) {
		t.Fatalf("Uninstall removed unrelated user hook:\n%s", string(raw3))
	}
}

func TestParseHookStdinAndResolveTranscript(t *testing.T) {
	kimiHome := t.TempDir()
	ad := &Adapter{KimiHome: kimiHome}

	wirePath := filepath.Join(kimiHome, "sessions", "workkey1", "sess-123", "agents", "main", "wire.jsonl")
	if err := os.MkdirAll(filepath.Dir(wirePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wirePath, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}

	ev, err := ad.ParseHookStdin([]byte(`{"session_id":"sess-123","cwd":"/tmp/repo","hook_event_name":"Stop"}`))
	if err != nil {
		t.Fatalf("ParseHookStdin failed: %v", err)
	}
	if ev.SessionID != "sess-123" || ev.CWD != "/tmp/repo" || ev.EventName != "Stop" {
		t.Fatalf("unexpected HookEvent: %+v", ev)
	}

	got, err := ad.ResolveTranscript(ev)
	if err != nil {
		t.Fatalf("ResolveTranscript failed: %v", err)
	}
	if got != wirePath {
		t.Fatalf("got %s, want %s", got, wirePath)
	}
}

func TestParseWireTranscript(t *testing.T) {
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "sessions", "wk1", "sess-abc")
	wirePath := filepath.Join(sessDir, "agents", "main", "wire.jsonl")
	if err := os.MkdirAll(filepath.Dir(wirePath), 0o755); err != nil {
		t.Fatal(err)
	}
	stateJSON := `{"session_id":"sess-abc","cwd":"/repo/demo","model":"kimi-k2.5"}`
	if err := os.WriteFile(filepath.Join(sessDir, "state.json"), []byte(stateJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	wire := strings.Join([]string{
		`{"timestamp":1766400000.0,"message":{"type":"TurnBegin","payload":{"user_input":"List files in repo"}}}`,
		`{"timestamp":1766400000.2,"message":{"type":"StepBegin","payload":{"n":1}}}`,
		`{"timestamp":1766400000.5,"message":{"type":"ContentPart","payload":{"type":"think","think":"Let me run ls."}}}`,
		`{"timestamp":1766400000.8,"message":{"type":"ToolCall","payload":{"id":"call_1","function":{"name":"Shell","arguments":"{\"command\":\"ls\"}"}}}}`,
		`{"timestamp":1766400001.0,"message":{"type":"StatusUpdate","payload":{"token_usage":{"input_other":100,"input_cache_read":400,"input_cache_creation":50,"output":30}}}}`,
		`{"timestamp":1766400001.2,"message":{"type":"ToolResult","payload":{"tool_call_id":"call_1","return_value":{"is_error":false,"output":"README.md\ngo.mod"}}}}`,
		`{"timestamp":1766400001.5,"message":{"type":"StepBegin","payload":{"n":2}}}`,
		`{"timestamp":1766400002.0,"message":{"type":"ContentPart","payload":{"type":"text","text":"The repo contains README.md and go.mod."}}}`,
		`{"timestamp":1766400002.1,"message":{"type":"StatusUpdate","payload":{"token_usage":{"input_other":20,"input_cache_read":580,"output":15}}}}`,
		`{"timestamp":1766400002.2,"message":{"type":"TurnEnd","payload":{}}}`,
		// Unfinalized second turn
		`{"timestamp":1766400010.0,"message":{"type":"TurnBegin","payload":{"user_input":"In progress"}}}`,
		`{"timestamp":1766400010.1,"message":{"type":"StepBegin","payload":{"n":1}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(wirePath, []byte(wire), 0o644); err != nil {
		t.Fatal(err)
	}

	ad := New()
	res, err := ad.ParseTranscriptWithOptions(wirePath, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions failed: %v", err)
	}
	if len(res.Turns) != 1 {
		t.Fatalf("expected 1 finalized turn, got %d", len(res.Turns))
	}
	if res.SkippedUnfinalized != 1 {
		t.Fatalf("expected SkippedUnfinalized=1, got %d", res.SkippedUnfinalized)
	}

	turn := res.Turns[0]
	if turn.AgentName != "kimi" || turn.SessionID != "sess-abc" || turn.CWD != "/repo/demo" {
		t.Fatalf("unexpected turn metadata: %+v", turn)
	}
	if turn.UserInput != "List files in repo" {
		t.Fatalf("unexpected UserInput: %q", turn.UserInput)
	}
	if turn.FinalOutput != "The repo contains README.md and go.mod." {
		t.Fatalf("unexpected FinalOutput: %q", turn.FinalOutput)
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLMCalls, got %d", len(turn.LLMCalls))
	}
	if turn.LLMCalls[0].Model != "kimi-k2.5" || turn.LLMCalls[0].Provider != "moonshot" {
		t.Fatalf("unexpected LLMCall[0] model/provider: %s/%s", turn.LLMCalls[0].Provider, turn.LLMCalls[0].Model)
	}
	if turn.LLMCalls[0].Usage.Input != 550 || turn.LLMCalls[0].Usage.CacheRead != 400 || turn.LLMCalls[0].Usage.CacheWrite != 50 || turn.LLMCalls[0].Usage.Output != 30 {
		t.Fatalf("unexpected inclusive usage on LLMCall[0]: %+v", turn.LLMCalls[0].Usage)
	}
	if turn.LLMCalls[0].Reasoning != "Let me run ls." {
		t.Fatalf("unexpected reasoning: %q", turn.LLMCalls[0].Reasoning)
	}
	if len(turn.ToolCalls) != 1 {
		t.Fatalf("expected 1 ToolCall, got %d", len(turn.ToolCalls))
	}
	if turn.ToolCalls[0].CallID != "call_1" || turn.ToolCalls[0].Name != "Shell" || turn.ToolCalls[0].Result != "README.md\ngo.mod" || turn.ToolCalls[0].IsError {
		t.Fatalf("unexpected ToolCall[0]: %+v", turn.ToolCalls[0])
	}
}
