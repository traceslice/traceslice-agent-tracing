package workbuddy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

func TestParseNativeWorkBuddyTranscript(t *testing.T) {
	transcript := strings.Join([]string{
		`{"id":"u1","timestamp":1797953131325,"type":"message","role":"user","content":[{"type":"input_text","text":"<system-reminder data-role=\"user-context\">env</system-reminder>"},{"type":"input_text","text":"<user_query>hi</user_query>"}],"providerData":{"startsNewUserRequest":true,"conversationRequestId":"req1"},"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"m0","timestamp":1797953131656,"type":"session-meta","sessionId":"sess-1"}`,
		`{"id":"r1","timestamp":1797953135916,"type":"reasoning","providerData":{"messageId":"msg-1","stepSeq":1,"model":"hy4-flash-free"},"rawContent":[{"type":"reasoning_text","text":"User said hi."}],"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"a1","timestamp":1797953135933,"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Hello! How can I help?"}],"providerData":{"messageId":"msg-1","stepSeq":1,"model":"hy4-flash-free","rawUsage":{"prompt_tokens":31181,"completion_tokens":316,"total_tokens":31497,"prompt_cache_hit_tokens":8192,"prompt_tokens_details":{"cached_tokens":8192},"completion_tokens_details":{"reasoning_tokens":248},"model_calls":[{"duration_ms":4259,"finish_reason":"stop","model":"hy4-flash-free","output_tokens":316}]}},"message":{"usage":{"input_tokens":31181,"output_tokens":316,"total_tokens":31497,"cache_read_input_tokens":8192}},"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"t1","timestamp":1797953135985,"type":"acp-terminal-state","stopReason":"end_turn","cwd":"/repo"}`,
		`{"id":"u2","timestamp":1797953215818,"type":"message","role":"user","content":[{"type":"input_text","text":"<system-reminder data-role=\"additional-data\">time</system-reminder>"},{"type":"input_text","text":"<user_query>summarize repo</user_query>"}],"providerData":{"startsNewUserRequest":true,"conversationRequestId":"req2"},"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"r2","timestamp":1797953217982,"type":"reasoning","providerData":{"messageId":"msg-2","stepSeq":2,"model":"hy4-flash-free"},"rawContent":[{"type":"reasoning_text","text":"Read README first."}],"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"fc1","timestamp":1797953218205,"type":"function_call","callId":"call-1","name":"Read","arguments":"{\"file_path\":\"README.md\"}","providerData":{"messageId":"msg-2","stepSeq":2,"model":"hy4-flash-free"},"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"fc2","timestamp":1797953218230,"type":"function_call","callId":"call-2","name":"Bash","arguments":"{\"command\":\"ls\"}","providerData":{"messageId":"msg-2","stepSeq":2,"model":"hy4-flash-free","rawUsage":{"prompt_tokens":31558,"completion_tokens":193,"total_tokens":31751,"prompt_tokens_details":{"cached_tokens":31168},"completion_tokens_details":{"reasoning_tokens":61},"model_calls":[{"duration_ms":2028,"finish_reason":"tool_calls","model":"hy4-flash-free","output_tokens":193}]}},"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"fr1","timestamp":1797953218440,"type":"function_call_result","callId":"call-1","name":"Read","status":"completed","output":{"type":"text","text":"# README"},"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"fr2","timestamp":1797953218466,"type":"function_call_result","callId":"call-2","name":"Bash","status":"error","output":{"type":"text","text":"permission denied"},"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"r3","timestamp":1797953224725,"type":"reasoning","providerData":{"messageId":"msg-3","stepSeq":3,"model":"hy4-flash-free"},"rawContent":[{"type":"reasoning_text","text":"Now summarize."}],"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"a2","timestamp":1797953224751,"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"This is a Go tracing collector."}],"providerData":{"messageId":"msg-3","stepSeq":3,"model":"hy4-flash-free","rawUsage":{"prompt_tokens":40000,"completion_tokens":120,"total_tokens":40120,"prompt_tokens_details":{"cached_tokens":35000},"completion_tokens_details":{"reasoning_tokens":30},"model_calls":[{"duration_ms":3000,"finish_reason":"stop","model":"hy4-flash-free","output_tokens":120}]}},"sessionId":"sess-1","cwd":"/repo"}`,
		`{"id":"t2","timestamp":1797953224817,"type":"acp-terminal-state","stopReason":"end_turn","cwd":"/repo"}`,
	}, "\n")

	tp := filepath.Join(t.TempDir(), "sess-1.jsonl")
	if err := os.WriteFile(tp, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := NewWithHome(t.TempDir())
	res, err := ad.ParseTranscriptWithOptions(tp, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions: %v", err)
	}
	if res.Warnings != 0 || res.SkippedUnfinalized != 0 {
		t.Fatalf("unexpected warnings=%d skipped=%d", res.Warnings, res.SkippedUnfinalized)
	}
	if len(res.Turns) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(res.Turns))
	}

	t1 := res.Turns[0]
	if t1.AgentName != "workbuddy" || t1.Name != "workbuddy.turn #1" || t1.SessionID != "sess-1" || t1.TurnID != "u1" {
		t.Fatalf("unexpected turn 1 identity: %+v", t1)
	}
	if t1.UserInput != "hi" || t1.FinalOutput != "Hello! How can I help?" {
		t.Fatalf("unexpected turn 1 IO: in=%q out=%q", t1.UserInput, t1.FinalOutput)
	}
	if len(t1.LLMCalls) != 1 {
		t.Fatalf("expected 1 LLM call in turn 1, got %d", len(t1.LLMCalls))
	}
	c1 := t1.LLMCalls[0]
	if c1.Model != "hy4-flash-free" || c1.Provider != "tencent" || c1.FinishReason != "stop" {
		t.Fatalf("unexpected c1 model/provider/finish: %+v", c1)
	}
	if c1.Usage.Input != 31181 || c1.Usage.Output != 316 || c1.Usage.Total != 31497 || c1.Usage.CacheRead != 8192 || c1.Usage.Reasoning != 248 {
		t.Fatalf("unexpected c1 usage: %+v", c1.Usage)
	}
	if c1.TimingEstimated || c1.EndTime.Sub(c1.StartTime) != 4259*time.Millisecond {
		t.Fatalf("unexpected c1 timing: estimated=%v dur=%v", c1.TimingEstimated, c1.EndTime.Sub(c1.StartTime))
	}
	if len(c1.Output) != 1 || c1.Output[0].Reasoning != "User said hi." {
		t.Fatalf("unexpected c1 reasoning: %+v", c1.Output)
	}

	t2 := res.Turns[1]
	if t2.Name != "workbuddy.turn #2" || t2.UserInput != "summarize repo" || t2.FinalOutput != "This is a Go tracing collector." {
		t.Fatalf("unexpected turn 2: %+v", t2)
	}
	if len(t2.LLMCalls) != 2 {
		t.Fatalf("expected 2 LLM calls in turn 2, got %d", len(t2.LLMCalls))
	}
	if len(t2.LLMCalls[0].Output[0].ToolCalls) != 2 {
		t.Fatalf("expected 2 tool calls on step 2 LLM call, got %d", len(t2.LLMCalls[0].Output[0].ToolCalls))
	}
	if len(t2.ToolCalls) != 2 {
		t.Fatalf("expected 2 tool calls in turn 2, got %d", len(t2.ToolCalls))
	}
	if t2.ToolCalls[0].Name != "Read" || t2.ToolCalls[0].Result != "# README" || t2.ToolCalls[0].IsError {
		t.Fatalf("unexpected tool call 0: %+v", t2.ToolCalls[0])
	}
	if t2.ToolCalls[1].Name != "Bash" || !t2.ToolCalls[1].IsError || t2.ToolCalls[1].ErrorMessage != "permission denied" {
		t.Fatalf("unexpected tool call 1: %+v", t2.ToolCalls[1])
	}
}

