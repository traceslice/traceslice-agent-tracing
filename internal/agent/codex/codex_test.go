package codex

import (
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

func TestParseTranscript(t *testing.T) {
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-21T10:00:00Z","type":"session_meta","payload":{"id":"sess-codex-1","cwd":"/tmp/demo","cli_version":"0.42.0","model_provider":"openai"}}`,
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
	if turn.SessionID != "sess-codex-1" || turn.UserInput != "run unit tests" || turn.FinalOutput != "All tests passed." {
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
}
