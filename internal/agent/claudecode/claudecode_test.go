package claudecode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

func TestInstallCheckUninstallPreservesSettings(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(claudeDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"theme":"dark","model":"claude-sonnet-4-6"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := &Adapter{HomeDir: home}
	opts := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}

	if _, err := ad.Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if st := ad.Check(opts); !st.Installed {
		t.Fatalf("expected Installed=true, got %+v", st)
	}

	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"theme": "dark"`) {
		t.Fatalf("existing settings lost: %s", string(raw))
	}

	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if st := ad.Check(opts); st.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}
}

func TestParseTranscriptMergesStreamAndNormalizesUsage(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u-1","sessionId":"sess-cc-1","timestamp":"2026-12-21T10:00:00Z","cwd":"/tmp/app","gitBranch":"main","version":"2.1.0","message":{"role":"user","content":"list files"}}`,
		`{"type":"assistant","uuid":"a-1","sessionId":"sess-cc-1","timestamp":"2026-12-21T10:00:01Z","requestId":"req-1","message":{"id":"msg_01","model":"claude-sonnet-4-6","role":"assistant","content":[{"type":"thinking","thinking":"I should run ls"}],"usage":{"input_tokens":100,"cache_read_input_tokens":500,"cache_creation_input_tokens":50,"output_tokens":20}}}`,
		`{"type":"assistant","uuid":"a-2","sessionId":"sess-cc-1","timestamp":"2026-12-21T10:00:02Z","requestId":"req-1","message":{"id":"msg_01","model":"claude-sonnet-4-6","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}],"stop_reason":"tool_use","usage":{"input_tokens":100,"cache_read_input_tokens":500,"cache_creation_input_tokens":50,"output_tokens":45}}}`,
		`{"type":"user","uuid":"u-2","sessionId":"sess-cc-1","timestamp":"2026-12-21T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"main.go\ngo.mod","is_error":false}]}}`,
		`{"type":"assistant","uuid":"a-3","sessionId":"sess-cc-1","timestamp":"2026-12-21T10:00:04Z","requestId":"req-2","message":{"id":"msg_02","model":"claude-sonnet-4-6","role":"assistant","content":[{"type":"text","text":"Found main.go and go.mod."}],"stop_reason":"end_turn","usage":{"input_tokens":200,"cache_read_input_tokens":600,"cache_creation_input_tokens":0,"output_tokens":30}}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(p, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn (tool_result must stay in same turn), got %d", len(turns))
	}
	turn := turns[0]
	if turn.SessionID != "sess-cc-1" || turn.UserInput != "list files" || turn.FinalOutput != "Found main.go and go.mod." {
		t.Fatalf("unexpected turn: %+v", turn)
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 merged llm calls, got %d", len(turn.LLMCalls))
	}
	// First LLM call: Anthropic additive 100 + 500 + 50 = 650 inclusive input
	if turn.LLMCalls[0].Usage.Input != 650 || turn.LLMCalls[0].Usage.CacheRead != 500 || turn.LLMCalls[0].Usage.CacheWrite != 50 || turn.LLMCalls[0].Usage.Output != 45 {
		t.Fatalf("unexpected llm[0] usage: %+v", turn.LLMCalls[0].Usage)
	}
	if turn.LLMCalls[0].FinishReason != "tool_calls" {
		t.Fatalf("expected finish_reason=tool_calls, got %q", turn.LLMCalls[0].FinishReason)
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Name != "Bash" || turn.ToolCalls[0].Result != "main.go\ngo.mod" {
		t.Fatalf("unexpected tool calls: %+v", turn.ToolCalls)
	}
}