func TestParseNativeWorkBuddyUnfinalizedTurnSkippedInHookMode(t *testing.T) {
	transcript := strings.Join([]string{
		`{"id":"u1","timestamp":1797953215818,"type":"message","role":"user","content":[{"type":"input_text","text":"<user_query>run ls</user_query>"}],"sessionId":"sess-2","cwd":"/repo"}`,
		`{"id":"fc1","timestamp":1797953218205,"type":"function_call","callId":"call-1","name":"Bash","arguments":"{\"command\":\"ls\"}","providerData":{"messageId":"msg-1","stepSeq":1,"model":"hy4-flash-free"},"sessionId":"sess-2","cwd":"/repo"}`,
	}, "\n")

	tp := filepath.Join(t.TempDir(), "sess-2.jsonl")
	if err := os.WriteFile(tp, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := NewWithHome(t.TempDir())
	hookRes, err := ad.ParseTranscriptWithOptions(tp, agent.ParseOptions{IncludeUnfinalized: false})
	if err != nil {
		t.Fatalf("ParseTranscriptWithOptions(hook): %v", err)
	}
	if len(hookRes.Turns) != 0 || hookRes.SkippedUnfinalized != 1 {
		t.Fatalf("expected 0 turns and 1 skipped in hook mode, got turns=%d skipped=%d", len(hookRes.Turns), hookRes.SkippedUnfinalized)
	}

	syncTurns, err := ad.ParseTranscript(tp)
	if err != nil {
		t.Fatalf("ParseTranscript(sync): %v", err)
	}
	if len(syncTurns) != 1 {
		t.Fatalf("expected 1 turn in sync mode, got %d", len(syncTurns))
	}
}

func TestWorkBuddyEnrichToolTimingsFromLogs(t *testing.T) {
	home := t.TempDir()
	sessionID := "b06f1430-9f2e-4e82-ab12-b9f754d0ca96"
	tp := filepath.Join(home, ".workbuddy", "projects", "Users-test-repo", sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(tp), 0o755); err != nil {
		t.Fatal(err)
	}

	// Simulate batched flush (+223ms) and inverted timestamp (result 1797953800634 < call 1797953800657 -> 0ns).
	transcript := strings.Join([]string{
		`{"id":"u1","timestamp":1797953795111,"type":"message","role":"user","content":[{"type":"input_text","text":"<user_query>inspect</user_query>"}],"sessionId":"` + sessionID + `","cwd":"/Users/test/repo"}`,
		`{"id":"fc1","timestamp":1797953797757,"type":"function_call","callId":"call-read-1","name":"Read","arguments":"{\"file_path\":\"README.md\"}","providerData":{"messageId":"m1","stepSeq":1,"model":"hy4-flash-free"},"sessionId":"` + sessionID + `","cwd":"/Users/test/repo"}`,
		`{"id":"fc2","timestamp":1797953800657,"type":"function_call","callId":"call-read-2","name":"Read","arguments":"{\"file_path\":\"main.go\"}","providerData":{"messageId":"m1","stepSeq":1,"model":"hy4-flash-free"},"sessionId":"` + sessionID + `","cwd":"/Users/test/repo"}`,
		`{"id":"fr1","timestamp":1797953797980,"type":"function_call_result","callId":"call-read-1","name":"Read","status":"completed","output":{"type":"text","text":"ok"},"sessionId":"` + sessionID + `","cwd":"/Users/test/repo"}`,
		`{"id":"fr2","timestamp":1797953800634,"type":"function_call_result","callId":"call-read-2","name":"Read","status":"completed","output":{"type":"text","text":"ok"},"sessionId":"` + sessionID + `","cwd":"/Users/test/repo"}`,
		`{"id":"a1","timestamp":1797953809126,"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}],"providerData":{"messageId":"m2","stepSeq":2,"model":"hy4-flash-free"},"sessionId":"` + sessionID + `","cwd":"/Users/test/repo"}`,
		`{"id":"term","timestamp":1797953810297,"type":"acp-terminal-state","stopReason":"end_turn","sessionId":"` + sessionID + `"}`,
	}, "\n")
	if err := os.WriteFile(tp, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	logDate := time.UnixMilli(1797953795111).UTC().Format("2006-01-02")
	logPath := filepath.Join(home, ".workbuddy", "logs", logDate, "repo__abc123.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	logLines := strings.Join([]string{
		`[12/22/2026, 11:36:37 PM.751] [Info] [pid=1] {"tool_name":"Read","event_id":"01a29e65-be77-74ae-a40f-b8824f7a846e","event_name":"tool.call.completed","duration_ms":25,"conversation_id":"` + sessionID + `","call_id":"call-read-1"}`,
		`[12/22/2026, 11:36:40 PM.633] [Info] [pid=1] {"tool_name":"Read","event_id":"01a29e65-c9b9-7ccd-9bf0-0df1fdd1783e","event_name":"tool.call.completed","duration_ms":10,"conversation_id":"` + sessionID + `","call_id":"call-read-2"}`,
	}, "\n")
	if err := os.WriteFile(logPath, []byte(logLines), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := NewWithHome(home).ParseTranscript(tp)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 || len(turns[0].ToolCalls) != 2 {
		t.Fatalf("expected 1 turn with 2 tool calls, got %+v", turns)
	}
	if got := turns[0].ToolCalls[0].EndTime.Sub(turns[0].ToolCalls[0].StartTime); got != 25*time.Millisecond {
		t.Fatalf("expected call-read-1 duration 25ms from log, got %v", got)
	}
	if got := turns[0].ToolCalls[1].EndTime.Sub(turns[0].ToolCalls[1].StartTime); got != 10*time.Millisecond {
		t.Fatalf("expected call-read-2 duration 10ms from log (not 0ns), got %v", got)
	}
}
