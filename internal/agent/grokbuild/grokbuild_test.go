package grokbuild

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

func TestInstallCheckUninstall(t *testing.T) {
	home := t.TempDir()
	ad := &Adapter{HomeDir: home, BufferDir: filepath.Join(home, "buf")}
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

func decodeJSONStrict(t *testing.T, data []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode json: %v\n%s", err, string(data))
	}
	return m
}

func TestInstallUninstallPreservesThirdPartyHooksAndLegacyCursor(t *testing.T) {
	home := t.TempDir()
	cursorDir := filepath.Join(home, ".cursor")
	if err := os.MkdirAll(cursorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(cursorDir, "hooks.json")

	// Pre-existing config with third-party hooks carrying type, timeout, matcher, and unknown fields,
	// plus legacy `hook cursor` entries positioned between third-party hooks.
	origWithLegacy := `{
  "version": 1,
  "custom_top_level": {"enabled": true, "retries": 3},
  "hooks": {
    "preToolUse": [
      {
        "type": "command",
        "command": "/usr/local/bin/lint-check",
        "matcher": "Edit|Write",
        "timeout": 10,
        "x_custom": {"nested": [1, 2]}
      }
    ],
    "beforeSubmitPrompt": [
      {
        "type": "command",
        "command": "/opt/third-party/before-prompt",
        "timeout": 30,
        "matcher": ".*",
        "async": true
      },
      {
        "command": "/old/bin/traceslice-agent-tracing hook cursor"
      }
    ],
    "stop": [
      {
        "type": "command",
        "command": "/opt/third-party/stop-first",
        "timeout": 20,
        "matcher": "all",
        "env": {"FOO": "bar"}
      },
      {
        "command": "/old/bin/traceslice-agent-tracing hook cursor"
      },
      {
        "type": "prompt",
        "command": "/opt/third-party/stop-last",
        "timeout": 45,
        "unknown_flag": "keep-me"
      }
    ]
  }
}`
	if err := os.WriteFile(hooksPath, []byte(origWithLegacy), 0o600); err != nil {
		t.Fatal(err)
	}

	// Expected state after uninstalling all TraceSlice hooks (legacy or current).
	expectedWithoutOurs := `{
  "version": 1,
  "custom_top_level": {"enabled": true, "retries": 3},
  "hooks": {
    "preToolUse": [
      {
        "type": "command",
        "command": "/usr/local/bin/lint-check",
        "matcher": "Edit|Write",
        "timeout": 10,
        "x_custom": {"nested": [1, 2]}
      }
    ],
    "beforeSubmitPrompt": [
      {
        "type": "command",
        "command": "/opt/third-party/before-prompt",
        "timeout": 30,
        "matcher": ".*",
        "async": true
      }
    ],
    "stop": [
      {
        "type": "command",
        "command": "/opt/third-party/stop-first",
        "timeout": 20,
        "matcher": "all",
        "env": {"FOO": "bar"}
      },
      {
        "type": "prompt",
        "command": "/opt/third-party/stop-last",
        "timeout": 45,
        "unknown_flag": "keep-me"
      }
    ]
  }
}`

	ad := &Adapter{HomeDir: home, BufferDir: filepath.Join(home, "buf")}
	opts1 := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}
	opts2 := agent.InstallOptions{BinaryPath: "/opt/new/traceslice-agent-tracing", Scope: "global"}

	// First Install upgrades legacy `hook cursor` in-place.
	if _, err := ad.Install(opts1); err != nil {
		t.Fatalf("Install #1: %v", err)
	}
	if chk := ad.Check(opts1); !chk.Installed {
		t.Fatalf("expected Installed=true after Install #1, got %+v", chk)
	}

	// Second Install (idempotency + binary path update) must not duplicate hooks or lose fields.
	if _, err := ad.Install(opts2); err != nil {
		t.Fatalf("Install #2: %v", err)
	}
	afterInstallRaw, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	afterInstall := decodeJSONStrict(t, afterInstallRaw)
	hooksMap := afterInstall["hooks"].(map[string]any)
	stopHooks := hooksMap["stop"].([]any)
	if len(stopHooks) != 3 {
		t.Fatalf("expected 3 stop hooks (2 third-party + 1 upgraded TraceSlice), got %d: %s", len(stopHooks), string(afterInstallRaw))
	}
	// Verify relative order was preserved: third-party first, TraceSlice in middle, third-party last.
	if stopHooks[0].(map[string]any)["command"] != "/opt/third-party/stop-first" ||
		stopHooks[0].(map[string]any)["timeout"] != json.Number("20") ||
		stopHooks[0].(map[string]any)["matcher"] != "all" {
		t.Fatalf("first third-party stop hook mutated: %#v", stopHooks[0])
	}
	if stopHooks[1].(map[string]any)["command"] != "/opt/new/traceslice-agent-tracing hook grok-build" {
		t.Fatalf("expected upgraded TraceSlice hook at index 1, got: %#v", stopHooks[1])
	}
	if stopHooks[2].(map[string]any)["command"] != "/opt/third-party/stop-last" ||
		stopHooks[2].(map[string]any)["type"] != "prompt" ||
		stopHooks[2].(map[string]any)["unknown_flag"] != "keep-me" {
		t.Fatalf("last third-party stop hook mutated: %#v", stopHooks[2])
	}

	// Uninstall removes only TraceSlice hooks; remaining config must be losslessly identical.
	if err := ad.Uninstall(opts2); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if chk := ad.Check(opts2); chk.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}
	afterUninstallRaw, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	got := decodeJSONStrict(t, afterUninstallRaw)
	want := decodeJSONStrict(t, []byte(expectedWithoutOurs))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("config after Uninstall mismatch:\ngot:  %s\nwant: %s", string(afterUninstallRaw), expectedWithoutOurs)
	}

	// Direct Uninstall on legacy `hook cursor` without prior Install must also clean up losslessly.
	if err := os.WriteFile(hooksPath, []byte(origWithLegacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ad.Uninstall(opts1); err != nil {
		t.Fatalf("Uninstall legacy: %v", err)
	}
	afterLegacyUninstallRaw, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	gotLegacy := decodeJSONStrict(t, afterLegacyUninstallRaw)
	if !reflect.DeepEqual(gotLegacy, want) {
		t.Fatalf("config after legacy Uninstall mismatch:\ngot:  %s\nwant: %s", string(afterLegacyUninstallRaw), expectedWithoutOurs)
	}
}

func TestBufferAndMergeWithTranscript(t *testing.T) {
	tmp := t.TempDir()
	ad := &Adapter{HomeDir: tmp, BufferDir: filepath.Join(tmp, "buf")}

	// Simulate intermediate Grok Build hooks buffering events.
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-cur-1","hook_event_name":"beforeSubmitPrompt","prompt":"run tests"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-cur-1","hook_event_name":"afterShellExecution","command":"go test ./...","output":"ok","exit_code":0}`)); err != nil {
		t.Fatal(err)
	}

	// Simulate Grok Build transcript file for the same conversation.
	tp := filepath.Join(tmp, "conv-cur-1.jsonl")
	transcript := strings.Join([]string{
		`{"id":"m1","role":"user","timestamp":"2026-12-21T10:00:00Z","content":"run tests"}`,
		`{"id":"m2","role":"assistant","model":"claude-sonnet-4-6","timestamp":"2026-12-21T10:00:05Z","content":"Tests passed."}`,
	}, "\n")
	if err := os.WriteFile(tp, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := ad.ParseTranscript(tp)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	if turns[0].UserInput != "run tests" || turns[0].FinalOutput != "Tests passed." {
		t.Fatalf("unexpected turn: %+v", turns[0])
	}
	if len(turns[0].ToolCalls) != 1 || turns[0].ToolCalls[0].Name != "shell" || turns[0].ToolCalls[0].Result != "ok" {
		t.Fatalf("expected merged buffered shell tool call, got %+v", turns[0].ToolCalls)
	}
}

func TestRealNestedGrokBuildTranscriptAndMultiTurnBufferMerge(t *testing.T) {
	tmp := t.TempDir()
	ad := &Adapter{HomeDir: tmp, BufferDir: filepath.Join(tmp, "buf")}

	// Turn 1 buffered hooks (using real Grok Build / Cursor v1 spec fields: stdout/stderr/duration/edits/result_json)
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-real-1","hook_event_name":"beforeSubmitPrompt","cwd":"/tmp/proj","prompt":"first task"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-real-1","hook_event_name":"afterShellExecution","command":"ls","stdout":"a.go","exit_code":0,"duration":250}`)); err != nil {
		t.Fatal(err)
	}
	// Turn 2 buffered hooks
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-real-1","hook_event_name":"beforeSubmitPrompt","cwd":"/tmp/proj","prompt":"second task"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-real-1","hook_event_name":"afterMCPExecution","mcp_server_name":"git","tool_name":"status","tool_input":{"path":"."},"result_json":{"clean":true},"duration":120}`)); err != nil {
		t.Fatal(err)
	}

	// Real Grok Build nested transcript format (role + message.content + turn_ended)
	tp := filepath.Join(tmp, "conv-real-1.jsonl")
	transcript := strings.Join([]string{
		`{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Tuesday, Sep 1, 2026, 11:23 PM</timestamp>\nfirst task"}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Checking files."},{"type":"tool_use","name":"Read","input":{"path":"a.go"}}]}}`,
		`{"type":"turn_ended","status":"completed"}`,
		`{"role":"user","message":{"content":[{"type":"text","text":"<user_query>second task</user_query>"}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"All clean."}]}}`,
		`{"type":"turn_ended","status":"aborted","error":"cancelled by user"}`,
	}, "\n")
	if err := os.WriteFile(tp, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := ad.ParseTranscript(tp)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(turns))
	}
	if turns[0].UserInput != "first task" || turns[0].FinalOutput != "Checking files." || turns[0].CWD != "/tmp/proj" {
		t.Fatalf("unexpected turn 0: %+v", turns[0])
	}
	// Turn 0 should have Read (from transcript) + shell (from turn 0 buffer only, NOT turn 1's MCP!)
	if len(turns[0].ToolCalls) != 2 || turns[0].ToolCalls[0].Name != "Read" || turns[0].ToolCalls[1].Name != "shell" || turns[0].ToolCalls[1].Result != "a.go" {
		t.Fatalf("unexpected turn 0 tool calls: %+v", turns[0].ToolCalls)
	}
	// Turn 1 should have ONLY git/status MCP tool + Aborted=true
	if turns[1].UserInput != "second task" || !turns[1].Aborted || turns[1].StatusMessage != "cancelled by user" {
		t.Fatalf("unexpected turn 1: %+v", turns[1])
	}
	if turns[0].Name != "grok-build.turn #1" || turns[0].Metadata["grok-build.turn_number"] != "1" {
		t.Fatalf("unexpected turn 0 name/meta: name=%q meta=%v", turns[0].Name, turns[0].Metadata)
	}
	if turns[1].Name != "grok-build.turn #2" || turns[1].Metadata["grok-build.turn_number"] != "2" {
		t.Fatalf("unexpected turn 1 name/meta: name=%q meta=%v", turns[1].Name, turns[1].Metadata)
	}
	if len(turns[1].ToolCalls) != 1 || turns[1].ToolCalls[0].Name != "git/status" || !strings.Contains(turns[1].ToolCalls[0].Result, "clean") {
		t.Fatalf("unexpected turn 1 tool calls: %+v", turns[1].ToolCalls)
	}
}

func TestPostToolUseModelUsageAndTimingEnrichment(t *testing.T) {
	tmp := t.TempDir()
	ad := &Adapter{HomeDir: tmp, BufferDir: filepath.Join(tmp, "buf")}

	// Simulate real-time hook sequence: beforeSubmitPrompt -> postToolUse (Read, Glob) -> afterAgentResponse -> stop.
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-enrich-1","hook_event_name":"beforeSubmitPrompt","cwd":"/tmp/proj","model":"grok-4.6","prompt":"inspect repo"}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-enrich-1","hook_event_name":"postToolUse","model":"grok-4.6","tool_name":"Read","tool_input":{"path":"main.go"},"tool_output":"package main\nfunc main() {}","duration":12}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-enrich-1","hook_event_name":"postToolUse","model":"grok-4.6","tool_name":"Glob","tool_input":{"glob_pattern":"*.go"},"tool_response":"main.go\ngo.mod","duration":8}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-enrich-1","hook_event_name":"afterAgentResponse","model":"grok-4.6","usage":{"input_tokens":1200,"output_tokens":180,"cache_read_input_tokens":400,"reasoning_tokens":50}}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-enrich-1","hook_event_name":"stop","model":"grok-4.6","status":"completed"}`)); err != nil {
		t.Fatal(err)
	}

	// Real Grok Build transcript format: NO model, NO usage, NO timestamps, NO tool_result.
	tp := filepath.Join(tmp, "conv-enrich-1.jsonl")
	transcript := strings.Join([]string{
		`{"role":"user","message":{"content":[{"type":"text","text":"<user_query>inspect repo</user_query>"}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"path":"main.go"}},{"type":"tool_use","name":"Glob","input":{"glob_pattern":"*.go"}}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Repo inspected."}]}}`,
		`{"type":"turn_ended","status":"completed"}`,
	}, "\n")
	if err := os.WriteFile(tp, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := ad.ParseTranscript(tp)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	turn := turns[0]
	if !turn.EndTime.After(turn.StartTime) {
		t.Fatalf("expected positive turn duration, got start=%v end=%v", turn.StartTime, turn.EndTime)
	}
	// Tool calls must be enriched in-place (not duplicated!) with outputs and positive durations.
	if len(turn.ToolCalls) != 2 {
		t.Fatalf("expected 2 merged tool calls (no duplicates), got %d: %+v", len(turn.ToolCalls), turn.ToolCalls)
	}
	if turn.ToolCalls[0].Name != "Read" || !strings.Contains(turn.ToolCalls[0].Result, "package main") || !turn.ToolCalls[0].EndTime.After(turn.ToolCalls[0].StartTime) {
		t.Fatalf("Read tool call not enriched: %+v", turn.ToolCalls[0])
	}
	if turn.ToolCalls[1].Name != "Glob" || !strings.Contains(turn.ToolCalls[1].Result, "go.mod") || !turn.ToolCalls[1].EndTime.After(turn.ToolCalls[1].StartTime) {
		t.Fatalf("Glob tool call not enriched: %+v", turn.ToolCalls[1])
	}
	// LLM calls must have model, provider, usage, and non-zero durations.
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLM calls, got %d", len(turn.LLMCalls))
	}
	for i, lc := range turn.LLMCalls {
		if lc.Model != "grok-4.6" || lc.Provider != "xai" {
			t.Fatalf("llm[%d] missing model/provider: model=%q provider=%q", i, lc.Model, lc.Provider)
		}
		if !lc.EndTime.After(lc.StartTime) {
			t.Fatalf("llm[%d] has zero duration: start=%v end=%v", i, lc.StartTime, lc.EndTime)
		}
	}
	lastLLM := turn.LLMCalls[len(turn.LLMCalls)-1]
	if lastLLM.Usage.Input != 1200 || lastLLM.Usage.Output != 180 || lastLLM.Usage.CacheRead != 400 || lastLLM.Usage.Reasoning != 50 {
		t.Fatalf("unexpected usage on last LLM call: %+v", lastLLM.Usage)
	}
}

