package claudecode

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

func TestInstallUninstallPreservesThirdPartyHooksAndUnknownFields(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(claudeDir, "settings.json")
	orig := `{
  "theme": "dark",
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {"type": "command", "command": "/opt/audit.sh", "timeout": 15}
        ]
      }
    ],
    "Stop": [
      {
        "matcher": ".*",
        "description": "third-party notifier",
        "hooks": [
          {
            "type": "command",
            "command": "/opt/notify.sh",
            "timeout": 30,
            "async": true,
            "statusMessage": "Notifying..."
          },
          {
            "type": "prompt",
            "prompt": "Summarize work",
            "model": "claude-haiku-4-5",
            "x_custom": {"k": "v"}
          }
        ]
      }
    ]
  }
}`
	if err := os.WriteFile(settingsPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := &Adapter{HomeDir: home}
	opts1 := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}
	opts2 := agent.InstallOptions{BinaryPath: "/opt/bin/traceslice-agent-tracing", Scope: "global"}

	if _, err := ad.Install(opts1); err != nil {
		t.Fatalf("Install #1: %v", err)
	}
	if _, err := ad.Install(opts2); err != nil {
		t.Fatalf("Install #2: %v", err)
	}
	if st := ad.Check(opts2); !st.Installed {
		t.Fatalf("expected Installed=true, got %+v", st)
	}

	// Verify idempotency: only 2 groups in Stop (original third-party + 1 TraceSlice).
	afterInstallRaw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	decInstall := json.NewDecoder(bytes.NewReader(afterInstallRaw))
	decInstall.UseNumber()
	var afterInstall map[string]any
	if err := decInstall.Decode(&afterInstall); err != nil {
		t.Fatal(err)
	}
	stopGroups := afterInstall["hooks"].(map[string]any)["Stop"].([]any)
	if len(stopGroups) != 2 {
		t.Fatalf("expected 2 Stop groups after repeated Install, got %d: %s", len(stopGroups), string(afterInstallRaw))
	}

	if err := ad.Uninstall(opts2); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if st := ad.Check(opts2); st.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}

	afterUninstallRaw, err := os.ReadFile(settingsPath)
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
		t.Fatalf("settings.json after Uninstall mismatch:\ngot:  %s\nwant: %s", string(afterUninstallRaw), orig)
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
	if turn.Name != "claude-code.turn #1" || turn.Metadata["claude-code.turn_number"] != "1" {
		t.Fatalf("unexpected turn name/metadata: name=%q meta=%v", turn.Name, turn.Metadata)
	}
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
	// First LLM call should reconstruct StartTime from preceding user message (10:00:00Z -> 10:00:02Z).
	if !turn.LLMCalls[0].TimingEstimated || turn.LLMCalls[0].StartTime.Format("15:04:05") != "10:00:00" || turn.LLMCalls[0].EndTime.Format("15:04:05") != "10:00:02" {
		t.Fatalf("expected estimated timing 10:00:00->10:00:02, got est=%v start=%v end=%v",
			turn.LLMCalls[0].TimingEstimated, turn.LLMCalls[0].StartTime, turn.LLMCalls[0].EndTime)
	}
}

