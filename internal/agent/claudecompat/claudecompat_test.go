package claudecompat_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/qodercn"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/workbuddy"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/zcode"
)

func TestDomesticClaudeCompatAdapters(t *testing.T) {
	home := t.TempDir()
	adapters := []agent.TranscriptAdapter{
		workbuddy.NewWithHome(home),
		qodercn.NewWithHome(home),
		zcode.NewWithHome(home),
	}

	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"s1","timestamp":"2026-12-21T10:00:00Z","message":{"role":"user","content":"summarize README"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"s1","timestamp":"2026-12-21T10:00:02Z","message":{"id":"m1","model":"glm-5.4","role":"assistant","content":[{"type":"text","text":"Done."}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":20}}}`,
		`{"type":"user","uuid":"u2","sessionId":"s1","timestamp":"2026-12-21T10:01:00Z","message":{"role":"user","content":"next step"}}`,
		`{"type":"assistant","uuid":"a2","sessionId":"s1","timestamp":"2026-12-21T10:01:02Z","message":{"id":"m2","model":"glm-5.4","role":"assistant","content":[{"type":"text","text":"Next."}],"stop_reason":"end_turn","usage":{"input_tokens":120,"output_tokens":15}}}`,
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
			if len(turns) != 2 || turns[0].AgentName != ad.Name() || turns[0].Name != ad.Name()+".turn #1" || turns[1].Name != ad.Name()+".turn #2" {
				t.Fatalf("unexpected turns: %+v", turns)
			}
			if turns[0].Metadata[ad.Name()+".turn_number"] != "1" || turns[1].Metadata[ad.Name()+".turn_number"] != "2" {
				t.Fatalf("unexpected turn_number metadata: t0=%v t1=%v", turns[0].Metadata, turns[1].Metadata)
			}
			if _, leaked := turns[0].Metadata["claude-code.turn_number"]; leaked {
				t.Fatalf("leaked claude-code.turn_number metadata: %v", turns[0].Metadata)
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

func TestClaudeCompatPreservesThirdPartyHooksAndUnknownFields(t *testing.T) {
	cases := []struct {
		name    string
		dirName string
		factory func(home string) agent.TranscriptAdapter
	}{
		{"workbuddy", ".workbuddy", func(home string) agent.TranscriptAdapter { return workbuddy.NewWithHome(home) }},
		{"qoder-cn", ".qoder-cn", func(home string) agent.TranscriptAdapter { return qodercn.NewWithHome(home) }},
	}

	orig := `{
  "theme": "light",
  "hooks": {
    "Stop": [
      {
        "matcher": ".*",
        "x_group_meta": {"priority": 1},
        "hooks": [
          {
            "type": "command",
            "command": "/opt/custom-stop.sh",
            "timeout": 25,
            "async": true,
            "statusMessage": "Running custom stop"
          }
        ]
      }
    ]
  }
}`

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			cfgPath := filepath.Join(home, tc.dirName, "settings.json")
			if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
				t.Fatal(err)
			}

			ad := tc.factory(home)
			opts1 := agent.InstallOptions{BinaryPath: "/usr/local/bin/traceslice-agent-tracing", Scope: "global"}
			opts2 := agent.InstallOptions{BinaryPath: "/opt/bin/traceslice-agent-tracing", Scope: "global"}

			if _, err := ad.Install(opts1); err != nil {
				t.Fatalf("Install #1: %v", err)
			}
			if _, err := ad.Install(opts2); err != nil {
				t.Fatalf("Install #2: %v", err)
			}
			if chk := ad.Check(opts2); !chk.Installed {
				t.Fatalf("expected Installed=true, got %+v", chk)
			}

			if err := ad.Uninstall(opts2); err != nil {
				t.Fatalf("Uninstall: %v", err)
			}
			if chk := ad.Check(opts2); chk.Installed {
				t.Fatalf("expected Installed=false after Uninstall")
			}

			afterRaw, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			var got, want map[string]any
			decGot := json.NewDecoder(bytes.NewReader(afterRaw))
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
				t.Fatalf("%s settings.json after Uninstall mismatch:\ngot:  %s\nwant: %s", tc.name, string(afterRaw), orig)
			}
		})
	}
}

func TestQoderCNAutoModelProviderAndUsageMetadata(t *testing.T) {
	home := t.TempDir()
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"s-qoder","timestamp":"2026-12-23T00:42:35.015Z","message":{"role":"user","content":[{"type":"text","text":"hi"}]}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"s-qoder","timestamp":"2026-12-23T00:42:35.768Z","message":{"id":"m1","model":"auto","role":"assistant","content":[{"type":"text","text":"Hi!"}],"stop_reason":"end_turn","usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"credits":0.6891274535999999,"context_usage_ratio":0.119775}}}`,
		`{"type":"user","uuid":"u2","sessionId":"s-qoder","timestamp":"2026-12-23T00:43:00.000Z","message":{"role":"user","content":[{"type":"text","text":"use qwen"}]}}`,
		`{"type":"assistant","uuid":"a2","sessionId":"s-qoder","timestamp":"2026-12-23T00:43:02.000Z","message":{"id":"m2","model":"qwen3-coder-plus","role":"assistant","content":[{"type":"text","text":"Ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}}`,
	}, "\n")
	tp := filepath.Join(home, "qoder.jsonl")
	if err := os.WriteFile(tp, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	turns, err := qodercn.NewWithHome(home).ParseTranscript(tp)
	if err != nil {
		t.Fatalf("ParseTranscript: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(turns))
	}

	call0 := turns[0].LLMCalls[0]
	if call0.Provider != "qoder" {
		t.Fatalf("expected provider=qoder for model=auto, got %q", call0.Provider)
	}
	if call0.Metadata["credits"] != "0.6891274535999999" {
		t.Fatalf("expected credits metadata, got %v", call0.Metadata)
	}
	if call0.Metadata["context_usage_ratio"] != "0.119775" {
		t.Fatalf("expected context_usage_ratio metadata, got %v", call0.Metadata)
	}

	call1 := turns[1].LLMCalls[0]
	if call1.Provider != "alibaba" {
		t.Fatalf("expected provider=alibaba for qwen3-coder-plus, got %q", call1.Provider)
	}
	if len(call1.Metadata) != 0 {
		t.Fatalf("expected no credits/context_usage_ratio metadata when absent, got %v", call1.Metadata)
	}

	// Ensure other claudecompat adapters without DefaultProvider don't inherit claudecode's "anthropic" fallback.
	wbTurns, err := workbuddy.NewWithHome(home).ParseTranscript(tp)
	if err != nil {
		t.Fatalf("workbuddy ParseTranscript: %v", err)
	}
	if wbTurns[0].LLMCalls[0].Provider != "" {
		t.Fatalf("expected empty provider for unknown model without DefaultProvider, got %q", wbTurns[0].LLMCalls[0].Provider)
	}
}