func TestVSCDBEnrichmentPopulatesModelTimingAndToolResults(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI not available")
	}
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "state.vscdb")
	cid := "11111111-2222-3333-4444-555555555555"

	composerJSON := `{
		"contextTokensUsed": 42000,
		"modelConfig": {
			"modelName": "grok-4.6",
			"selectedModels": [{"modelId": "grok-4.6", "parameters": [{"id": "effort", "value": "high"}]}]
		},
		"fullConversationHeadersOnly": [
			{"bubbleId": "b1", "type": 1, "createdAt": "2026-12-22T08:00:00.000Z"},
			{"bubbleId": "b2", "type": 2, "createdAt": "2026-12-22T08:00:02.000Z"},
			{"bubbleId": "b3", "type": 2, "createdAt": "2026-12-22T08:00:02.100Z"},
			{"bubbleId": "b4", "type": 2, "createdAt": "2026-12-22T08:00:02.350Z"},
			{"bubbleId": "b5", "type": 2, "createdAt": "2026-12-22T08:00:05.000Z"}
		]
	}`
	b1JSON := `{"type":1,"createdAt":"2026-12-22T08:00:00.000Z","modelInfo":{"modelName":"grok-4.6"}}`
	b2JSON := `{"type":2,"createdAt":"2026-12-22T08:00:02.000Z","text":"Reading file."}`
	b3JSON := `{"type":2,"createdAt":"2026-12-22T08:00:02.100Z","toolFormerData":{"toolCallId":"call-1","name":"read_file_v2","status":"completed","rawArgs":"{\"path\":\"a.go\"}","result":"{\"totalLinesInFile\":42}"}}`
	b4JSON := `{"type":2,"createdAt":"2026-12-22T08:00:02.350Z","toolFormerData":{"toolCallId":"call-2","name":"glob_file_search","status":"completed","rawArgs":"{\"glob_pattern\":\"*.go\"}","result":"{\"files\":[\"a.go\"]}"}}`
	b5JSON := `{"type":2,"createdAt":"2026-12-22T08:00:05.000Z","text":"Done.","tokenCount":{"inputTokens":900,"outputTokens":100}}`

	sqlStmt := strings.Join([]string{
		"CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value TEXT);",
		"INSERT INTO cursorDiskKV VALUES ('composerData:" + cid + "', '" + strings.ReplaceAll(composerJSON, "'", "''") + "');",
		"INSERT INTO cursorDiskKV VALUES ('bubbleId:" + cid + ":b1', '" + strings.ReplaceAll(b1JSON, "'", "''") + "');",
		"INSERT INTO cursorDiskKV VALUES ('bubbleId:" + cid + ":b2', '" + strings.ReplaceAll(b2JSON, "'", "''") + "');",
		"INSERT INTO cursorDiskKV VALUES ('bubbleId:" + cid + ":b3', '" + strings.ReplaceAll(b3JSON, "'", "''") + "');",
		"INSERT INTO cursorDiskKV VALUES ('bubbleId:" + cid + ":b4', '" + strings.ReplaceAll(b4JSON, "'", "''") + "');",
		"INSERT INTO cursorDiskKV VALUES ('bubbleId:" + cid + ":b5', '" + strings.ReplaceAll(b5JSON, "'", "''") + "');",
	}, "\n")
	cmd := exec.Command("sqlite3", dbPath, sqlStmt)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create test sqlite db: %v (%s)", err, string(out))
	}

	tp := filepath.Join(tmp, cid+".jsonl")
	transcript := strings.Join([]string{
		`{"role":"user","message":{"content":[{"type":"text","text":"<user_query>check a.go</user_query>"}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Reading file."},{"type":"tool_use","name":"Read","input":{"path":"a.go"}},{"type":"tool_use","name":"Glob","input":{"glob_pattern":"*.go"}}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Done."}]}}`,
		`{"type":"turn_ended","status":"completed"}`,
	}, "\n")
	if err := os.WriteFile(tp, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := &Adapter{HomeDir: tmp, BufferDir: filepath.Join(tmp, "buf"), StateDBPath: dbPath}
	turns, err := ad.ParseTranscript(tp)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	turn := turns[0]
	if turn.ReasoningEffort != "high" {
		t.Fatalf("expected reasoning_effort=high, got %q", turn.ReasoningEffort)
	}
	if turn.Metadata["grok-build.context_tokens_used"] != "42000" {
		t.Fatalf("expected context_tokens_used=42000, got %v", turn.Metadata)
	}
	if d := turn.EndTime.Sub(turn.StartTime); d != 5*time.Second {
		t.Fatalf("expected turn duration 5s, got %v", d)
	}
	if len(turn.ToolCalls) != 2 {
		t.Fatalf("expected 2 tool calls, got %d", len(turn.ToolCalls))
	}
	if !strings.Contains(turn.ToolCalls[0].Result, "totalLinesInFile") || turn.ToolCalls[0].EndTime.Sub(turn.ToolCalls[0].StartTime) != 250*time.Millisecond {
		t.Fatalf("unexpected Read tool call: %+v", turn.ToolCalls[0])
	}
	if !strings.Contains(turn.ToolCalls[1].Result, "a.go") {
		t.Fatalf("unexpected Glob tool call: %+v", turn.ToolCalls[1])
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLM calls, got %d", len(turn.LLMCalls))
	}
	for i, lc := range turn.LLMCalls {
		if lc.Model != "grok-4.6" || lc.Provider != "xai" {
			t.Fatalf("llm[%d] unexpected model/provider: %q / %q", i, lc.Model, lc.Provider)
		}
		if !lc.EndTime.After(lc.StartTime) {
			t.Fatalf("llm[%d] zero duration: start=%v end=%v", i, lc.StartTime, lc.EndTime)
		}
	}
	if turn.LLMCalls[1].Usage.Input != 900 || turn.LLMCalls[1].Usage.Output != 100 {
		t.Fatalf("unexpected llm[1] usage: %+v", turn.LLMCalls[1].Usage)
	}
}

