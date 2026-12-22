package grokbuild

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
