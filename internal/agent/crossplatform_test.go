package agent_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/antigravity"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecode"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/codex"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/grokbuild"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/hermes"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/kimidesktop"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/opencode"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/pi"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/qodercn"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/traecn"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/workbuddy"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/zcode"
)

func TestHookAdaptersCrossPlatformPaths(t *testing.T) {
	posixSpaceWant := `'/Users/John Smith/.local/bin/traceslice-agent-tracing'`
	if runtime.GOOS == "windows" {
		posixSpaceWant = `\"/Users/John Smith/.local/bin/traceslice-agent-tracing\"`
	}
	paths := []struct {
		name       string
		binaryPath string
		wantSubstr string
	}{
		{
			name:       "macOS path with spaces",
			binaryPath: `/Users/John Smith/.local/bin/traceslice-agent-tracing`,
			wantSubstr: posixSpaceWant,
		},
		{
			name:       "Windows path with spaces and exe",
			binaryPath: `C:\Users\John Smith\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe`,
			wantSubstr: `\"C:\\Users\\John Smith\\AppData\\Local\\TraceSlice\\bin\\traceslice-agent-tracing.exe\"`,
		},
		{
			name:       "Windows path with Chinese characters and exe",
			binaryPath: `C:\Users\张三\AppData\Local\TraceSlice\bin\traceslice-agent-tracing.exe`,
			wantSubstr: `C:\\Users\\张三\\AppData\\Local\\TraceSlice\\bin\\traceslice-agent-tracing.exe`,
		},
	}

	makeAdapters := func(home string) []struct {
		name       string
		adapter    agent.Adapter
		rawProcess bool // true for zcode which uses separate command + args (no shell quoting)
	} {
		return []struct {
			name       string
			adapter    agent.Adapter
			rawProcess bool
		}{
			{name: "codex", adapter: &codex.Adapter{HomeDir: home}},
			{name: "claude-code", adapter: &claudecode.Adapter{HomeDir: home}},
			{name: "antigravity", adapter: &antigravity.Adapter{HomeDir: home}},
			{name: "grok-build", adapter: &grokbuild.Adapter{HomeDir: home}},
			{name: "hermes-cli", adapter: &hermes.Adapter{HomeDir: home}, rawProcess: true},
			{name: "kimi-desktop", adapter: kimidesktop.NewWithHome(home)},
			{name: "opencode", adapter: &opencode.Adapter{HomeDir: home}, rawProcess: true},
			{name: "pi", adapter: &pi.Adapter{HomeDir: home}, rawProcess: true},
			{name: "workbuddy", adapter: workbuddy.NewWithHome(home)},
			{name: "qoder-cn", adapter: qodercn.NewWithHome(home)},
			{name: "trae-cn", adapter: traecn.NewWithHome(home)},
			{name: "zcode", adapter: zcode.NewWithHome(home), rawProcess: true},
		}
	}

	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "John Smith")
			if err := os.MkdirAll(home, 0o755); err != nil {
				t.Fatal(err)
			}

			for _, entry := range makeAdapters(home) {
				t.Run(entry.name, func(t *testing.T) {
					opts := agent.InstallOptions{
						BinaryPath: p.binaryPath,
						Scope:      "global",
					}

					// Install
					res, err := entry.adapter.Install(opts)
					if err != nil {
						t.Fatalf("Install(%s) failed: %v", entry.name, err)
					}
					if res.ConfigPath == "" {
						t.Fatalf("Install(%s) returned empty ConfigPath", entry.name)
					}

					// Verify written JSON contains properly escaped/quoted path
					data, err := os.ReadFile(res.ConfigPath)
					if err != nil {
						t.Fatalf("read %s: %v", res.ConfigPath, err)
					}
					content := string(data)
					if entry.rawProcess {
						wantRaw := strings.ReplaceAll(p.binaryPath, `\`, `\\`)
						if !strings.Contains(content, wantRaw) {
							t.Fatalf("%s config missing expected raw command path %q:\n%s", entry.name, wantRaw, content)
						}
					} else if !strings.Contains(content, p.wantSubstr) {
						t.Fatalf("%s config missing expected shell-quoted path %q:\n%s", entry.name, p.wantSubstr, content)
					}

					// Check
					chk := entry.adapter.Check(opts)
					if !chk.Installed {
						t.Fatalf("Check(%s) after Install: Installed=false, detail=%q", entry.name, chk.Detail)
					}

					// Idempotent re-install / upgrade with a new path
					upgradeOpts := agent.InstallOptions{
						BinaryPath: `/Users/Jane Doe/.local/bin/traceslice-agent-tracing`,
						Scope:      "global",
					}
					if _, err := entry.adapter.Install(upgradeOpts); err != nil {
						t.Fatalf("re-Install(%s) failed: %v", entry.name, err)
					}
					data2, err := os.ReadFile(res.ConfigPath)
					if err != nil {
						t.Fatalf("read after re-install: %v", err)
					}
					if strings.Contains(string(data2), "John Smith") || strings.Contains(string(data2), "张三") {
						t.Fatalf("re-Install(%s) left stale binary path behind:\n%s", entry.name, string(data2))
					}
					if chk2 := entry.adapter.Check(upgradeOpts); !chk2.Installed {
						t.Fatalf("Check(%s) after re-Install: Installed=false, detail=%q", entry.name, chk2.Detail)
					}

					// Uninstall
					if err := entry.adapter.Uninstall(upgradeOpts); err != nil {
						t.Fatalf("Uninstall(%s) failed: %v", entry.name, err)
					}
					if chk3 := entry.adapter.Check(upgradeOpts); chk3.Installed {
						t.Fatalf("Check(%s) after Uninstall: expected Installed=false, got true", entry.name)
					}
				})
			}
		})
	}
}
