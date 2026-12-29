package codex

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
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

func TestInstallUninstallPreservesThirdPartyHooksAndUnknownFields(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(codexDir, "hooks.json")
	orig := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "shell",
        "hooks": [
          {"type": "command", "command": "/opt/guard.sh", "timeout": 5}
        ]
      }
    ],
    "Stop": [
      {
        "matcher": ".*",
        "x_owner": "ops",
        "hooks": [
          {
            "type": "command",
            "command": "/opt/codex-stop.sh",
            "timeout": 20,
            "async": true,
            "statusMessage": "Syncing state"
          }
        ]
      }
    ]
  }
}`
	if err := os.WriteFile(hooksPath, []byte(orig), 0o600); err != nil {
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

	afterInstallRaw, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	var afterInstall map[string]any
	decInstall := json.NewDecoder(bytes.NewReader(afterInstallRaw))
	decInstall.UseNumber()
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

	afterUninstallRaw, err := os.ReadFile(hooksPath)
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
		t.Fatalf("hooks.json after Uninstall mismatch:\ngot:  %s\nwant: %s", string(afterUninstallRaw), orig)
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
	if turn.Name != "codex.turn #1" || turn.Metadata["codex.turn_number"] != "1" {
		t.Fatalf("expected root span name 'codex.turn #1' and turn_number '1', got name=%q meta=%v", turn.Name, turn.Metadata)
	}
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
	wantNames := []string{"codex.turn #1", "codex.turn #2", "codex.turn #3"}
	wantNums := []string{"1", "2", "3"}
	for i := range wantNames {
		if res2.Turns[i].Name != wantNames[i] || res2.Turns[i].Metadata["codex.turn_number"] != wantNums[i] {
			t.Fatalf("turn[%d]: got name=%q turn_number=%q, want name=%q turn_number=%q",
				i, res2.Turns[i].Name, res2.Turns[i].Metadata["codex.turn_number"], wantNames[i], wantNums[i])
		}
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

func TestNoDuplicateLLMSpan_Case1_SimpleQA(t *testing.T) {
	// Exact event order from Case 1: response_item.message.assistant -> token_usage_record -> event_msg.token_count
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-21T20:22:14.000Z","type":"session_meta","payload":{"id":"sess-case1","cli_version":"0.150.0","model_provider":"openai","base_instructions":{"text":"You are Codex."}}}`,
		`{"timestamp":"2026-12-21T20:22:14.601Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-hi"}}`,
		`{"timestamp":"2026-12-21T20:22:15.942Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}`,
		`{"timestamp":"2026-12-21T20:22:15.943Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-hi","item":{"type":"UserMessage","content":[{"type":"text","text":"hi"}]}}}`,
		`{"timestamp":"2026-12-21T20:22:19.999Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-hi","item":{"type":"AgentMessage","content":[{"type":"text","text":"你好！今天有什么需要我帮忙的？"}]}}}`,
		`{"timestamp":"2026-12-21T20:22:20.002Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"你好！今天有什么需要我帮忙的？"}]}}`,
		`{"timestamp":"2026-12-21T20:22:20.106Z","type":"token_usage_record","payload":{"response_id":"resp_hi_1","session_id":"sess-case1","turn_id":"turn-hi","model":"gpt-5.4","usage":{"input_tokens":17200,"cached_input_tokens":12000,"output_tokens":81,"total_tokens":17281}}}`,
		`{"timestamp":"2026-12-21T20:22:20.107Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":17200,"cached_input_tokens":12000,"output_tokens":81,"total_tokens":17281}}}}`,
		`{"timestamp":"2026-12-21T20:22:21.667Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-hi"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "rollout-case1.jsonl")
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
	if len(turns[0].LLMCalls) != 1 {
		t.Fatalf("expected exactly 1 LLM span (no duplicate from token_count), got %d: %+v", len(turns[0].LLMCalls), turns[0].LLMCalls)
	}
	llm := turns[0].LLMCalls[0]
	if llm.ID != "resp_hi_1" || llm.Usage.Total != 17281 || llm.Model != "gpt-5.4" {
		t.Fatalf("unexpected llm call: %+v", llm)
	}
	if !llm.EndTime.After(llm.StartTime) {
		t.Fatalf("expected positive duration, got start=%v end=%v", llm.StartTime, llm.EndTime)
	}
}

func TestNoDuplicateLLMSpan_Case2_InterleavedToolsAndTokenEvents(t *testing.T) {
	// Exact pattern from Case 2: 4 response_ids, 3 tool calls interleaved between token_usage_record and token_count.
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-21T20:25:00.000Z","type":"session_meta","payload":{"id":"sess-case2","cli_version":"0.150.0","model_provider":"openai"}}`,
		`{"timestamp":"2026-12-21T20:25:01.000Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-proj"}}`,
		`{"timestamp":"2026-12-21T20:25:01.100Z","type":"turn_context","payload":{"model":"gpt-5.4"}}`,
		`{"timestamp":"2026-12-21T20:25:01.200Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-proj","item":{"type":"UserMessage","content":[{"type":"text","text":"帮我简明扼要了解下这个项目"}]}}}`,
		// Call 1 + Tool 1 interleaved before token_count
		`{"timestamp":"2026-12-21T20:25:03.000Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"tc1","arguments":"{\"cmd\":\"ls\"}"}}`,
		`{"timestamp":"2026-12-21T20:25:03.100Z","type":"token_usage_record","payload":{"response_id":"resp_1","model":"gpt-5.4","usage":{"input_tokens":17300,"output_tokens":126,"total_tokens":17426}}}`,
		`{"timestamp":"2026-12-21T20:25:03.400Z","type":"event_msg","payload":{"type":"exec_command_end","call_id":"tc1","status":"completed","exit_code":0,"stdout":"README.md"}}`,
		`{"timestamp":"2026-12-21T20:25:03.450Z","type":"response_item","payload":{"type":"function_call_output","call_id":"tc1","output":"README.md"}}`,
		`{"timestamp":"2026-12-21T20:25:03.500Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":17300,"output_tokens":126,"total_tokens":17426}}}}`,
		// Call 2 + Tool 2 interleaved before token_count
		`{"timestamp":"2026-12-21T20:25:05.000Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"tc2","arguments":"{\"cmd\":\"cat README.md\"}"}}`,
		`{"timestamp":"2026-12-21T20:25:05.100Z","type":"token_usage_record","payload":{"response_id":"resp_2","model":"gpt-5.4","usage":{"input_tokens":17400,"output_tokens":163,"total_tokens":17563}}}`,
		`{"timestamp":"2026-12-21T20:25:05.300Z","type":"response_item","payload":{"type":"function_call_output","call_id":"tc2","output":"# Project"}}`,
		`{"timestamp":"2026-12-21T20:25:05.350Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":17400,"output_tokens":163,"total_tokens":17563}}}}`,
		// Call 3 + Tool 3 interleaved before token_count
		`{"timestamp":"2026-12-21T20:25:07.000Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"tc3","arguments":"{\"cmd\":\"cat go.mod\"}"}}`,
		`{"timestamp":"2026-12-21T20:25:07.100Z","type":"token_usage_record","payload":{"response_id":"resp_3","model":"gpt-5.4","usage":{"input_tokens":19200,"output_tokens":210,"total_tokens":19410}}}`,
		`{"timestamp":"2026-12-21T20:25:07.300Z","type":"response_item","payload":{"type":"function_call_output","call_id":"tc3","output":"module demo"}}`,
		`{"timestamp":"2026-12-21T20:25:07.350Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":19200,"output_tokens":210,"total_tokens":19410}}}}`,
		// Call 4 (final answer) + adjacent token_count
		`{"timestamp":"2026-12-21T20:25:10.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"这是一个 Go 项目。"}]}}`,
		`{"timestamp":"2026-12-21T20:25:10.100Z","type":"token_usage_record","payload":{"response_id":"resp_4","model":"gpt-5.4","usage":{"input_tokens":20800,"output_tokens":246,"total_tokens":21046}}}`,
		`{"timestamp":"2026-12-21T20:25:10.101Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":20800,"output_tokens":246,"total_tokens":21046}}}}`,
		`{"timestamp":"2026-12-21T20:25:10.500Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-proj"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "rollout-case2.jsonl")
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
	turn := turns[0]
	if len(turn.LLMCalls) != 4 {
		t.Fatalf("expected exactly 4 LLM spans, got %d: %+v", len(turn.LLMCalls), turn.LLMCalls)
	}
	if len(turn.ToolCalls) != 3 {
		t.Fatalf("expected 3 tool calls, got %d", len(turn.ToolCalls))
	}
	wantTotals := []int64{17426, 17563, 19410, 21046}
	wantIDs := []string{"resp_1", "resp_2", "resp_3", "resp_4"}
	for i := range wantTotals {
		if turn.LLMCalls[i].ID != wantIDs[i] || turn.LLMCalls[i].Usage.Total != wantTotals[i] {
			t.Fatalf("llm[%d] = id:%q total:%d, want id:%q total:%d",
				i, turn.LLMCalls[i].ID, turn.LLMCalls[i].Usage.Total, wantIDs[i], wantTotals[i])
		}
		if !turn.LLMCalls[i].EndTime.After(turn.LLMCalls[i].StartTime) {
			t.Fatalf("llm[%d] expected positive duration, got start=%v end=%v", i, turn.LLMCalls[i].StartTime, turn.LLMCalls[i].EndTime)
		}
	}
}

func TestTokenCountBeforeTokenUsageRecordUpgradesInPlace(t *testing.T) {
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-21T20:30:00Z","type":"session_meta","payload":{"id":"sess-rev"}}`,
		`{"timestamp":"2026-12-21T20:30:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-rev"}}`,
		`{"timestamp":"2026-12-21T20:30:01.2Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-rev","item":{"type":"UserMessage","content":[{"type":"text","text":"ping"}]}}}`,
		`{"timestamp":"2026-12-21T20:30:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"pong"}]}}`,
		// token_count arrives BEFORE token_usage_record
		`{"timestamp":"2026-12-21T20:30:02.1Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}}}`,
		`{"timestamp":"2026-12-21T20:30:02.2Z","type":"token_usage_record","payload":{"response_id":"resp_rev_1","model":"gpt-5.4","usage":{"input_tokens":100,"cached_input_tokens":50,"output_tokens":10,"total_tokens":110}}}`,
		`{"timestamp":"2026-12-21T20:30:02.5Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-rev"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "rollout-rev.jsonl")
	if err := os.WriteFile(p, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 || len(turns[0].LLMCalls) != 1 {
		t.Fatalf("expected 1 turn with 1 upgraded LLM call, got %+v", turns)
	}
	llm := turns[0].LLMCalls[0]
	if llm.ID != "resp_rev_1" || llm.Usage.CacheRead != 50 || llm.Model != "gpt-5.4" {
		t.Fatalf("expected in-place upgrade from token_usage_record, got %+v", llm)
	}
}

func TestAdditionalToolsAndToolSearchOutputNamespaceDedupAndTiming(t *testing.T) {
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-22T10:00:00Z","type":"session_meta","payload":{"id":"sess-tools","cli_version":"0.178.0-alpha.5","model_provider":"openai"}}`,
		`{"timestamp":"2026-12-22T10:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"timestamp":"2026-12-22T10:00:01.1Z","type":"turn_context","payload":{"model":"gpt-5.4"}}`,
		`{"timestamp":"2026-12-22T10:00:01.2Z","type":"response_item","payload":{"type":"additional_tools","tools":[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec"},{"type":"function","name":"exec","description":"Run shell command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}},{"type":"function","function":{"name":"read_file","description":"Read a file"}}]},{"type":"namespace","name":"empty_ns","tools":[]},{"type":"custom","name":"apply_patch","description":"Apply a patch"}]}}`,
		`{"timestamp":"2026-12-22T10:00:01.3Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"UserMessage","content":[{"type":"text","text":"search and create issue"}]}}}`,
		// Step 1: only initial additional_tools are known
		`{"timestamp":"2026-12-22T10:00:02Z","type":"response_item","payload":{"type":"function_call","response_id":"resp_1","name":"tool_search","call_id":"c1","arguments":"{\"query\":\"github\"}"}}`,
		`{"timestamp":"2026-12-22T10:00:02.1Z","type":"token_usage_record","payload":{"response_id":"resp_1","model":"gpt-5.4","usage":{"input_tokens":500,"output_tokens":30,"total_tokens":530}}}`,
		// Dynamic tools loaded via tool_search_output (nested namespace + duplicate)
		`{"timestamp":"2026-12-22T10:00:02.5Z","type":"response_item","payload":{"type":"tool_search_output","tools":[{"type":"namespace","name":"mcp","tools":[{"type":"namespace","name":"github","tools":[{"type":"function","name":"create_issue","description":"Create issue"}]}]},{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec","description":"Duplicate exec"}]}]}}`,
		// Step 2: initial tools + mcp.github.create_issue
		`{"timestamp":"2026-12-22T10:00:03Z","type":"response_item","payload":{"type":"function_call","response_id":"resp_2","name":"mcp.github.create_issue","call_id":"c2","arguments":"{\"title\":\"bug\"}"}}`,
		`{"timestamp":"2026-12-22T10:00:03.1Z","type":"token_usage_record","payload":{"response_id":"resp_2","model":"gpt-5.4","usage":{"input_tokens":600,"output_tokens":40,"total_tokens":640}}}`,
		`{"timestamp":"2026-12-22T10:00:03.5Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c2","output":"ok"}}`,
		// Another additional_tools mid-turn adding one new tool and repeating an existing one
		`{"timestamp":"2026-12-22T10:00:03.6Z","type":"response_item","payload":{"type":"additional_tools","tools":[{"type":"function","namespace":"functions","name":"write_file","description":"Write file"},{"type":"custom","name":"apply_patch"}]}}`,
		// Step 3: all 5 tools known
		`{"timestamp":"2026-12-22T10:00:04Z","type":"response_item","payload":{"type":"message","response_id":"resp_3","role":"assistant","content":[{"type":"output_text","text":"Done."}]}}`,
		`{"timestamp":"2026-12-22T10:00:04.1Z","type":"token_usage_record","payload":{"response_id":"resp_3","model":"gpt-5.4","usage":{"input_tokens":700,"output_tokens":20,"total_tokens":720}}}`,
		`{"timestamp":"2026-12-22T10:00:04.5Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}`,
		// Turn 2: inherits all 5 session tools without a new additional_tools event
		`{"timestamp":"2026-12-22T10:01:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"timestamp":"2026-12-22T10:01:00.2Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-2","item":{"type":"UserMessage","content":[{"type":"text","text":"thanks"}]}}}`,
		`{"timestamp":"2026-12-22T10:01:01Z","type":"response_item","payload":{"type":"message","response_id":"resp_4","role":"assistant","content":[{"type":"output_text","text":"You're welcome!"}]}}`,
		`{"timestamp":"2026-12-22T10:01:01.1Z","type":"token_usage_record","payload":{"response_id":"resp_4","model":"gpt-5.4","usage":{"input_tokens":750,"output_tokens":15,"total_tokens":765}}}`,
		`{"timestamp":"2026-12-22T10:01:01.5Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-2"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "rollout-tools.jsonl")
	if err := os.WriteFile(p, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(turns))
	}

	gotNames := func(defs []ir.ToolDefinition) []string {
		names := make([]string, len(defs))
		for i, d := range defs {
			names[i] = d.Name
		}
		return names
	}
	assertNames := func(label string, defs []ir.ToolDefinition, want ...string) {
		t.Helper()
		got := gotNames(defs)
		if len(got) != len(want) {
			t.Fatalf("%s: got %v, want %v", label, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s[%d]: got %q, want %q (full=%v)", label, i, got[i], want[i], got)
			}
		}
	}

	turn1 := turns[0]
	if len(turn1.LLMCalls) != 3 {
		t.Fatalf("expected 3 LLM calls in turn 1, got %d", len(turn1.LLMCalls))
	}
	assertNames("turn1.llm[0]", turn1.LLMCalls[0].ToolDefinitions, "functions.exec", "functions.read_file", "apply_patch")
	if turn1.LLMCalls[0].ToolDefinitions[0].Description != "Run shell command" || turn1.LLMCalls[0].ToolDefinitions[0].Parameters == nil {
		t.Fatalf("expected deduped functions.exec to retain description/parameters, got %+v", turn1.LLMCalls[0].ToolDefinitions[0])
	}
	assertNames("turn1.llm[1]", turn1.LLMCalls[1].ToolDefinitions, "functions.exec", "functions.read_file", "apply_patch", "mcp.github.create_issue")
	assertNames("turn1.llm[2]", turn1.LLMCalls[2].ToolDefinitions, "functions.exec", "functions.read_file", "apply_patch", "mcp.github.create_issue", "functions.write_file")
	assertNames("turn1.ToolDefinitions", turn1.ToolDefinitions, "functions.exec", "functions.read_file", "apply_patch", "mcp.github.create_issue", "functions.write_file")

	turn2 := turns[1]
	if len(turn2.LLMCalls) != 1 {
		t.Fatalf("expected 1 LLM call in turn 2, got %d", len(turn2.LLMCalls))
	}
	assertNames("turn2.llm[0]", turn2.LLMCalls[0].ToolDefinitions, "functions.exec", "functions.read_file", "apply_patch", "mcp.github.create_issue", "functions.write_file")
}

func TestDynamicToolsLoadedAfterFirstLLMCallDoNotLeakBackward(t *testing.T) {
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-22T10:00:00Z","type":"session_meta","payload":{"id":"sess-late","cli_version":"0.178.0-alpha.5","model_provider":"openai"}}`,
		`{"timestamp":"2026-12-22T10:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"timestamp":"2026-12-22T10:00:01.2Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"UserMessage","content":[{"type":"text","text":"load tool"}]}}}`,
		// Step 1 starts BEFORE any tool definitions are seen; tool_search_output arrives before token_count closes step 1.
		`{"timestamp":"2026-12-22T10:00:02Z","type":"response_item","payload":{"type":"function_call","name":"tool_search","call_id":"c1","arguments":"{\"query\":\"exec\"}"}}`,
		`{"timestamp":"2026-12-22T10:00:02.2Z","type":"response_item","payload":{"type":"tool_search_output","tools":[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec","description":"Run command"}]}]}}`,
		`{"timestamp":"2026-12-22T10:00:02.3Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}}`,
		// Step 2 should see functions.exec
		`{"timestamp":"2026-12-22T10:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Ready."}]}}`,
		`{"timestamp":"2026-12-22T10:00:03.2Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":150,"output_tokens":10,"total_tokens":160}}}}`,
		`{"timestamp":"2026-12-22T10:00:03.5Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}`,
	}, "\n")

	p := filepath.Join(t.TempDir(), "rollout-late.jsonl")
	if err := os.WriteFile(p, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := New().ParseTranscript(p)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 || len(turns[0].LLMCalls) != 2 {
		t.Fatalf("expected 1 turn with 2 LLM calls, got %+v", turns)
	}
	if turns[0].LLMCalls[0].ToolDefinitions == nil || len(turns[0].LLMCalls[0].ToolDefinitions) != 0 {
		t.Fatalf("expected llm[0] to have non-nil empty ToolDefinitions, got %#v", turns[0].LLMCalls[0].ToolDefinitions)
	}
	if len(turns[0].LLMCalls[1].ToolDefinitions) != 1 || turns[0].LLMCalls[1].ToolDefinitions[0].Name != "functions.exec" {
		t.Fatalf("expected llm[1] to have [functions.exec], got %+v", turns[0].LLMCalls[1].ToolDefinitions)
	}
}

