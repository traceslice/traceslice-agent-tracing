package qodercn_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent/qodercn"
)

func TestEnrichToolTimingsFromSegmentLogs(t *testing.T) {
	home := t.TempDir()
	projectSlug := "-Users-test-repo"
	sessionID := "ae367575-13d9-4dea-b1a9-d5b0e64510ec"

	transcriptPath := filepath.Join(home, ".qoder-cn", "projects", projectSlug, sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Transcript shows ~102ms / ~204ms staggered flush timestamps for parallel tools.
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"` + sessionID + `","timestamp":"2026-12-23T00:57:38.000Z","message":{"role":"user","content":[{"type":"text","text":"inspect"}]}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"` + sessionID + `","timestamp":"2026-12-23T00:57:41.028Z","message":{"id":"m1","model":"auto","role":"assistant","content":[{"type":"tool_use","id":"call_read_1","name":"Read","input":{"file_path":"a.go"}}]}}`,
		`{"type":"assistant","uuid":"a2","sessionId":"` + sessionID + `","timestamp":"2026-12-23T00:57:41.029Z","message":{"id":"m1","model":"auto","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"call_bash_1","name":"Bash","input":{"command":"ls"}}]}}`,
		`{"type":"user","uuid":"u2","sessionId":"` + sessionID + `","timestamp":"2026-12-23T00:57:41.131Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_read_1","content":"ok"}]}}`,
		`{"type":"user","uuid":"u3","sessionId":"` + sessionID + `","timestamp":"2026-12-23T00:57:41.233Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_bash_1","content":"ok"}]}}`,
		`{"type":"assistant","uuid":"a3","sessionId":"` + sessionID + `","timestamp":"2026-12-23T00:57:42.000Z","message":{"id":"m2","model":"auto","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"done"}]}}`,
	}, "\n")
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	segPath := filepath.Join(home, ".qoder-cn", "logs", "sessions", projectSlug, sessionID, "segments", "2026-12-23T08-56-48-602+08-00-seg.jsonl")
	if err := os.MkdirAll(filepath.Dir(segPath), 0o755); err != nil {
		t.Fatal(err)
	}
	segmentLog := strings.Join([]string{
		`{"ts":"2026-12-23T08:57:40.982+08:00","seq":1,"level":"info","type":"tool.requested","tool_call_id":"call_read_1","data":{"tool_name":"Read"}}`,
		`{"ts":"2026-12-23T08:57:40.985+08:00","seq":2,"level":"info","type":"tool.requested","tool_call_id":"call_bash_1","data":{"tool_name":"Bash"}}`,
		`{"ts":"2026-12-23T08:57:41.069+08:00","seq":3,"level":"info","type":"tool.execution.finished","tool_call_id":"call_read_1","data":{"tool_name":"Read","status":"success"}}`,
		`{"ts":"2026-12-23T08:57:41.069+08:00","seq":4,"level":"info","type":"tool.execution.finished","tool_call_id":"call_bash_1","data":{"tool_name":"Bash","status":"success"}}`,
	}, "\n")
	if err := os.WriteFile(segPath, []byte(segmentLog), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := qodercn.NewWithHome(home).ParseTranscript(transcriptPath)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 1 || len(turns[0].ToolCalls) != 2 {
		t.Fatalf("expected 1 turn with 2 tool calls, got %+v", turns)
	}

	tcRead := turns[0].ToolCalls[0]
	if got := tcRead.EndTime.Sub(tcRead.StartTime); got != 87*time.Millisecond {
		t.Fatalf("expected Read duration 87ms from segment log, got %v", got)
	}
	tcBash := turns[0].ToolCalls[1]
	if got := tcBash.EndTime.Sub(tcBash.StartTime); got != 84*time.Millisecond {
		t.Fatalf("expected Bash duration 84ms from segment log, got %v", got)
	}
}
