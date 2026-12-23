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
	webPatch := filepath.Join(dshHome, "profiles", "web", "cordis.patch.yml")
	if err := os.MkdirAll(filepath.Dir(webPatch), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := "- id: other-plugin\n  name: '@example/other'\n  config:\n    enabled: true\n"
	if err := os.WriteFile(webPatch, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	var addedProfiles []string
	ad := &Adapter{
		DSHHome: dshHome,
		RunPluginAdd: func(profile string) error {
			addedProfiles = append(addedProfiles, profile)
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
	if !strings.Contains(string(raw), "other-plugin") {
		t.Fatalf("existing plugin entry lost: %s", string(raw))
	}
	if !strings.Contains(string(raw), "Authorization: Bearer ts_write_abc") {
		t.Fatalf("missing Bearer header in cordis.patch.yml: %s", string(raw))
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
		t.Fatalf("expected 2 entries (other-plugin + traceslice-dsh-otel), got %d", len(items))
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