func TestTurnNumberingAcrossSessionResumeAndAbortedTurns(t *testing.T) {
	initial := strings.Join([]string{
		`{"timestamp":"2026-12-22T10:00:00Z","type":"session_meta","payload":{"id":"sess-resume","cli_version":"0.150.0","model_provider":"openai"}}`,
		`{"timestamp":"2026-12-22T10:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-a"}}`,
		`{"timestamp":"2026-12-22T10:00:01.2Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-a","item":{"type":"UserMessage","content":[{"type":"text","text":"first"}]}}}`,
		`{"timestamp":"2026-12-22T10:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"reply 1"}]}}`,
		`{"timestamp":"2026-12-22T10:00:02.5Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-a"}}`,
		`{"timestamp":"2026-12-22T10:01:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-b"}}`,
		`{"timestamp":"2026-12-22T10:01:00.2Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-b","item":{"type":"UserMessage","content":[{"type":"text","text":"aborted turn"}]}}}`,
		`{"timestamp":"2026-12-22T10:01:03Z","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-b"}}`,
	}, "\n") + "\n"

	p := filepath.Join(t.TempDir(), "rollout-resume.jsonl")
	if err := os.WriteFile(p, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := New()
	res1, err := ad.ParseTranscriptWithOptions(p, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("first parse: %v", err)
	}
	if len(res1.Turns) != 2 {
		t.Fatalf("expected 2 turns initially, got %d", len(res1.Turns))
	}
	if res1.Turns[0].Name != "codex.turn #1" || res1.Turns[0].Metadata["codex.turn_number"] != "1" || res1.Turns[0].TurnID != "turn-a" {
		t.Fatalf("unexpected turn 1: %+v", res1.Turns[0])
	}
	if res1.Turns[1].Name != "codex.turn #2" || res1.Turns[1].Metadata["codex.turn_number"] != "2" || res1.Turns[1].TurnID != "turn-b" || !res1.Turns[1].Aborted {
		t.Fatalf("unexpected aborted turn 2: %+v", res1.Turns[1])
	}

	// Simulate resuming the session and appending a third turn.
	resumed := strings.Join([]string{
		`{"timestamp":"2026-12-22T11:00:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-c"}}`,
		`{"timestamp":"2026-12-22T11:00:00.2Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-c","item":{"type":"UserMessage","content":[{"type":"text","text":"resumed question"}]}}}`,
		`{"timestamp":"2026-12-22T11:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"resumed answer"}]}}`,
		`{"timestamp":"2026-12-22T11:00:02.5Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-c"}}`,
	}, "\n") + "\n"
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(resumed); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	res2, err := ad.ParseTranscriptWithOptions(p, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("second parse: %v", err)
	}
	if len(res2.Turns) != 3 {
		t.Fatalf("expected 3 turns after resume, got %d", len(res2.Turns))
	}
	want := []struct {
		id   string
		name string
		num  string
	}{
		{"turn-a", "codex.turn #1", "1"},
		{"turn-b", "codex.turn #2", "2"},
		{"turn-c", "codex.turn #3", "3"},
	}
	for i, w := range want {
		got := res2.Turns[i]
		if got.TurnID != w.id || got.Name != w.name || got.Metadata["codex.turn_number"] != w.num {
			t.Fatalf("turn[%d]: got id=%q name=%q num=%q, want id=%q name=%q num=%q",
				i, got.TurnID, got.Name, got.Metadata["codex.turn_number"], w.id, w.name, w.num)
		}
	}
}
