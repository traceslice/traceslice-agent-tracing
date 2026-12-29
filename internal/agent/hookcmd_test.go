package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFormatShellCommandForOS(t *testing.T) {
	tests := []struct {
		name   string
		goos   string
		binary string
		args   []string
		want   string
	}{
		{
			name:   "posix simple path stays unquoted",
			goos:   "darwin",
			binary: "/Users/alice/.local/bin/traceslice-agent-tracing",
			args:   []string{"hook", "codex"},
			want:   "/Users/alice/.local/bin/traceslice-agent-tracing hook codex",
		},
		{
			name:   "posix path with spaces uses single quotes",
			goos:   "darwin",
			binary: "/Users/John Smith/.local/bin/traceslice-agent-tracing",
			args:   []string{"hook", "codex"},
			want:   "'/Users/John Smith/.local/bin/traceslice-agent-tracing' hook codex",
		},
		{
			name:   "posix path with single quote escapes properly",
			goos:   "linux",
			binary: "/home/o'brien/.local/bin/traceslice-agent-tracing",
			args:   []string{"hook", "claude-code"},
			want:   `'/home/o'\''brien/.local/bin/traceslice-agent-tracing' hook claude-code`,
		},
		{
			name:   "windows path with spaces uses double quotes",
			goos:   "windows",
			binary: `C:\Users\John Smith\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe`,
			args:   []string{"hook", "codex"},
			want:   `"C:\Users\John Smith\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe" hook codex`,
		},
		{
			name:   "windows path with Chinese characters and no spaces is quoted for bash",
			goos:   "windows",
			binary: `C:\Users\张三\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe`,
			args:   []string{"hook", "claude-code"},
			want:   `"C:\Users\张三\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe" hook claude-code`,
		},
		{
			name:   "windows path without spaces is quoted for bash",
			goos:   "windows",
			binary: `C:\Users\alice\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe`,
			args:   []string{"hook", "workbuddy"},
			want:   `"C:\Users\alice\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe" hook workbuddy`,
		},
		{
			name:   "windows path detected even when goos is darwin",
			goos:   "darwin",
			binary: `C:\Users\John Smith\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe`,
			args:   []string{"hook", "antigravity"},
			want:   `"C:\Users\John Smith\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe" hook antigravity`,
		},
		{
			name:   "windows path with Chinese and spaces uses double quotes",
			goos:   "windows",
			binary: `C:\Users\张 三\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe`,
			args:   []string{"hook", "grok-build"},
			want:   `"C:\Users\张 三\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe" hook grok-build`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatShellCommandForOS(tc.goos, tc.binary, tc.args...)
			if got != tc.want {
				t.Fatalf("FormatShellCommandForOS(%q, %q, %v) =\n  %q\nwant:\n  %q", tc.goos, tc.binary, tc.args, got, tc.want)
			}

			// Verify JSON round-trip preserves exact command string (backslashes, quotes, UTF-8).
			raw, err := json.Marshal(map[string]string{"command": got})
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			var decoded map[string]string
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("json.Unmarshal: %v", err)
			}
			if decoded["command"] != got {
				t.Fatalf("JSON round-trip mismatch: got %q, want %q", decoded["command"], got)
			}
		})
	}
}

func TestMatchesHookCommand(t *testing.T) {
	cases := []struct {
		cmd  string
		subs []string
		want bool
	}{
		{"/usr/local/bin/traceslice-agent-tracing hook codex", []string{"hook codex"}, true},
		{"'/Users/John Smith/.local/bin/traceslice-agent-tracing' hook codex", []string{"hook codex"}, true},
		{`"C:\Users\John Smith\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe" hook codex`, []string{"hook codex"}, true},
		{`C:\Users\张三\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe hook grok-build`, []string{"hook grok-build", "hook cursor"}, true},
		{`/usr/local/bin/traceslice-agent-tracing hook cursor`, []string{"hook grok-build", "hook cursor"}, true},
		{"/usr/local/bin/traceslice-agent-tracing hook codex2", []string{"hook codex"}, false},
		{"echo hello", []string{"hook codex"}, false},
	}
	for _, tc := range cases {
		if got := MatchesHookCommand(tc.cmd, tc.subs...); got != tc.want {
			t.Errorf("MatchesHookCommand(%q, %v) = %v, want %v", tc.cmd, tc.subs, got, tc.want)
		}
	}
}

func TestFormatShellCommandExecutesInNativeShell(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "John Smith", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS == "windows" {
		script := filepath.Join(dir, "traceslice-agent-tracing.cmd")
		if err := os.WriteFile(script, []byte("@echo off\r\necho %1 %2\r\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmdStr := FormatShellCommand(script, "hook", "codex")
		out, err := runNativeShellCommand(cmdStr)
		if err != nil {
			t.Fatalf("cmd.exe failed for %q: %v (%s)", cmdStr, err, string(out))
		}
		if strings.TrimSpace(string(out)) != "hook codex" {
			t.Fatalf("unexpected output: %q", string(out))
		}
		return
	}

	script := filepath.Join(dir, "traceslice-agent-tracing")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"$1 $2\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmdStr := FormatShellCommand(script, "hook", "codex")
	out, err := runNativeShellCommand(cmdStr)
	if err != nil {
		t.Fatalf("/bin/sh failed for %q: %v (%s)", cmdStr, err, string(out))
	}
	if strings.TrimSpace(string(out)) != "hook codex" {
		t.Fatalf("unexpected output: %q", string(out))
	}
}
