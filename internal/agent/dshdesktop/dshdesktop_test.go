package dshdesktop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

func TestInstallCheckUninstallPreservesOtherPlugins(t *testing.T) {
	dshHome := t.TempDir()
	desktopDir := filepath.Join(dshHome, "profiles", "desktop")
	desktopPatch := filepath.Join(desktopDir, "cordis.patch.yml")
	if err := os.MkdirAll(desktopDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := "- id: other-plugin\n  name: '@example/other'\n  config:\n    enabled: true\n"
	if err := os.WriteFile(desktopPatch, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := &Adapter{DSHHome: dshHome}
	opts := agent.InstallOptions{
		Endpoint:       "http://127.0.0.1:4318/v1/traces",
		APIKey:         "ts_write_abc",
		CaptureContent: true,
	}

	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}

	// Verify embedded plugin files were extracted beside cordis.patch.yml.
	pluginDir := filepath.Join(desktopDir, PluginDirName)
	for _, fname := range []string{"package.json", "index.mjs"} {
		data, err := os.ReadFile(filepath.Join(pluginDir, fname))
		if err != nil {
			t.Fatalf("expected extracted %s: %v", fname, err)
		}
		if len(data) == 0 {
			t.Fatalf("extracted %s is empty", fname)
		}
	}

	configPath := filepath.ToSlash(res.ConfigPath)
	if !strings.Contains(configPath, "profiles/desktop/cordis.patch.yml") {
		t.Fatalf("unexpected ConfigPath: %s", res.ConfigPath)
	}

	chk := ad.Check(opts)
	if !chk.Installed || !strings.Contains(chk.Detail, "desktop") {
		t.Fatalf("unexpected Check: %+v", chk)
	}

	raw, err := os.ReadFile(desktopPatch)
	if err != nil {
		t.Fatal(err)
	}
	rawStr := string(raw)
	if !strings.Contains(rawStr, "other-plugin") {
		t.Fatalf("existing plugin entry lost: %s", rawStr)
	}
	if !strings.Contains(rawStr, "insert:") {
		t.Fatalf("expected Cordis insert block in cordis.patch.yml: %s", rawStr)
	}
	if !strings.Contains(rawStr, "name: "+RelativePluginEntry) {
		t.Fatalf("expected relative plugin entry %q in cordis.patch.yml: %s", RelativePluginEntry, rawStr)
	}
	if !strings.Contains(rawStr, "serviceName: dsh-desktop") {
		t.Fatalf("expected serviceName dsh-desktop in cordis.patch.yml: %s", rawStr)
	}
	if !strings.Contains(rawStr, "Authorization: Bearer ts_write_abc") {
		t.Fatalf("missing Bearer header in cordis.patch.yml: %s", rawStr)
	}

	// Idempotent re-install should not duplicate entries.
	if _, err := ad.Install(opts); err != nil {
		t.Fatalf("second Install: %v", err)
	}
	items, err := readCordisPatch(desktopPatch)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 patch items (other-plugin + insert block), got %d: %+v", len(items), items)
	}
	ins, ok := extractInsertList(items[1])
	if !ok || len(ins) != 1 || ins[0]["id"] != ManagedEntryID {
		t.Fatalf("expected single managed entry inside insert block, got %+v", items[1])
	}

	// Uninstall removes our managed entry and cleans up the plugin folder while preserving other-plugin.
	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if chk2 := ad.Check(opts); chk2.Installed {
		t.Fatalf("expected Installed=false after Uninstall, got %+v", chk2)
	}
	if _, err := os.Stat(pluginDir); !os.IsNotExist(err) {
		t.Fatalf("expected plugin dir removed on Uninstall, got err=%v", err)
	}
	itemsAfter, err := readCordisPatch(desktopPatch)
	if err != nil {
		t.Fatal(err)
	}
	if len(itemsAfter) != 1 || itemsAfter[0]["id"] != "other-plugin" {
		t.Fatalf("expected other-plugin preserved, got %+v", itemsAfter)
	}
}

func TestCheckFailsWhenPluginFileMissing(t *testing.T) {
	dshHome := t.TempDir()
	ad := &Adapter{DSHHome: dshHome}
	opts := agent.InstallOptions{
		Endpoint:       "http://127.0.0.1:4318/v1/traces",
		APIKey:         "ts_write_abc",
		CaptureContent: true,
	}
	if _, err := ad.Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := os.Remove(filepath.Join(dshHome, "profiles", "desktop", PluginDirName, "index.mjs")); err != nil {
		t.Fatal(err)
	}
	if chk := ad.Check(opts); chk.Installed {
		t.Fatalf("expected Installed=false when plugin index.mjs is missing, got %+v", chk)
	}
}
