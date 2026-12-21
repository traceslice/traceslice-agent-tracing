package cursor

import (
	"os"
	"path/filepath"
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

func TestBufferAndMergeWithTranscript(t *testing.T) {
	tmp := t.TempDir()
	ad := &Adapter{HomeDir: tmp, BufferDir: filepath.Join(tmp, "buf")}

	// Simulate intermediate Cursor hooks buffering events.
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-cur-1","hook_event_name":"beforeSubmitPrompt","prompt":"run tests"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ad.ParseHookStdin([]byte(`{"conversation_id":"conv-cur-1","hook_event_name":"afterShellExecution","command":"go test ./...","output":"ok","exit_code":0}`)); err != nil {
		t.Fatal(err)
	}

	// Simulate Cursor transcript file for the same conversation.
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
