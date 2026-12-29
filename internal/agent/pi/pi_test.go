package pi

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
	t.Setenv(EnvPiDir, "")

	opts := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}
	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	wantPath := filepath.Join(home, ".pi", "agent", "extensions", bridgeFilename)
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
	if !strings.Contains(string(data), `"/usr/local/bin/traceslice-agent-tracing"`) {
		t.Fatalf("bridge missing binary path:\n%s", string(data))
	}

	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if chk := ad.Check(opts); chk.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}
}

func TestParseTreeSessionWithFork(t *testing.T) {
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "2026-12-23_sess-pi-1.jsonl")

	// Tree structure:
	//   root (m1 user) -> m2 assistant (toolUse) -> m3 toolResult -> m4 assistant (branch A final)
	//                                                             \-> m5 assistant (branch B forked final)
	lines := strings.Join([]string{
		`{"type":"session","id":"sess-pi-1","timestamp":"2026-12-23T01:00:00Z","cwd":"/repo/app"}`,
		`{"type":"model_change","id":"mc1","parentId":"","timestamp":"2026-12-23T01:00:00Z","provider":"anthropic","modelId":"claude-sonnet-4-5"}`,
		`{"type":"thinking_level_change","id":"tl1","parentId":"mc1","timestamp":"2026-12-23T01:00:00Z","thinkingLevel":"high"}`,
		`{"type":"message","id":"m1","parentId":"tl1","timestamp":"2026-12-23T01:00:01Z","message":{"role":"user","content":"Check go.mod","timestamp":1766451601000}}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-23T01:00:02Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","stopReason":"toolUse","timestamp":1766451602000,"usage":{"input":100,"output":40,"cacheRead":300,"cacheWrite":50,"totalTokens":490},"content":[{"type":"thinking","thinking":"Need to read go.mod"},{"type":"toolCall","id":"tc_1","name":"read","arguments":{"path":"go.mod"}}]}}`,
		`{"type":"message","id":"m3","parentId":"m2","timestamp":"2026-12-23T01:00:03Z","message":{"role":"toolResult","toolCallId":"tc_1","toolName":"read","isError":false,"timestamp":1766451603000,"content":[{"type":"text","text":"module example.com/app"}]}}`,
		`{"type":"message","id":"m4","parentId":"m3","timestamp":"2026-12-23T01:00:04Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","stopReason":"stop","timestamp":1766451604000,"usage":{"input":120,"output":20,"cacheRead":350,"cacheWrite":0,"totalTokens":490},"content":[{"type":"text","text":"Branch A answer"}]}}`,
		`{"type":"message","id":"m5","parentId":"m3","timestamp":"2026-12-23T01:00:05Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","stopReason":"stop","timestamp":1766451605000,"usage":{"input":120,"output":25,"cacheRead":350,"cacheWrite":0,"totalTokens":495},"content":[{"type":"text","text":"Branch B forked answer"}]}}`,
	}, "\n") + "\n"

	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	ad := &Adapter{RuntimeDir: t.TempDir()}

	// Simulate extension sending system_prompt, tools, and exact tool_timings on agent_end.
	hookJSON := `{
		"session_id": "sess-pi-1",
		"transcript_path": "` + strings.ReplaceAll(sessionPath, `\`, `\\`) + `",
		"leaf_id": "m4",
		"cwd": "/repo/app",
		"hook_event_name": "agent_end",
		"system_prompt": "You are Pi, a concise coding agent.",
		"tools": [
			{"name": "read", "description": "Read a file", "parameters": {"type": "object"}}
		],
		"tool_timings": {
			"tc_1": {"start": 1766451602800, "end": 1766451602950}
		}
	}`
	if _, err := ad.ParseHookStdin([]byte(hookJSON)); err != nil {
		t.Fatalf("ParseHookStdin failed: %v", err)
	}

	// Parse branch A by passing leaf_id = m4
	resA, err := ad.ParseTranscriptWithOptions(sessionPath, agent.ParseOptions{StoppedTurnID: "m4"})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions(m4) failed: %v", err)
	}
	if len(resA.Turns) != 1 {
		t.Fatalf("expected 1 turn on branch A, got %d", len(resA.Turns))
	}
	turnA := resA.Turns[0]
	if turnA.TurnID != "m1:m4" {
		t.Fatalf("unexpected branch A TurnID: %q", turnA.TurnID)
	}
	if turnA.Name != "pi.turn #1" {
		t.Fatalf("expected Name='pi.turn #1', got %q", turnA.Name)
	}
	if turnA.SystemPrompt != "You are Pi, a concise coding agent." {
		t.Fatalf("unexpected SystemPrompt: %q", turnA.SystemPrompt)
	}
	if len(turnA.ToolDefinitions) != 1 || turnA.ToolDefinitions[0].Name != "read" {
		t.Fatalf("unexpected ToolDefinitions: %+v", turnA.ToolDefinitions)
	}
	if turnA.FinalOutput != "Branch A answer" {
		t.Fatalf("unexpected branch A FinalOutput: %q", turnA.FinalOutput)
	}
	if turnA.ReasoningEffort != "high" {
		t.Fatalf("expected ReasoningEffort=high, got %q", turnA.ReasoningEffort)
	}
	if len(turnA.LLMCalls) != 2 || len(turnA.ToolCalls) != 1 {
		t.Fatalf("unexpected calls count: llm=%d tool=%d", len(turnA.LLMCalls), len(turnA.ToolCalls))
	}
	if turnA.LLMCalls[0].Usage.Input != 450 || turnA.LLMCalls[0].Usage.CacheRead != 300 || turnA.LLMCalls[0].Usage.CacheWrite != 50 {
		t.Fatalf("unexpected inclusive usage on LLMCalls[0]: %+v", turnA.LLMCalls[0].Usage)
	}
	if turnA.ToolCalls[0].Result != "module example.com/app" {
		t.Fatalf("unexpected ToolCall result: %+v", turnA.ToolCalls[0])
	}
	if dur := turnA.ToolCalls[0].EndTime.Sub(turnA.ToolCalls[0].StartTime).Milliseconds(); dur != 150 {
		t.Fatalf("expected exact tool duration 150ms from runtime timings, got %dms", dur)
	}

	// Parse branch B by passing leaf_id = m5 (should get distinct TurnID and only branch B's answer)
	resB, err := ad.ParseTranscriptWithOptions(sessionPath, agent.ParseOptions{StoppedTurnID: "m5"})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions(m5) failed: %v", err)
	}
	if len(resB.Turns) != 1 {
		t.Fatalf("expected 1 turn on branch B, got %d", len(resB.Turns))
	}
	if resB.Turns[0].TurnID != "m1:m5" || resB.Turns[0].FinalOutput != "Branch B forked answer" {
		t.Fatalf("unexpected branch B turn: id=%q out=%q", resB.Turns[0].TurnID, resB.Turns[0].FinalOutput)
	}

	// Also verify fallback LLM timing from session.jsonl when no runtime meta is present:
	// Pi sets message.timestamp at LLM request start and entry.timestamp when persisted at LLM completion.
	t.Run("assistant_msg_start_vs_entry_end_timing", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "timing.jsonl")
		jsonl := strings.Join([]string{
			`{"type":"session","id":"sess-timing","timestamp":"2025-12-23T01:00:00Z","cwd":"/repo/app"}`,
			`{"type":"message","id":"u1","parentId":"","timestamp":"2025-12-23T01:00:01.000Z","message":{"role":"user","content":"hi","timestamp":1766451601000}}`,
			`{"type":"message","id":"a1","parentId":"u1","timestamp":"2025-12-23T01:00:02.600Z","message":{"role":"assistant","provider":"deepseek","model":"deepseek-chat","stopReason":"toolUse","timestamp":1766451601004,"content":[{"type":"toolCall","id":"tc_bash","name":"bash","arguments":{"command":"ls"}}]}}`,
			`{"type":"message","id":"r1","parentId":"a1","timestamp":"2025-12-23T01:00:02.640Z","message":{"role":"toolResult","toolCallId":"tc_bash","toolName":"bash","isError":false,"timestamp":1766451602640,"content":[{"type":"text","text":"ok"}]}}`,
			`{"type":"message","id":"a2","parentId":"r1","timestamp":"2025-12-23T01:00:04.140Z","message":{"role":"assistant","provider":"deepseek","model":"deepseek-chat","stopReason":"stop","timestamp":1766451602642,"content":[{"type":"text","text":"done"}]}}`,
		}, "\n") + "\n"
		if err := os.WriteFile(p, []byte(jsonl), 0o644); err != nil {
			t.Fatal(err)
		}
		noMetaAd := &Adapter{RuntimeDir: t.TempDir()}
		res, err := noMetaAd.ParseTranscriptWithOptions(p, agent.ParseOptions{IncludeUnfinalized: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Turns) != 1 {
			t.Fatalf("expected 1 turn, got %d", len(res.Turns))
		}
		turn := res.Turns[0]
		llm0Dur := turn.LLMCalls[0].EndTime.Sub(turn.LLMCalls[0].StartTime).Milliseconds()
		tool0Dur := turn.ToolCalls[0].EndTime.Sub(turn.ToolCalls[0].StartTime).Milliseconds()
		llm1Dur := turn.LLMCalls[1].EndTime.Sub(turn.LLMCalls[1].StartTime).Milliseconds()
		if llm0Dur != 1596 {
			t.Fatalf("expected LLM[0] duration 1596ms, got %dms", llm0Dur)
		}
		if tool0Dur != 40 {
			t.Fatalf("expected Tool[0] duration 40ms (not inflated by LLM), got %dms", tool0Dur)
		}
		if llm1Dur != 1498 {
			t.Fatalf("expected LLM[1] duration 1498ms, got %dms", llm1Dur)
		}
	})
}