func TestParseTranscriptFiltersLocalCommandsAndCapturesReasoningAndErrors(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u-cmd","sessionId":"sess-cc-2","timestamp":"2026-12-21T10:00:00Z","message":{"role":"user","content":"<command-name>/clear</command-name>\n<command-message>clear</command-message>"}}`,
		`{"type":"user","uuid":"u-out","sessionId":"sess-cc-2","timestamp":"2026-12-21T10:00:01Z","message":{"role":"user","content":"<local-command-stdout>Cleared</local-command-stdout>"}}`,
		`{"type":"user","uuid":"u-real","sessionId":"sess-cc-2","timestamp":"2026-12-21T10:00:05Z","cwd":"/tmp/app","message":{"role":"user","content":"run build"}}`,
		`{"type":"assistant","uuid":"a-syn","sessionId":"sess-cc-2","timestamp":"2026-12-21T10:00:06Z","message":{"id":"msg_syn","model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"rate limited"}]}}`,
		`{"type":"assistant","uuid":"a-1","sessionId":"sess-cc-2","timestamp":"2026-12-21T10:00:08Z","effort":"high","attributionSkill":"go-build","message":{"id":"msg_01","model":"claude-sonnet-4-6","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"go build"}}],"stop_reason":"tool_use","usage":{"input_tokens":50,"cache_read_input_tokens":100,"cache_creation_input_tokens":10,"output_tokens":80,"output_tokens_details":{"thinking_tokens":35}}}}`,
		`{"type":"user","uuid":"u-tr","sessionId":"sess-cc-2","timestamp":"2026-12-21T10:00:09Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"compile error: undefined foo","is_error":true}]}}`,
		`{"type":"system","subtype":"turn_duration","durationMs":6000,"timestamp":"2026-12-21T10:00:11Z"}`,
		`not-valid-json`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(p, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := New().ParseTranscriptWithOptions(p, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions: %v", err)
	}
	if res.Warnings != 1 {
		t.Fatalf("expected 1 parse warning for invalid json, got %d", res.Warnings)
	}
	if len(res.Turns) != 1 {
		t.Fatalf("expected 1 real turn (local commands filtered), got %d", len(res.Turns))
	}
	turn := res.Turns[0]
	if turn.UserInput != "run build" || turn.ReasoningEffort != "high" {
		t.Fatalf("unexpected turn fields: %+v", turn)
	}
	if len(turn.PromptSkills) != 1 || turn.PromptSkills[0] != "go-build" {
		t.Fatalf("expected attributionSkill=go-build, got %v", turn.PromptSkills)
	}
	if len(turn.LLMCalls) != 1 {
		t.Fatalf("expected 1 LLM call (<synthetic> skipped), got %d", len(turn.LLMCalls))
	}
	if turn.LLMCalls[0].Usage.Reasoning != 35 {
		t.Fatalf("expected reasoning tokens=35, got %d", turn.LLMCalls[0].Usage.Reasoning)
	}
	if len(turn.ToolCalls) != 1 || !turn.ToolCalls[0].IsError || turn.ToolCalls[0].ErrorMessage != "compile error: undefined foo" {
		t.Fatalf("expected tool error message, got %+v", turn.ToolCalls)
	}
	if turn.EndTime.Format("15:04:05") != "10:00:11" {
		t.Fatalf("expected EndTime refined by turn_duration to 10:00:11, got %v", turn.EndTime)
	}
	if turn.Name != "claude-code.turn #1" || turn.Metadata["claude-code.turn_number"] != "1" {
		t.Fatalf("expected local commands not to advance turn number, got name=%q meta=%v", turn.Name, turn.Metadata)
	}
}

func TestParseTranscriptMultiTurnNumbering(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u-1","sessionId":"sess-cc-multi","timestamp":"2026-12-21T10:00:00Z","message":{"role":"user","content":"first"}}`,
		`{"type":"assistant","uuid":"a-1","sessionId":"sess-cc-multi","timestamp":"2026-12-21T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-6","role":"assistant","content":[{"type":"text","text":"r1"}]}}`,
		`{"type":"user","uuid":"u-2","sessionId":"sess-cc-multi","timestamp":"2026-12-21T10:01:00Z","message":{"role":"user","content":"second"}}`,
		`{"type":"assistant","uuid":"a-2","sessionId":"sess-cc-multi","timestamp":"2026-12-21T10:01:02Z","message":{"id":"msg_2","model":"claude-sonnet-4-6","role":"assistant","content":[{"type":"text","text":"r2"}]}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "session-multi.jsonl")
	if err := os.WriteFile(p, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(turns))
	}
	if turns[0].Name != "claude-code.turn #1" || turns[0].Metadata["claude-code.turn_number"] != "1" || turns[0].TurnID != "u-1" {
		t.Fatalf("unexpected turn 0: %+v", turns[0])
	}
	if turns[1].Name != "claude-code.turn #2" || turns[1].Metadata["claude-code.turn_number"] != "2" || turns[1].TurnID != "u-2" {
		t.Fatalf("unexpected turn 1: %+v", turns[1])
	}
}

func TestParseTranscriptExtractsAPIRequestShapeToolsAndSystemPrompt(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"api-request-shape","sessionId":"sess-cc-shape","shapeHash":"hash-1","shape":{"system":[{"type":"text","text":"You are Claude Code."},{"type":"text","text":"Follow repo conventions."}],"tools":[{"name":"Bash","description":"Run shell commands","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}},{"name":"Read","description":"Read a file","input_schema":{"type":"object"}}]}}`,
		`{"type":"api-request","sessionId":"sess-cc-shape","id":"req-ref-1","querySource":"repl_main_thread","shapeHash":"hash-1"}`,
		`{"type":"user","uuid":"u-1","sessionId":"sess-cc-shape","timestamp":"2026-12-21T10:00:00Z","message":{"role":"user","content":"inspect repo"}}`,
		`{"type":"assistant","uuid":"a-1","sessionId":"sess-cc-shape","timestamp":"2026-12-21T10:00:01Z","requestRef":"req-ref-1","message":{"id":"msg_1","model":"claude-sonnet-4-6","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}],"stop_reason":"tool_use"}}`,
		`{"type":"user","uuid":"u-2","sessionId":"sess-cc-shape","timestamp":"2026-12-21T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`,
		`{"type":"api-request-shape","sessionId":"sess-cc-shape","shapeHash":"hash-2","shape":{"system":"You are Claude Code.","tools":[{"name":"Bash","description":"Run shell commands","input_schema":{"type":"object"}},{"name":"Read","description":"Read a file","input_schema":{"type":"object"}},{"name":"Edit","description":"Edit a file","input_schema":{"type":"object"}}]}}`,
		`{"type":"api-request","sessionId":"sess-cc-shape","id":"req-ref-2","querySource":"repl_main_thread","shapeHash":"hash-2"}`,
		`{"type":"assistant","uuid":"a-2","sessionId":"sess-cc-shape","timestamp":"2026-12-21T10:00:03Z","requestRef":"req-ref-2","message":{"id":"msg_2","model":"claude-sonnet-4-6","role":"assistant","content":[{"type":"text","text":"Done."}],"stop_reason":"end_turn"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "session-shape.jsonl")
	if err := os.WriteFile(p, []byte(transcript), 0o600); err != nil {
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
	if turn.SystemPrompt != "You are Claude Code.\nFollow repo conventions." {
		t.Fatalf("unexpected system prompt: %q", turn.SystemPrompt)
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLM calls, got %d", len(turn.LLMCalls))
	}
	if len(turn.LLMCalls[0].ToolDefinitions) != 2 || turn.LLMCalls[0].ToolDefinitions[0].Name != "Bash" || turn.LLMCalls[0].ToolDefinitions[0].Parameters == nil {
		t.Fatalf("unexpected llm[0] tool defs: %+v", turn.LLMCalls[0].ToolDefinitions)
	}
	if len(turn.LLMCalls[1].ToolDefinitions) != 3 || turn.LLMCalls[1].ToolDefinitions[2].Name != "Edit" {
		t.Fatalf("unexpected llm[1] tool defs: %+v", turn.LLMCalls[1].ToolDefinitions)
	}
	if len(turn.ToolDefinitions) != 3 {
		t.Fatalf("expected 3 merged turn tool defs, got %d", len(turn.ToolDefinitions))
	}
}

func TestParseTranscriptSkipsUnfinalizedTrailingTurnInHookMode(t *testing.T) {
	// Case 1: Only user message flushed to disk so far (Stop hook flush race).
	onlyUser := `{"type":"user","uuid":"u-1","sessionId":"sess-race","timestamp":"2026-12-22T14:55:36.523Z","message":{"role":"user","content":"hi"}}` + "\n"
	p := filepath.Join(t.TempDir(), "race.jsonl")
	if err := os.WriteFile(p, []byte(onlyUser), 0o600); err != nil {
		t.Fatal(err)
	}

	resHook, err := New().ParseTranscriptWithOptions(p, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions(hook): %v", err)
	}
	if len(resHook.Turns) != 0 || resHook.SkippedUnfinalized != 1 {
		t.Fatalf("expected 0 turns and 1 skipped unfinalized in hook mode, got turns=%d skipped=%d", len(resHook.Turns), resHook.SkippedUnfinalized)
	}

	// Manual sync mode (IncludeUnfinalized=true) still includes it.
	resSync, err := New().ParseTranscriptWithOptions(p, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions(sync): %v", err)
	}
	if len(resSync.Turns) != 1 || resSync.SkippedUnfinalized != 0 {
		t.Fatalf("expected 1 turn in sync mode, got turns=%d skipped=%d", len(resSync.Turns), resSync.SkippedUnfinalized)
	}

	// Case 2: Mid-turn tool_use flushed without final assistant reply yet.
	withToolUse := onlyUser +
		`{"type":"assistant","uuid":"a-1","sessionId":"sess-race","timestamp":"2026-12-22T14:55:37.500Z","message":{"id":"msg_1","model":"claude-opus-5-5","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}],"stop_reason":"tool_use"}}` + "\n"
	if err := os.WriteFile(p, []byte(withToolUse), 0o600); err != nil {
		t.Fatal(err)
	}
	resMid, err := New().ParseTranscriptWithOptions(p, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions(mid-turn): %v", err)
	}
	if len(resMid.Turns) != 0 || resMid.SkippedUnfinalized != 1 {
		t.Fatalf("expected mid-turn tool_use to be skipped in hook mode, got turns=%d skipped=%d", len(resMid.Turns), resMid.SkippedUnfinalized)
	}

	// Case 3: Final assistant message with stop_reason=end_turn flushed.
	complete := withToolUse +
		`{"type":"user","uuid":"u-2","sessionId":"sess-race","timestamp":"2026-12-22T14:55:38.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}` + "\n" +
		`{"type":"assistant","uuid":"a-2","sessionId":"sess-race","timestamp":"2026-12-22T14:55:39.195Z","message":{"id":"msg_2","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"Hi there!"}],"stop_reason":"end_turn"}}` + "\n"
	if err := os.WriteFile(p, []byte(complete), 0o600); err != nil {
		t.Fatal(err)
	}
	resDone, err := New().ParseTranscriptWithOptions(p, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions(done): %v", err)
	}
	if len(resDone.Turns) != 1 || resDone.SkippedUnfinalized != 0 || len(resDone.Turns[0].LLMCalls) != 2 {
		t.Fatalf("expected 1 finalized turn with 2 LLM calls, got turns=%d skipped=%d", len(resDone.Turns), resDone.SkippedUnfinalized)
	}
}

func TestParseTranscriptUsesAPIRequestTimestampAndResponseModel(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u-1","sessionId":"sess-req-ts","timestamp":"2026-12-22T14:55:47.176Z","message":{"role":"user","content":"hello"}}`,
		`{"type":"api-request","sessionId":"sess-req-ts","id":"req-1","timestamp":"2026-12-22T14:55:47.270Z","querySource":"repl_main_thread"}`,
		`{"type":"assistant","uuid":"a-1","sessionId":"sess-req-ts","timestamp":"2026-12-22T14:55:51.464Z","requestRef":"req-1","message":{"id":"msg_1","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"world"}],"stop_reason":"end_turn"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "req-ts.jsonl")
	if err := os.WriteFile(p, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 || len(turns[0].LLMCalls) != 1 {
		t.Fatalf("expected 1 turn with 1 LLM call, got %+v", turns)
	}
	call := turns[0].LLMCalls[0]
	if call.TimingEstimated {
		t.Fatalf("expected TimingEstimated=false when api-request timestamp is present")
	}
	if call.StartTime.Format("15:04:05.000") != "14:55:47.270" || call.EndTime.Format("15:04:05.000") != "14:55:51.464" {
		t.Fatalf("expected exact timing 14:55:47.270->14:55:51.464, got %s->%s",
			call.StartTime.Format("15:04:05.000"), call.EndTime.Format("15:04:05.000"))
	}
	if call.Model != "claude-opus-5-5" || call.ResponseModel != "claude-opus-5-5" {
		t.Fatalf("expected Model and ResponseModel = claude-opus-5-5, got model=%q respModel=%q", call.Model, call.ResponseModel)
	}
}
