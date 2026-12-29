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
	if turn.Name != "antigravity.turn #1" || turn.Metadata["antigravity.turn_number"] != "1" {
		t.Fatalf("unexpected turn name/meta: name=%q meta=%v", turn.Name, turn.Metadata)
	}
	if turn.SessionID != "conv-123" || turn.UserInput != "check git status" || turn.FinalOutput != "You are on branch main." {
		t.Fatalf("unexpected turn: %+v", turn)
	}
	if len(turn.LLMCalls) != 2 || turn.LLMCalls[0].Provider != "google" || turn.LLMCalls[0].Usage.Input != 1000 || turn.LLMCalls[0].Usage.CacheRead != 200 || turn.LLMCalls[0].Usage.Total != 1060 {
		t.Fatalf("unexpected llm calls (expected inclusive input=800+200=1000): %+v", turn.LLMCalls)
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Name != "run_command" || turn.ToolCalls[0].Result != "On branch main" || turn.ToolCalls[0].IsError {
		t.Fatalf("unexpected tool calls: %+v", turn.ToolCalls)
	}
}

func TestParseHookStdinCamelCaseAndTranscriptUpgrade(t *testing.T) {
	tmp := t.TempDir()
	logsDir := filepath.Join(tmp, ".gemini", "antigravity", "brain", "conv-xyz", ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	compactPath := filepath.Join(logsDir, "transcript.jsonl")
	fullPath := filepath.Join(logsDir, "transcript_full.jsonl")
	_ = os.WriteFile(compactPath, []byte("{}\n"), 0o600)
	_ = os.WriteFile(fullPath, []byte("{}\n"), 0o600)

	ad := &Adapter{HomeDir: tmp}
	payload := `{"conversationId":"conv-xyz","transcriptPath":"` + filepath.ToSlash(compactPath) + `","hookEventName":"Stop","workspacePaths":["/tmp/ws"]}`
	ev, err := ad.ParseHookStdin([]byte(payload))
	if err != nil {
		t.Fatalf("ParseHookStdin: %v", err)
	}
	if ev.SessionID != "conv-xyz" || ev.EventName != "Stop" || ev.CWD != "/tmp/ws" {
		t.Fatalf("unexpected camelCase hook event: %+v", ev)
	}
	if !ad.ShouldExportHookEvent(ev) {
		t.Fatalf("expected Stop event to export")
	}
	if ad.ShouldExportHookEvent(agent.HookEvent{EventName: "PostInvocation"}) {
		t.Fatalf("expected PostInvocation not to export")
	}
	resolved, err := ad.ResolveTranscript(ev)
	if err != nil {
		t.Fatalf("ResolveTranscript: %v", err)
	}
	if resolved != fullPath {
		t.Fatalf("expected upgrade to transcript_full.jsonl, got %s", resolved)
	}
}

func TestParseTranscriptRealFormatGenericTimingAndSystemError(t *testing.T) {
	lines := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-22T01:04:51Z","content":"<USER_REQUEST>\nrun tests\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-22T01:04:51Z","model":"gemini-4-neon-medium","input_tokens":3000,"cache_read_tokens":12000,"output_tokens":150,"tool_calls":[{"name":"run_command","args":{"CommandLine":"go test"}}]}`,
		`{"step_index":2,"source":"SYSTEM","type":"ERROR_MESSAGE","created_at":"2026-12-22T01:04:52Z","error":"API error (attempt 1): transient"}`,
		`{"step_index":3,"source":"MODEL","type":"GENERIC","created_at":"2026-12-22T01:04:55Z","content":"Created At: 2026-12-22T09:04:55+08:00\nCompleted At: 2026-12-22T09:04:57+08:00\nCommand exited with code 1.\n\nFAIL"}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "brain", "conv-real", ".system_generated", "logs", "transcript_full.jsonl")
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
	if turn.UserInput != "run tests" {
		t.Fatalf("expected stripped USER_REQUEST, got %q", turn.UserInput)
	}
	if turn.LLMCalls[0].Usage.Input != 15000 || turn.LLMCalls[0].Usage.CacheRead != 12000 {
		t.Fatalf("expected inclusive input=15000, got %+v", turn.LLMCalls[0].Usage)
	}
	// LLM[0] EndTime should be backfilled from GENERIC Created At (01:04:55Z)
	if turn.LLMCalls[0].EndTime.UTC().Format("15:04:05") != "01:04:55" {
		t.Fatalf("expected LLM[0] EndTime backfilled to 01:04:55, got %v", turn.LLMCalls[0].EndTime.UTC())
	}
	// SYSTEM ERROR_MESSAGE must not have popped the pending tool call!
	if len(turn.ToolCalls) != 1 || !turn.ToolCalls[0].IsError || !strings.Contains(turn.ToolCalls[0].Result, "FAIL") {
		t.Fatalf("unexpected tool calls: %+v", turn.ToolCalls)
	}
	if turn.ToolCalls[0].EndTime.Sub(turn.ToolCalls[0].StartTime).Seconds() != 2 {
		t.Fatalf("expected 2s tool duration from Created At/Completed At, got %v -> %v", turn.ToolCalls[0].StartTime, turn.ToolCalls[0].EndTime)
	}
}

func TestParseTranscriptMultiTurnNumbering(t *testing.T) {
	lines := strings.Join([]string{
		`{"step_index":1,"type":"USER_INPUT","created_at":"2026-12-21T10:00:00Z","content":"first"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"2026-12-21T10:00:01Z","model":"gemini-3-pro","content":"a1"}`,
		`{"step_index":3,"type":"USER_INPUT","created_at":"2026-12-21T10:01:00Z","content":"second"}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","created_at":"2026-12-21T10:01:01Z","model":"gemini-3-pro","content":"a2"}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "brain", "conv-multi", ".system_generated", "logs", "transcript_full.jsonl")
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
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(turns))
	}
	if turns[0].Name != "antigravity.turn #1" || turns[0].Metadata["antigravity.turn_number"] != "1" {
		t.Fatalf("unexpected turn 0: %+v", turns[0])
	}
	if turns[1].Name != "antigravity.turn #2" || turns[1].Metadata["antigravity.turn_number"] != "2" {
		t.Fatalf("unexpected turn 1: %+v", turns[1])
	}
}
