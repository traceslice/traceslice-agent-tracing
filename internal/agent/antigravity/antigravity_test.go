package antigravity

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
	opts := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}

	if _, err := ad.Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if chk := ad.Check(opts); !chk.Installed {
		t.Fatalf("expected Installed=true, got %+v", chk)
	}
	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if chk := ad.Check(opts); chk.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}
}

func TestParseTranscript(t *testing.T) {
	lines := strings.Join([]string{
		`{"step_index":1,"type":"USER_INPUT","created_at":"2026-12-21T10:00:00Z","content":"check git status"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"2026-12-21T10:00:01Z","model":"gemini-3-pro","thinking":"run git status","input_tokens":800,"output_tokens":60,"cache_read_tokens":200,"tool_calls":[{"name":"run_command","args":{"CommandLine":"git status"}}]}`,
		`{"step_index":3,"type":"GENERIC","created_at":"2026-12-21T10:00:02Z","content":"On branch main","exit_code":0}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","created_at":"2026-12-21T10:00:03Z","model":"gemini-3-pro","content":"You are on branch main.","input_tokens":950,"output_tokens":40,"cache_read_tokens":600}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "brain", "conv-123", ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	turn := turns[0]
	if turn.SessionID != "conv-123" || turn.UserInput != "check git status" || turn.FinalOutput != "You are on branch main." {
		t.Fatalf("unexpected turn: %+v", turn)
	}
	if len(turn.LLMCalls) != 2 || turn.LLMCalls[0].Provider != "google" || turn.LLMCalls[0].Usage.Input != 800 || turn.LLMCalls[0].Usage.CacheRead != 200 {
		t.Fatalf("unexpected llm calls: %+v", turn.LLMCalls)
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Name != "run_command" || turn.ToolCalls[0].Result != "On branch main" || turn.ToolCalls[0].IsError {
		t.Fatalf("unexpected tool calls: %+v", turn.ToolCalls)
	}
}