func TestGlobAsGrepOutOfOrderReadsAndStopUsageDedup(t *testing.T) {
	tmp := t.TempDir()
	bufDir := filepath.Join(tmp, "buf")
	if err := os.MkdirAll(bufDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sid := "conv-turn2-real"

	// Exact reproduction of real Grok Build hook buffer:
	// - Glob tool_use in transcript fires postToolUse as Grep(pattern="", glob="**/...", output_mode="files_with_matches")
	// - Parallel Read calls complete out of order (README.md finishes before README.zh-CN.md)
	// - Both afterAgentResponse and stop emit the same cumulative turn usage (must NOT double count)
	bufLines := strings.Join([]string{
		`{"timestamp":"2026-12-22T14:23:32.160822Z","conversation_id":"conv-turn2-real","hook_event_name":"beforeSubmitPrompt","cwd":"/repo","model":"grok-4.7-medium","prompt":"intro"}`,
		`{"timestamp":"2026-12-22T14:23:34.851428Z","conversation_id":"conv-turn2-real","hook_event_name":"postToolUse","model":"grok-4.7","output":"{\"pattern\":\"\",\"success\":true}","duration_ms":8.072,"tool_name":"Grep","tool_use_id":"call-1\nfc-1","tool_input":{"pattern":"","glob":"**/pyproject.toml","output_mode":"files_with_matches"}}`,
		`{"timestamp":"2026-12-22T14:23:34.857958Z","conversation_id":"conv-turn2-real","hook_event_name":"postToolUse","model":"grok-4.7","output":"{\"pattern\":\"\",\"success\":true}","duration_ms":9.094,"tool_name":"Grep","tool_use_id":"call-2\nfc-2","tool_input":{"pattern":"","glob":"**/README*","output_mode":"files_with_matches"}}`,
		`{"timestamp":"2026-12-22T14:23:34.858048Z","conversation_id":"conv-turn2-real","hook_event_name":"postToolUse","model":"grok-4.7","output":"{\"pattern\":\"\",\"success\":true}","duration_ms":8.101,"tool_name":"Grep","tool_use_id":"call-3\nfc-3","tool_input":{"pattern":"","glob":"**/package.json","output_mode":"files_with_matches"}}`,
		`{"timestamp":"2026-12-22T14:23:34.859155Z","conversation_id":"conv-turn2-real","hook_event_name":"postToolUse","model":"grok-4.7","output":"{\"pattern\":\"\",\"success\":true}","duration_ms":10.028,"tool_name":"Grep","tool_use_id":"call-4\nfc-4","tool_input":{"pattern":"","glob":"**/*.md","output_mode":"files_with_matches"}}`,
		`{"timestamp":"2026-12-22T14:23:36.288300Z","conversation_id":"conv-turn2-real","hook_event_name":"postToolUse","model":"grok-4.7","output":"{\"file_path\":\"/repo/README.md\",\"content_length\":4587}","duration_ms":5.372,"tool_name":"Read","tool_use_id":"call-5\nfc-5","tool_input":{"file_path":"/repo/README.md"}}`,
		`{"timestamp":"2026-12-22T14:23:36.288520Z","conversation_id":"conv-turn2-real","hook_event_name":"postToolUse","model":"grok-4.7","output":"{\"file_path\":\"/repo/README.zh-CN.md\",\"content_length\":5024}","duration_ms":5.522,"tool_name":"Read","tool_use_id":"call-6\nfc-6","tool_input":{"file_path":"/repo/README.zh-CN.md"}}`,
		`{"timestamp":"2026-12-22T14:23:36.292250Z","conversation_id":"conv-turn2-real","hook_event_name":"postToolUse","model":"grok-4.7","output":"{\"pattern\":\"\",\"success\":true}","duration_ms":10.548,"tool_name":"Grep","tool_use_id":"call-7\nfc-7","tool_input":{"pattern":"","glob":"**/*","output_mode":"files_with_matches"}}`,
		`{"timestamp":"2026-12-22T14:23:39.856590Z","conversation_id":"conv-turn2-real","hook_event_name":"afterAgentResponse","model":"grok-4.7-medium","usage":{"Input":56443,"Output":509,"Total":56952}}`,
		`{"timestamp":"2026-12-22T14:23:39.875486Z","conversation_id":"conv-turn2-real","hook_event_name":"stop","model":"grok-4.7-medium","usage":{"Input":56443,"Output":509,"Total":56952}}`,
	}, "\n")
	if err := os.WriteFile(filepath.Join(bufDir, sid+".jsonl"), []byte(bufLines+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tp := filepath.Join(tmp, sid+".jsonl")
	transcript := strings.Join([]string{
		`{"role":"user","message":{"content":[{"type":"text","text":"<user_query>intro</user_query>"}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"checking"},{"type":"tool_use","name":"Glob","input":{"glob_pattern":"README*"}},{"type":"tool_use","name":"Glob","input":{"glob_pattern":"package.json"}},{"type":"tool_use","name":"Glob","input":{"glob_pattern":"pyproject.toml"}},{"type":"tool_use","name":"Glob","input":{"glob_pattern":"*.md"}}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"path":"/repo/README.zh-CN.md","limit":150}},{"type":"tool_use","name":"Read","input":{"path":"/repo/README.md","limit":120}},{"type":"tool_use","name":"Glob","input":{"glob_pattern":"*"}}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Summary done."}]}}`,
		`{"type":"turn_ended","status":"success"}`,
	}, "\n")
	if err := os.WriteFile(tp, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := &Adapter{HomeDir: tmp, BufferDir: bufDir}
	turns, err := ad.ParseTranscript(tp)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	turn := turns[0]

	// 1. Must have exactly 7 tool calls (no 5 duplicate Grep spans!).
	if len(turn.ToolCalls) != 7 {
		t.Fatalf("expected exactly 7 tool calls, got %d: %+v", len(turn.ToolCalls), turn.ToolCalls)
	}
	// 2. Every tool call must have non-empty Result and short real duration (< 1s).
	for i, tc := range turn.ToolCalls {
		if tc.Result == "" {
			t.Fatalf("tool[%d] (%s) has empty result", i, tc.Name)
		}
		d := tc.EndTime.Sub(tc.StartTime)
		if d <= 0 || d > time.Second {
			t.Fatalf("tool[%d] (%s) has unexpected duration %v", i, tc.Name, d)
		}
	}
	// 3. Out-of-order parallel Read outputs must NOT be swapped!
	if !strings.Contains(turn.ToolCalls[4].Arguments, "README.zh-CN.md") || !strings.Contains(turn.ToolCalls[4].Result, "README.zh-CN.md") {
		t.Fatalf("Read[0] output swapped: args=%s result=%s", turn.ToolCalls[4].Arguments, turn.ToolCalls[4].Result)
	}
	if !strings.Contains(turn.ToolCalls[5].Arguments, "README.md") || !strings.Contains(turn.ToolCalls[5].Result, "/repo/README.md\"") {
		t.Fatalf("Read[1] output swapped: args=%s result=%s", turn.ToolCalls[5].Arguments, turn.ToolCalls[5].Result)
	}
	// 4. Token usage must NOT be doubled across afterAgentResponse + stop.
	var sumIn, sumOut int64
	for _, lc := range turn.LLMCalls {
		sumIn += lc.Usage.Input
		sumOut += lc.Usage.Output
	}
	if sumIn != 56443 || sumOut != 509 {
		t.Fatalf("expected total turn tokens 56443/509 (no double count), got %d/%d", sumIn, sumOut)
	}
	// 5. All 3 LLM calls must have non-overlapping sequential timing.
	if len(turn.LLMCalls) != 3 {
		t.Fatalf("expected 3 LLM calls, got %d", len(turn.LLMCalls))
	}
	for i, lc := range turn.LLMCalls {
		if !lc.EndTime.After(lc.StartTime) {
			t.Fatalf("llm[%d] zero duration: start=%v end=%v", i, lc.StartTime, lc.EndTime)
		}
		if i > 0 && lc.StartTime.Before(turn.LLMCalls[i-1].EndTime) {
			t.Fatalf("llm[%d] overlaps llm[%d]: prevEnd=%v curStart=%v", i, i-1, turn.LLMCalls[i-1].EndTime, lc.StartTime)
		}
	}
	// 6. Subsequent LLM calls must include role="tool" result messages for preceding tool_calls.
	// LLM[1] follows LLM[0] which emitted 4 Glob tool calls -> last 4 input messages must be role="tool".
	in1 := turn.LLMCalls[1].Input
	if len(in1) < 6 {
		t.Fatalf("expected >=6 input messages on llm[1] (user + assistant + 4 tool results), got %d", len(in1))
	}
	for k := 0; k < 4; k++ {
		msg := in1[len(in1)-4+k]
		wantID := turn.ToolCalls[k].CallID
		if msg.Role != "tool" || msg.ToolCallID != wantID || msg.Content == "" {
			t.Fatalf("llm[1] trailing tool message[%d] mismatch: got %+v, want role=tool id=%q non-empty content", k, msg, wantID)
		}
	}
	// LLM[2] follows LLM[1] which emitted 2 Read + 1 Glob -> last 3 input messages must be role="tool" with matched outputs.
	in2 := turn.LLMCalls[2].Input
	if len(in2) < 10 {
		t.Fatalf("expected >=10 input messages on llm[2], got %d", len(in2))
	}
	last3 := in2[len(in2)-3:]
	if last3[0].Role != "tool" || last3[0].ToolCallID != turn.ToolCalls[4].CallID || !strings.Contains(last3[0].Content, "README.zh-CN.md") {
		t.Fatalf("llm[2] tool result[0] mismatch: %+v", last3[0])
	}
	if last3[1].Role != "tool" || last3[1].ToolCallID != turn.ToolCalls[5].CallID || !strings.Contains(last3[1].Content, "/repo/README.md\"") {
		t.Fatalf("llm[2] tool result[1] mismatch: %+v", last3[1])
	}
	if last3[2].Role != "tool" || last3[2].ToolCallID != turn.ToolCalls[6].CallID || last3[2].Content == "" {
		t.Fatalf("llm[2] tool result[2] mismatch: %+v", last3[2])
	}
}
