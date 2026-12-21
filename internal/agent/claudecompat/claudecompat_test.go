package claudecompat_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/qoder"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/workbuddy"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/zcode"
)

func TestDomesticClaudeCompatAdapters(t *testing.T) {
	home := t.TempDir()
	adapters := []agent.TranscriptAdapter{
		workbuddy.NewWithHome(home),
		qoder.NewWithHome(home),
		zcode.NewWithHome(home),
	}

	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"s1","timestamp":"2026-12-21T10:00:00Z","message":{"role":"user","content":"summarize README"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"s1","timestamp":"2026-12-21T10:00:02Z","message":{"id":"m1","model":"glm-5.4","role":"assistant","content":[{"type":"text","text":"Done."}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":20}}}`,
	}, "\n")
	tp := filepath.Join(home, "session.jsonl")
	if err := os.WriteFile(tp, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}
	for _, ad := range adapters {
		t.Run(ad.Name(), func(t *testing.T) {
			if _, err := ad.Install(opts); err != nil {
				t.Fatalf("Install: %v", err)
			}
			if chk := ad.Check(opts); !chk.Installed {
				t.Fatalf("expected Installed=true, got %+v", chk)
			}
			turns, err := ad.ParseTranscript(tp)
			if err != nil {
				t.Fatalf("ParseTranscript: %v", err)
			}
			if len(turns) != 1 || turns[0].AgentName != ad.Name() || turns[0].Name != ad.Name()+".turn" {
				t.Fatalf("unexpected turns: %+v", turns)
			}
			if turns[0].LLMCalls[0].Provider != "zhipu" {
				t.Fatalf("expected provider=zhipu for glm-5.4, got %q", turns[0].LLMCalls[0].Provider)
			}
			if err := ad.Uninstall(opts); err != nil {
				t.Fatalf("Uninstall: %v", err)
			}
			if chk := ad.Check(opts); chk.Installed {
				t.Fatalf("expected Installed=false after Uninstall")
			}
		})
	}
}
