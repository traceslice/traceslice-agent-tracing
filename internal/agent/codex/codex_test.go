package codex

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

func TestInstallCheckUninstallPreservesNotify(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	origToml := "# user comment\nnotify = [\"/usr/bin/keep-me\"]\n\n[features]\nfoo = true\n"
	tomlPath := filepath.Join(codexDir, "config.toml")
	if err := os.WriteFile(tomlPath, []byte(origToml), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := &Adapter{HomeDir: home}
	opts := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}

	if _, err := ad.Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}

	st := ad.Check(opts)
	if !st.Installed {
		t.Fatalf("expected Installed=true, got %+v", st)
	}

	gotToml, err := os.ReadFile(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotToml), `notify = ["/usr/bin/keep-me"]`) {
		t.Fatalf("notify setting was lost: %s", string(gotToml))
	}
	if !strings.Contains(string(gotToml), "hooks = true") {
		t.Fatalf("hooks = true not added: %s", string(gotToml))
	}

	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	st2 := ad.Check(opts)
	if st2.Installed {
		t.Fatalf("expected Installed=false after Uninstall")
	}
}

func TestParseTranscriptLegacyFormat(t *testing.T) {
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-21T10:00:00Z","type":"session_meta","payload":{"id":"sess-codex-1","cwd":"/tmp/demo","cli_version":"0.42.0","model_provider":"openai","base_instructions":"Be concise."}}`,
		`{"timestamp":"2026-12-21T10:00:01Z","type":"turn_context","payload":{"turn_id":"t-1","model":"gpt-5.4"}}`,
		`{"timestamp":"2026-12-21T10:00:01Z","type":"event_msg","payload":{"type":"user_message","message":"run unit tests"}}`,
		`{"timestamp":"2026-12-21T10:00:02Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"go test ./...\"}","call_id":"call_abc"}}`,
		`{"timestamp":"2026-12-21T10:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1000,"cached_input_tokens":300,"output_tokens":120,"reasoning_output_tokens":40,"total_tokens":1120}}}}`,
		`{"timestamp":"2026-12-21T10:00:04Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call_abc","output":"PASS"}}`,
		`{"timestamp":"2026-12-21T10:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"All tests passed."}]}}`,
		`{"timestamp":"2026-12-21T10:00:05Z","type":"event_msg","payload":{"type":"task_complete"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(p, []byte(rollout), 0o600); err != nil {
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
	if turn.SessionID != "sess-codex-1" || turn.SystemPrompt != "Be concise." || turn.UserInput != "run unit tests" || turn.FinalOutput != "All tests passed." {
		t.Fatalf("unexpected turn summary: %+v", turn)
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Name != "exec_command" || turn.ToolCalls[0].Result != "PASS" {
		t.Fatalf("unexpected tool calls: %+v", turn.ToolCalls)
	}
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 llm calls, got %d", len(turn.LLMCalls))
	}
	if turn.LLMCalls[0].Usage.Input != 1000 || turn.LLMCalls[0].Usage.CacheRead != 300 || turn.LLMCalls[0].Usage.Reasoning != 40 {
		t.Fatalf("unexpected usage: %+v", turn.LLMCalls[0].Usage)
	}
	if !turn.LLMCalls[0].EndTime.After(turn.LLMCalls[0].StartTime) {
		t.Fatalf("expected non-zero llm[0] duration, got start=%v end=%v", turn.LLMCalls[0].StartTime, turn.LLMCalls[0].EndTime)
	}
}

func TestSessionMetaObjectBaseInstructionsAndFallbackSessionID(t *testing.T) {
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-21T10:00:00Z","type":"session_meta","payload":{"id":"sess-obj-1","cwd":"/repo","cli_version":"0.149.0","model_provider":"openai","base_instructions":{"text":"System base prompt"}}}`,
		`{"timestamp":"2026-12-21T10:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"timestamp":"2026-12-21T10:00:02Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"UserMessage","content":[{"type":"text","text":"hello"}]}}}`,
		`{"timestamp":"2026-12-21T10:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}}`,
		`{"timestamp":"2026-12-21T10:00:04Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}`,
	}, "\n")

	tmp := t.TempDir()
	p := filepath.Join(tmp, "rollout-obj.jsonl")
	if err := os.WriteFile(p, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	if turns[0].SessionID != "sess-obj-1" || turns[0].AgentVersion != "0.149.0" || turns[0].SystemPrompt != "System base prompt" {
		t.Fatalf("unexpected session meta fields: %+v", turns[0])
	}

	// Fallback SessionID when session_meta is absent must differ across files and stay stable per file.
	noMeta := strings.Join([]string{
		`{"timestamp":"2026-12-21T10:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"timestamp":"2026-12-21T10:00:02Z","type":"event_msg","payload":{"type":"user_message","message":"hi"}}`,
		`{"timestamp":"2026-12-21T10:00:03Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}`,
	}, "\n")
	p1 := filepath.Join(tmp, "rollout-a.jsonl")
	p2 := filepath.Join(tmp, "rollout-b.jsonl")
	_ = os.WriteFile(p1, []byte(noMeta), 0o600)
	_ = os.WriteFile(p2, []byte(noMeta), 0o600)

	t1, _ := New().ParseTranscript(p1)
	t2, _ := New().ParseTranscript(p2)
	if t1[0].SessionID == "" || t2[0].SessionID == "" || t1[0].SessionID == t2[0].SessionID {
		t.Fatalf("expected distinct non-empty fallback SessionIDs, got %q and %q", t1[0].SessionID, t2[0].SessionID)
	}
}

