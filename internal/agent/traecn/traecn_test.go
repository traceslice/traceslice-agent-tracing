package traecn

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

func TestInstallCheckUninstall(t *testing.T) {
	home := t.TempDir()
	ad := NewWithHome(home)

	// Pre-populate an existing user hook to verify preservation.
	hooksDir := filepath.Join(home, ".trae-cn")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{
  "version": 1,
  "hooks": {
    "Stop": [
      {
        "loop_limit": 3,
        "hooks": [
          {
            "type": "command",
            "command": "echo user-stop"
          }
        ]
      }
    ]
  }
}
`
	hooksFile := filepath.Join(hooksDir, "hooks.json")
	if err := os.WriteFile(hooksFile, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := agent.InstallOptions{
		BinaryPath: "/usr/local/bin/traceslice-agent-tracing",
		Scope:      "global",
	}
	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if res.ConfigPath != hooksFile {
		t.Fatalf("ConfigPath = %q, want %q", res.ConfigPath, hooksFile)
	}

	chk := ad.Check(opts)
	if !chk.Installed {
		t.Fatalf("Check after Install: Installed=false, detail=%q", chk.Detail)
	}

	raw, err := os.ReadFile(hooksFile)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	if !strings.Contains(content, "echo user-stop") {
		t.Fatalf("Install overwrote existing user hook:\n%s", content)
	}
	for _, ev := range traeCNHookEvents {
		if !strings.Contains(content, `"`+ev+`"`) {
			t.Fatalf("Install missing event %q:\n%s", ev, content)
		}
	}

	// Idempotent re-install with new binary path.
	opts2 := agent.InstallOptions{
		BinaryPath: "/opt/bin/traceslice-agent-tracing",
		Scope:      "global",
	}
	if _, err := ad.Install(opts2); err != nil {
		t.Fatalf("re-Install failed: %v", err)
	}
	raw2, err := os.ReadFile(hooksFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw2), "/usr/local/bin/traceslice-agent-tracing") {
		t.Fatalf("re-Install left old binary path behind:\n%s", string(raw2))
	}

	// Uninstall preserves user hook and removes ours.
	if err := ad.Uninstall(opts2); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	chk2 := ad.Check(opts2)
	if chk2.Installed {
		t.Fatalf("Check after Uninstall: expected Installed=false")
	}
	raw3, err := os.ReadFile(hooksFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw3), "echo user-stop") {
		t.Fatalf("Uninstall deleted user hook:\n%s", string(raw3))
	}
	if strings.Contains(string(raw3), "hook trae-cn") {
		t.Fatalf("Uninstall left traceslice hook behind:\n%s", string(raw3))
	}
}

func TestInstallProjectScope(t *testing.T) {
	projectDir := t.TempDir()
	ad := New()
	opts := agent.InstallOptions{
		BinaryPath: "/usr/local/bin/traceslice-agent-tracing",
		Scope:      "project",
		ProjectDir: projectDir,
	}
	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("project Install failed: %v", err)
	}
	want := filepath.Join(projectDir, ".trae", "hooks.json")
	if res.ConfigPath != want {
		t.Fatalf("project ConfigPath = %q, want %q", res.ConfigPath, want)
	}
	if chk := ad.Check(opts); !chk.Installed {
		t.Fatalf("project Check failed: %+v", chk)
	}
}

func TestBufferAndParseMultiTurnLifecycle(t *testing.T) {
	tmp := t.TempDir()
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	step := 0
	ad := &Adapter{
		HomeDir:   tmp,
		BufferDir: filepath.Join(tmp, "events"),
		Now: func() time.Time {
			step++
			return base.Add(time.Duration(step) * time.Second)
		},
	}

	events := []map[string]any{
		{
			"session_id":      "sess-trae-001",
			"cwd":             "/repo/demo",
			"hook_event_name": "UserPromptSubmit",
			"prompt":          "Inspect go.mod and run tests",
		},
		{
			"session_id":      "sess-trae-001",
			"cwd":             "/repo/demo",
			"hook_event_name": "PreToolUse",
			"tool_name":       "Read",
			"tool_use_id":     "call-1",
			"tool_input":      map[string]any{"path": "go.mod"},
		},
		{
			"session_id":      "sess-trae-001",
			"cwd":             "/repo/demo",
			"hook_event_name": "PostToolUse",
			"tool_name":       "Read",
			"tool_use_id":     "call-1",
			"tool_input":      map[string]any{"path": "go.mod"},
			"tool_response":   "module demo\n\ngo 1.26\n",
		},
		{
			"session_id":      "sess-trae-001",
			"cwd":             "/repo/demo",
			"hook_event_name": "PreToolUse",
			"tool_name":       "RunCommand",
			"tool_input":      map[string]any{"command": "go test ./..."},
		},
		{
			"session_id":      "sess-trae-001",
			"cwd":             "/repo/demo",
			"hook_event_name": "PostToolUseFailure",
			"tool_name":       "RunCommand",
			"error_message":   "exit status 1",
		},
		{
			"session_id":             "sess-trae-001",
			"cwd":                    "/repo/demo",
			"hook_event_name":        "Stop",
			"last_assistant_message": "go.mod uses Go 1.26, and go test failed with exit status 1.",
			"stop_hook_active":       false,
			"loop_count":             0,
		},
	}

	var lastEv agent.HookEvent
	for i, payload := range events {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := ad.ParseHookStdin(b)
		if err != nil {
			t.Fatalf("ParseHookStdin[%d] failed: %v", i, err)
		}
		lastEv = ev
		wantExport := i == len(events)-1
		if got := ad.ShouldExportHookEvent(ev); got != wantExport {
			t.Fatalf("event %q ShouldExportHookEvent=%v, want %v", ev.EventName, got, wantExport)
		}
	}

	bufPath, err := ad.ResolveTranscript(lastEv)
	if err != nil {
		t.Fatalf("ResolveTranscript failed: %v", err)
	}

	res, err := ad.ParseTranscriptWithOptions(bufPath, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions failed: %v", err)
	}
	if len(res.Turns) != 1 {
		t.Fatalf("got %d turns, want 1", len(res.Turns))
	}
	turn := res.Turns[0]
	if turn.AgentName != AgentName {
		t.Errorf("AgentName = %q, want %q", turn.AgentName, AgentName)
	}
	if turn.SessionID != "sess-trae-001" {
		t.Errorf("SessionID = %q, want sess-trae-001", turn.SessionID)
	}
	if turn.CWD != "/repo/demo" {
		t.Errorf("CWD = %q, want /repo/demo", turn.CWD)
	}
	if turn.UserInput != "Inspect go.mod and run tests" {
		t.Errorf("UserInput = %q", turn.UserInput)
	}
	if turn.FinalOutput != "go.mod uses Go 1.26, and go test failed with exit status 1." {
		t.Errorf("FinalOutput = %q", turn.FinalOutput)
	}
	if len(turn.ToolCalls) != 2 {
		t.Fatalf("got %d tool calls, want 2", len(turn.ToolCalls))
	}
	if len(turn.LLMCalls) != 3 {
		t.Fatalf("got %d LLM calls, want 3 (before Read, before RunCommand, final Stop)", len(turn.LLMCalls))
	}
	if turn.LLMCalls[0].FinishReason != "tool_calls" || turn.LLMCalls[1].FinishReason != "tool_calls" || turn.LLMCalls[2].FinishReason != "stop" {
		t.Errorf("unexpected finish reasons: %q, %q, %q",
			turn.LLMCalls[0].FinishReason, turn.LLMCalls[1].FinishReason, turn.LLMCalls[2].FinishReason)
	}
	if turn.LLMCalls[2].Output[0].Content != turn.FinalOutput {
		t.Errorf("final LLM call output = %q, want %q", turn.LLMCalls[2].Output[0].Content, turn.FinalOutput)
	}

	tc0 := turn.ToolCalls[0]
	if tc0.CallID != "call-1" || tc0.Name != "Read" || tc0.IsError {
		t.Errorf("unexpected tc0: %+v", tc0)
	}
	if !tc0.EndTime.After(tc0.StartTime) {
		t.Errorf("expected tc0 EndTime (%v) > StartTime (%v)", tc0.EndTime, tc0.StartTime)
	}
	if !strings.Contains(tc0.Result, "module demo") {
		t.Errorf("unexpected tc0.Result: %q", tc0.Result)
	}

	tc1 := turn.ToolCalls[1]
	if tc1.Name != "RunCommand" || !tc1.IsError || tc1.ErrorMessage != "exit status 1" {
		t.Errorf("unexpected tc1: %+v", tc1)
	}
	if !strings.Contains(tc1.Arguments, "go test ./...") {
		t.Errorf("expected tc1.Arguments inherited from PreToolUse, got %q", tc1.Arguments)
	}
	if !tc1.EndTime.After(tc1.StartTime) {
		t.Errorf("expected tc1 EndTime (%v) > StartTime (%v)", tc1.EndTime, tc1.StartTime)
	}
}

func TestUnfinalizedTurnSkippedInHookMode(t *testing.T) {
	tmp := t.TempDir()
	ad := &Adapter{
		HomeDir:   tmp,
		BufferDir: filepath.Join(tmp, "events"),
	}

	b := []byte(`{"session_id":"sess-2","cwd":"/tmp","hook_event_name":"UserPromptSubmit","prompt":"hello"}`)
	ev, err := ad.ParseHookStdin(b)
	if err != nil {
		t.Fatal(err)
	}
	bufPath, err := ad.ResolveTranscript(ev)
	if err != nil {
		t.Fatal(err)
	}

	hookRes, err := ad.ParseTranscriptWithOptions(bufPath, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(hookRes.Turns) != 0 || hookRes.SkippedUnfinalized != 1 {
		t.Fatalf("hook mode: got turns=%d skipped=%d, want 0 and 1", len(hookRes.Turns), hookRes.SkippedUnfinalized)
	}

	syncRes, err := ad.ParseTranscriptWithOptions(bufPath, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(syncRes.Turns) != 1 {
		t.Fatalf("sync mode: got turns=%d, want 1", len(syncRes.Turns))
	}
}

func TestParseSessionSelectedModelAndProvider(t *testing.T) {
	raw := `{"6b2d32095473ce048441a958":{"solo_agent":{"modelId":"solo_agent_1__Doubao-Seed-Code","mode":0}}}`
	model := parseSessionSelectedModel(raw, "6b2d32095473ce048441a958", "solo_agent")
	if model != "Doubao-Seed-Code" {
		t.Fatalf("model = %q, want Doubao-Seed-Code", model)
	}
	if prov := inferProvider(model); prov != "bytedance" {
		t.Fatalf("provider = %q, want bytedance", prov)
	}
}

func TestParallelToolsGroupedIntoSingleLLMCall(t *testing.T) {
	tmp := t.TempDir()
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	times := []time.Time{
		base,
		base.Add(2 * time.Second),                        // PreToolUse LS
		base.Add(2*time.Second + 10*time.Millisecond),    // PreToolUse Read (parallel)
		base.Add(2*time.Second + 50*time.Millisecond),    // PostToolUse LS
		base.Add(2*time.Second + 80*time.Millisecond),    // PostToolUse Read
		base.Add(5 * time.Second),                        // Stop
	}
	idx := 0
	ad := &Adapter{
		HomeDir:   tmp,
		BufferDir: filepath.Join(tmp, "events"),
		Now: func() time.Time {
			ts := times[idx]
			idx++
			return ts
		},
	}

	payloads := []map[string]any{
		{"session_id": "sess-par", "hook_event_name": "UserPromptSubmit", "prompt": "check repo", "model": "Doubao-Seed-Code"},
		{"session_id": "sess-par", "hook_event_name": "PreToolUse", "tool_name": "LS", "tool_call_id": "c1"},
		{"session_id": "sess-par", "hook_event_name": "PreToolUse", "tool_name": "Read", "tool_call_id": "c2"},
		{"session_id": "sess-par", "hook_event_name": "PostToolUse", "tool_name": "LS", "tool_call_id": "c1", "tool_output": "ok"},
		{"session_id": "sess-par", "hook_event_name": "PostToolUse", "tool_name": "Read", "tool_call_id": "c2", "tool_output": "ok"},
		{"session_id": "sess-par", "hook_event_name": "Stop", "last_assistant_message": "done"},
	}
	var lastEv agent.HookEvent
	for _, p := range payloads {
		b, _ := json.Marshal(p)
		var err error
		lastEv, err = ad.ParseHookStdin(b)
		if err != nil {
			t.Fatal(err)
		}
	}
	bufPath, err := ad.ResolveTranscript(lastEv)
	if err != nil {
		t.Fatal(err)
	}
	turns, err := ad.ParseTranscript(bufPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 {
		t.Fatalf("got %d turns, want 1", len(turns))
	}
	if len(turns[0].LLMCalls) != 2 {
		t.Fatalf("got %d LLMCalls, want 2 (1 parallel tool batch + 1 final response)", len(turns[0].LLMCalls))
	}
	if len(turns[0].LLMCalls[0].Output[0].ToolCalls) != 2 {
		t.Fatalf("expected 2 tool calls in first LLM batch, got %d", len(turns[0].LLMCalls[0].Output[0].ToolCalls))
	}
	if turns[0].LLMCalls[0].Model != "Doubao-Seed-Code" || turns[0].LLMCalls[0].Provider != "bytedance" {
		t.Fatalf("unexpected model/provider: %q / %q", turns[0].LLMCalls[0].Model, turns[0].LLMCalls[0].Provider)
	}
}
