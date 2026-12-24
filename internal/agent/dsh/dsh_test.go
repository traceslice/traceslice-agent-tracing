package dsh

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

func TestInstallCheckUninstallPreservesOtherPlugins(t *testing.T) {
	dshHome := t.TempDir()
	pluginDir := filepath.Join(t.TempDir(), "dsh-plugin")
	webPatch := filepath.Join(dshHome, "profiles", "web", "cordis.patch.yml")
	if err := os.MkdirAll(filepath.Dir(webPatch), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := "- id: other-plugin\n  name: '@example/other'\n  config:\n    enabled: true\n"
	if err := os.WriteFile(webPatch, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	var addedProfiles []string
	var addedSpecs []string
	ad := &Adapter{
		DSHHome:   dshHome,
		PluginDir: pluginDir,
		RunPluginAdd: func(profile, spec string) error {
			addedProfiles = append(addedProfiles, profile)
			addedSpecs = append(addedSpecs, spec)
			return nil
		},
	}

	opts := agent.InstallOptions{
		Endpoint:       "http://127.0.0.1:4318/v1/traces",
		APIKey:         "ts_write_abc",
		Profile:        "web,headless",
		CaptureContent: true,
	}

	res, err := ad.Install(opts)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if len(addedProfiles) != 2 || addedProfiles[0] != "web" || addedProfiles[1] != "headless" {
		t.Fatalf("unexpected addedProfiles: %v", addedProfiles)
	}
	expectedSpec := "file:" + filepath.ToSlash(pluginDir)
	for i, spec := range addedSpecs {
		if spec != expectedSpec {
			t.Fatalf("addedSpecs[%d] = %q, want %q", i, spec, expectedSpec)
		}
	}

	// Verify embedded plugin files were extracted.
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
	if !strings.Contains(configPath, "web/cordis.patch.yml") || !strings.Contains(configPath, "headless/cordis.patch.yml") {
		t.Fatalf("unexpected ConfigPath: %s", res.ConfigPath)
	}

	chk := ad.Check(opts)
	if !chk.Installed || !strings.Contains(chk.Detail, "web, headless") {
		t.Fatalf("unexpected Check: %+v", chk)
	}

	raw, err := os.ReadFile(webPatch)
	if err != nil {
		t.Fatal(err)
	}
	rawStr := string(raw)
	if !strings.Contains(rawStr, "other-plugin") {
		t.Fatalf("existing plugin entry lost: %s", rawStr)
	}
	if !strings.Contains(rawStr, "insert:") {
		t.Fatalf("expected Cordis insert patch block in cordis.patch.yml: %s", rawStr)
	}
	if !strings.Contains(rawStr, "name: "+PluginPackage) {
		t.Fatalf("expected plugin package name %q in cordis.patch.yml: %s", PluginPackage, rawStr)
	}
	if !strings.Contains(rawStr, "Authorization: Bearer ts_write_abc") {
		t.Fatalf("missing Bearer header in cordis.patch.yml: %s", rawStr)
	}

	// Idempotent re-install should not duplicate entries.
	if _, err := ad.Install(opts); err != nil {
		t.Fatalf("second Install: %v", err)
	}
	items, err := readCordisPatch(webPatch)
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

	// Uninstall removes only our managed entry.
	if err := ad.Uninstall(opts); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if chk2 := ad.Check(opts); chk2.Installed {
		t.Fatalf("expected Installed=false after Uninstall, got %+v", chk2)
	}
	itemsAfter, err := readCordisPatch(webPatch)
	if err != nil {
		t.Fatal(err)
	}
	if len(itemsAfter) != 1 || itemsAfter[0]["id"] != "other-plugin" {
		t.Fatalf("expected other-plugin preserved, got %+v", itemsAfter)
	}
}

func TestInstallMigratesLegacyTopLevelEntry(t *testing.T) {
	dshHome := t.TempDir()
	pluginDir := filepath.Join(t.TempDir(), "dsh-plugin")
	webPatch := filepath.Join(dshHome, "profiles", "web", "cordis.patch.yml")
	if err := os.MkdirAll(filepath.Dir(webPatch), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := "- id: traceslice-dsh-otel\n  name: '@loongsuite/dsh-plugin'\n  config:\n    endpoint: http://old\n"
	if err := os.WriteFile(webPatch, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := &Adapter{
		DSHHome:      dshHome,
		PluginDir:    pluginDir,
		RunPluginAdd: func(profile, spec string) error { return nil },
	}
	opts := agent.InstallOptions{
		Endpoint:       "http://127.0.0.1:4318/v1/traces",
		APIKey:         "ts_write_new",
		Profile:        "web",
		CaptureContent: true,
	}

	if _, err := ad.Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	items, err := readCordisPatch(webPatch)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected legacy entry replaced by single insert block, got %d: %+v", len(items), items)
	}
	ins, ok := extractInsertList(items[0])
	if !ok || len(ins) != 1 || ins[0]["name"] != PluginPackage {
		t.Fatalf("expected migrated insert entry for %s, got %+v", PluginPackage, items[0])
	}
}