func TestMultiTurnLifecycleAndStopHookBeforeTaskComplete(t *testing.T) {
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-21T10:00:00Z","type":"session_meta","payload":{"session_id":"sess-multi","cli_version":"0.149.0","model_provider":"openai"}}`,
		// Turn 1: completed normally
		`{"timestamp":"2026-12-21T10:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"timestamp":"2026-12-21T10:00:01.1Z","type":"turn_context","payload":{"model":"gpt-5.4","reasoning_effort":"high"}}`,
		`{"timestamp":"2026-12-21T10:00:01.2Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"UserMessage","content":[{"type":"text","text":"q1"}]}}}`,
		`{"timestamp":"2026-12-21T10:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a1"}]}}`,
		`{"timestamp":"2026-12-21T10:00:02.5Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}`,
		// Turn 2: aborted
		`{"timestamp":"2026-12-21T10:01:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"timestamp":"2026-12-21T10:01:00.2Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-2","item":{"type":"UserMessage","content":[{"type":"text","text":"q2"}]}}}`,
		`{"timestamp":"2026-12-21T10:01:03Z","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-2"}}`,
		// Turn 3: Stop hook fired before task_complete was written
		`{"timestamp":"2026-12-21T10:02:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-3"}}`,
		`{"timestamp":"2026-12-21T10:02:00.2Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-3","item":{"type":"UserMessage","content":[{"type":"text","text":"q3"}]}}}`,
		`{"timestamp":"2026-12-21T10:02:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a3"}]}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "rollout-multi.jsonl")
	if err := os.WriteFile(p, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	// Hook mode without StoppedTurnID: turn-3 is still unfinalized and skipped.
	res1, err := New().ParseTranscriptWithOptions(p, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(res1.Turns) != 2 || res1.SkippedUnfinalized != 1 {
		t.Fatalf("expected 2 finalized turns and 1 skipped, got turns=%d skipped=%d", len(res1.Turns), res1.SkippedUnfinalized)
	}
	if !res1.Turns[1].Aborted || res1.Turns[1].TurnID != "turn-2" {
		t.Fatalf("expected turn-2 aborted=true, got %+v", res1.Turns[1])
	}

	// Hook mode WITH StoppedTurnID="turn-3": all 3 turns are finalized and exported.
	res2, err := New().ParseTranscriptWithOptions(p, agent.ParseOptions{
		IncludeUnfinalized: false,
		StoppedTurnID:      "turn-3",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Turns) != 3 || res2.SkippedUnfinalized != 0 {
		t.Fatalf("expected 3 turns with StoppedTurnID=turn-3, got turns=%d skipped=%d", len(res2.Turns), res2.SkippedUnfinalized)
	}
	if res2.Turns[2].TurnID != "turn-3" || res2.Turns[2].UserInput != "q3" || res2.Turns[2].FinalOutput != "a3" {
		t.Fatalf("unexpected turn-3: %+v", res2.Turns[2])
	}
	if res2.Turns[0].ReasoningEffort != "high" {
		t.Fatalf("expected reasoning_effort=high, got %q", res2.Turns[0].ReasoningEffort)
	}
}

func TestAgentsPreambleFilteredFromUserInputAndHistory(t *testing.T) {
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-21T10:00:00Z","type":"session_meta","payload":{"session_id":"sess-preamble","cwd":"/repo","cli_version":"0.149.0","model_provider":"openai"}}`,
		`{"timestamp":"2026-12-21T10:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"timestamp":"2026-12-21T10:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /repo\n\n<INSTRUCTIONS>\nSecret internal rule\n</INSTRUCTIONS>\n<environment_context><cwd>/repo</cwd></environment_context>"}]}}`,
		`{"timestamp":"2026-12-21T10:00:02.5Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<skill><name>deploy-helper</name></skill>"}]}}`,
		`{"timestamp":"2026-12-21T10:00:03Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"say hello"}]}}`,
		`{"timestamp":"2026-12-21T10:00:04Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"UserMessage","content":[{"type":"text","text":"say hello"}]}}}`,
		`{"timestamp":"2026-12-21T10:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello!"}]}}`,
		`{"timestamp":"2026-12-21T10:00:06Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1","last_agent_message":"Hello!"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "rollout-preamble.jsonl")
	if err := os.WriteFile(p, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	if turns[0].UserInput != "say hello" {
		t.Fatalf("expected UserInput='say hello', got %q", turns[0].UserInput)
	}
	if len(turns[0].PromptSkills) != 1 || turns[0].PromptSkills[0] != "deploy-helper" {
		t.Fatalf("expected prompt skill deploy-helper, got %+v", turns[0].PromptSkills)
	}
	for _, msg := range turns[0].LLMCalls[0].Input {
		if strings.Contains(msg.Content, "AGENTS.md") || strings.Contains(msg.Content, "environment_context") {
			t.Fatalf("injected context leaked into LLM input history: %+v", msg)
		}
	}
}

func TestResponseIDGroupingToolsErrorsAndDiagnostics(t *testing.T) {
	rollout := strings.Join([]string{
		`{not-valid-json`,
		`{"timestamp":"2026-12-21T10:00:00Z","type":"session_meta","payload":{"id":"sess-resp","cli_version":"0.150.0","model_provider":"openai"}}`,
		`{"timestamp":"2026-12-21T10:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-r1"}}`,
		`{"timestamp":"2026-12-21T10:00:01.1Z","type":"turn_context","payload":{"model":"gpt-5.4"}}`,
		`{"timestamp":"2026-12-21T10:00:01.2Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-r1","item":{"type":"UserMessage","content":[{"type":"text","text":"check repo and issue"}]}}}`,
		// Single LLM response (resp_01) emits reasoning + assistant text + 2 tool calls
		`{"timestamp":"2026-12-21T10:00:02Z","type":"response_item","payload":{"type":"reasoning","response_id":"resp_01","summary":[{"type":"summary_text","text":"Need to run shell and MCP tool"}]}}`,
		`{"timestamp":"2026-12-21T10:00:02.2Z","type":"response_item","payload":{"type":"message","response_id":"resp_01","role":"assistant","content":[{"type":"output_text","text":"Checking now..."}]}}`,
		`{"timestamp":"2026-12-21T10:00:02.5Z","type":"response_item","payload":{"type":"function_call","response_id":"resp_01","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"git status\"}"}}`,
		`{"timestamp":"2026-12-21T10:00:02.6Z","type":"response_item","payload":{"type":"function_call","response_id":"resp_01","name":"linear__create","call_id":"c2","arguments":"{\"title\":\"bug\"}"}}`,
		`{"timestamp":"2026-12-21T10:00:02.7Z","type":"token_usage_record","payload":{"response_id":"resp_01","model":"gpt-5.4","usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":80,"reasoning_output_tokens":20,"total_tokens":580}}}`,
		`{"timestamp":"2026-12-21T10:00:03.0Z","type":"event_msg","payload":{"type":"exec_command_end","call_id":"c1","status":"failed","exit_code":1,"stderr":"not a git repo"}}`,
		`{"timestamp":"2026-12-21T10:00:03.1Z","type":"event_msg","payload":{"type":"mcp_tool_call_end","call_id":"c2","invocation":{"server":"linear","tool":"create_issue"},"status":"completed","result":"created"}}`,
		`{"timestamp":"2026-12-21T10:00:05.0Z","type":"response_item","payload":{"type":"message","response_id":"resp_02","role":"assistant","content":[{"type":"output_text","text":"All done."}]}}`,
		`{"timestamp":"2026-12-21T10:00:05.2Z","type":"token_usage_record","payload":{"response_id":"resp_02","model":"gpt-5.4","usage":{"input_tokens":700,"cached_input_tokens":400,"output_tokens":25,"total_tokens":725}}}`,
		`{"timestamp":"2026-12-21T10:00:05.5Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-r1"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "rollout-resp.jsonl")
	if err := os.WriteFile(p, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	res, err := New().ParseTranscriptWithOptions(p, agent.ParseOptions{
		IncludeUnfinalized: true,
		Logger:             logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Warnings != 1 || !strings.Contains(logBuf.String(), "codex rollout line unmarshal failed") {
		t.Fatalf("expected 1 parse warning logged, got warnings=%d log=%s", res.Warnings, logBuf.String())
	}
	if len(res.Turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(res.Turns))
	}
	turn := res.Turns[0]
	// Must be exactly 2 LLM calls (resp_01 merged text+reasoning+2 tool calls, resp_02 final answer)
	if len(turn.LLMCalls) != 2 {
		t.Fatalf("expected 2 merged LLM calls, got %d: %+v", len(turn.LLMCalls), turn.LLMCalls)
	}
	if turn.LLMCalls[0].ID != "resp_01" || turn.LLMCalls[0].Usage.Input != 500 || turn.LLMCalls[0].Usage.Output != 80 {
		t.Fatalf("unexpected llm[0]: %+v", turn.LLMCalls[0])
	}
	if !turn.LLMCalls[0].EndTime.After(turn.LLMCalls[0].StartTime) || !turn.LLMCalls[0].TimingEstimated {
		t.Fatalf("expected positive estimated duration on llm[0], got start=%v end=%v est=%v",
			turn.LLMCalls[0].StartTime, turn.LLMCalls[0].EndTime, turn.LLMCalls[0].TimingEstimated)
	}
	if turn.LLMCalls[1].ID != "resp_02" || turn.LLMCalls[1].Usage.Input != 700 || !turn.LLMCalls[1].EndTime.After(turn.LLMCalls[1].StartTime) {
		t.Fatalf("unexpected llm[1]: %+v", turn.LLMCalls[1])
	}
	if len(turn.ToolCalls) != 2 {
		t.Fatalf("expected 2 tool calls, got %d", len(turn.ToolCalls))
	}
	if !turn.ToolCalls[0].IsError || !strings.Contains(turn.ToolCalls[0].ErrorMessage, "not a git repo") {
		t.Fatalf("expected tool[0] error recorded, got %+v", turn.ToolCalls[0])
	}
	if turn.ToolCalls[1].Name != "linear.create_issue" || turn.ToolCalls[1].Result != "created" {
		t.Fatalf("expected MCP tool renamed to linear.create_issue, got %+v", turn.ToolCalls[1])
	}
}
