package opencode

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
	t.Setenv(EnvOpenCodeConfigDir, "")

	opts := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}
	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	wantPath := filepath.Join(home, ".config", "opencode", "plugins", bridgeFilename)
	if res.ConfigPath != wantPath {
		t.Fatalf("got ConfigPath %s, want %s", res.ConfigPath, wantPath)
	}

	chk := ad.Check(opts)
	if !chk.Installed {
		t.Fatalf("expected Installed=true, got false (%s)", chk.Detail)
	}

	data, err := os.ReadFile(res.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if !strings.Contains(content, `"/usr/local/bin/traceslice-agent-tracing"`) {
		t.Fatalf("plugin missing binary path:\n%s", content)
	}
	if !strings.Contains(content, `id: "traceslice-tracing"`) || !strings.Contains(content, `async setup(ctx: any)`) {
		t.Fatalf("plugin missing OpenCode v2 default definition (id + setup):\n%s", content)
	}

	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if chk := ad.Check(opts); chk.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}
}

func TestParseHookStdinAndSnapshotParse(t *testing.T) {
	snapDir := t.TempDir()
	ad := &Adapter{SnapshotDir: snapDir}

	payload := `{
		"session_id": "ses_abc123",
		"cwd": "/repo/project",
		"hook_event_name": "session.idle",
		"messages": [
			{
				"info": {
					"id": "msg_u1",
					"sessionID": "ses_abc123",
					"role": "user",
					"time": {"created": 1766451600000}
				},
				"parts": [
					{"type": "text", "text": "Run tests"}
				]
			},
			{
				"info": {
					"id": "msg_a1",
					"sessionID": "ses_abc123",
					"role": "assistant",
					"providerID": "anthropic",
					"modelID": "claude-sonnet-4-5",
					"finish": "tool-calls",
					"time": {"created": 1766451601000, "completed": 1766451603000},
					"tokens": {"input": 200, "output": 50, "reasoning": 20, "cache": {"read": 800, "write": 100}}
				},
				"parts": [
					{"type": "reasoning", "text": "Let's run go test."},
					{
						"type": "tool",
						"tool": "bash",
						"callID": "call_bash_1",
						"state": {
							"status": "completed",
							"input": {"command": "go test ./..."},
							"output": "PASS",
							"time": {"start": 1766451601500, "end": 1766451602500}
						}
					}
				]
			},
			{
				"info": {
					"id": "msg_a2",
					"sessionID": "ses_abc123",
					"role": "assistant",
					"providerID": "anthropic",
					"modelID": "claude-sonnet-4-5",
					"finish": "stop",
					"time": {"created": 1766451603500, "completed": 1766451604500},
					"tokens": {"input": 250, "output": 30, "cache": {"read": 900, "write": 0}}
				},
				"parts": [
					{"type": "text", "text": "All tests passed."}
				]
			}
		]
	}`

	ev, err := ad.ParseHookStdin([]byte(payload))
	if err != nil {
		t.Fatalf("ParseHookStdin failed: %v", err)
	}
	if ev.SessionID != "ses_abc123" || ev.CWD != "/repo/project" {
		t.Fatalf("unexpected HookEvent: %+v", ev)
	}
	if ev.TranscriptPath == "" {
		t.Fatalf("expected snapshot TranscriptPath to be populated")
	}

	resolved, err := ad.ResolveTranscript(ev)
	if err != nil {
		t.Fatalf("ResolveTranscript failed: %v", err)
	}
	if resolved != ev.TranscriptPath {
		t.Fatalf("got %s, want %s", resolved, ev.TranscriptPath)
	}

	res, err := ad.ParseTranscriptWithOptions(resolved, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions failed: %v", err)
	}
	if len(res.Turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(res.Turns))
	}

	turn := res.Turns[0]
	if turn.AgentName != "opencode" || turn.SessionID != "ses_abc123" || turn.TurnID != "msg_u1:msg_a2" {
		t.Fatalf("unexpected turn identity: %+v", turn)
	}
	if turn.UserInput != "Run tests" || turn.FinalOutput != "All tests passed." {
		t.Fatalf("unexpected turn IO: in=%q out=%q", turn.UserInput, turn.FinalOutput)
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLMCalls, got %d", len(turn.LLMCalls))
	}
	if turn.LLMCalls[0].Usage.Input != 1100 || turn.LLMCalls[0].Usage.Output != 70 || turn.LLMCalls[0].Usage.CacheRead != 800 || turn.LLMCalls[0].Usage.CacheWrite != 100 || turn.LLMCalls[0].Usage.Reasoning != 20 {
		t.Fatalf("unexpected inclusive usage on LLMCalls[0]: %+v", turn.LLMCalls[0].Usage)
	}
	if turn.LLMCalls[0].FinishReason != "tool_calls" {
		t.Fatalf("expected finish_reason=tool_calls, got %q", turn.LLMCalls[0].FinishReason)
	}
	if len(turn.ToolCalls) != 1 {
		t.Fatalf("expected 1 ToolCall, got %d", len(turn.ToolCalls))
	}
	if turn.ToolCalls[0].CallID != "call_bash_1" || turn.ToolCalls[0].Name != "bash" || turn.ToolCalls[0].Result != "PASS" || turn.ToolCalls[0].IsError {
		t.Fatalf("unexpected ToolCall[0]: %+v", turn.ToolCalls[0])
	}
}
