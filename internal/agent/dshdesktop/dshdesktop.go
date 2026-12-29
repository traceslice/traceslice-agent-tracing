package dshdesktop

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

//go:embed plugin/*
var embeddedPluginFS embed.FS

const (
	AgentName           = "dsh-desktop"
	EnvDSHHome          = "DSH_HOME"
	PluginDirName       = "traceslice-dsh-plugin"
	RelativePluginEntry = "./" + PluginDirName + "/index.mjs"
	ManagedEntryID      = "traceslice-dsh-otel"
	DefaultProfile      = "desktop"
)

// Adapter implements agent.Adapter for DeepSeek Harness Desktop (`dsh-desktop`) using Paradigm B
// (native runtime OTel plugin).
//
// DeepSeek Harness Desktop manages `$DSH_HOME/profiles/desktop` (default `~/.dsh/profiles/desktop`)
// exclusively via its Electron host and does not require a global `dsh` CLI on PATH. Because Cordis
// resolves relative plugin paths anchored beside `cordis.patch.yml`, Install extracts the embedded
// zero-dependency ESM plugin into `$DSH_HOME/profiles/<profile>/traceslice-dsh-plugin/` and mounts
// `./traceslice-dsh-plugin/index.mjs` via an `insert` patch entry in `cordis.patch.yml` — with zero
// npm, pnpm, or `dsh` CLI dependency.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests (ignored if DSH_HOME env is set unless DSHHome is set).
	HomeDir string
	// DSHHome overrides $DSH_HOME directly in tests.
	DSHHome string
}

// New returns a DeepSeek Harness Desktop adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Name() string     { return AgentName }
func (a *Adapter) Mode() agent.Mode { return agent.ModeNativeOTel }

func (a *Adapter) dshHomeDir() (string, error) {
	if a.DSHHome != "" {
		return a.DSHHome, nil
	}
	if env := strings.TrimSpace(os.Getenv(EnvDSHHome)); env != "" {
		return env, nil
	}
	home := a.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
	}
	return filepath.Join(home, ".dsh"), nil
}

func parseProfiles(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		raw = DefaultProfile
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []string{DefaultProfile}
	}
	return out
}

// extractEmbeddedPlugin writes the embedded plugin files into dir, overwriting any previous version.
func extractEmbeddedPlugin(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create dsh-desktop plugin dir %s: %w", dir, err)
	}
	entries, err := fs.ReadDir(embeddedPluginFS, "plugin")
	if err != nil {
		return fmt.Errorf("read embedded dsh-desktop plugin: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := embeddedPluginFS.ReadFile("plugin/" + entry.Name())
		if err != nil {
			return fmt.Errorf("read embedded plugin/%s: %w", entry.Name(), err)
		}
		dst := filepath.Join(dir, entry.Name())
		tmp := dst + ".tmp"
		if err := os.WriteFile(tmp, data, 0o644); err != nil {
			return fmt.Errorf("write temp %s: %w", dst, err)
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("commit %s: %w", dst, err)
		}
	}
	return nil
}

// Install extracts the embedded `traceslice-dsh-plugin` alongside each target profile's
// `cordis.patch.yml` (default: `$DSH_HOME/profiles/desktop`) and mounts it via a Cordis
// `insert` patch entry using the relative path `./traceslice-dsh-plugin/index.mjs`.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	if strings.TrimSpace(opts.Endpoint) == "" {
		return agent.InstallResult{}, errors.New("otlp endpoint is required for dsh-desktop")
	}
	if strings.TrimSpace(opts.APIKey) == "" {
		return agent.InstallResult{}, errors.New("api key is required for dsh-desktop")
	}

	dshHome, err := a.dshHomeDir()
	if err != nil {
		return agent.InstallResult{}, err
	}
	profiles := parseProfiles(opts.Profile)

	var paths []string
	var notes []string
	for _, profile := range profiles {
		profileDir := filepath.Join(dshHome, "profiles", profile)
		pluginDir := filepath.Join(profileDir, PluginDirName)
		if err := extractEmbeddedPlugin(pluginDir); err != nil {
			return agent.InstallResult{}, err
		}

		patchPath := filepath.Join(profileDir, "cordis.patch.yml")
		entry := map[string]any{
			"id":   ManagedEntryID,
			"name": RelativePluginEntry,
			"config": map[string]any{
				"endpoint":    opts.Endpoint,
				"serviceName": AgentName,
				"headers": map[string]any{
					"Authorization": "Bearer " + strings.TrimSpace(opts.APIKey),
				},
				"captureContent": opts.CaptureContent,
			},
		}
		if err := upsertCordisPatch(patchPath, entry); err != nil {
			return agent.InstallResult{}, err
		}
		paths = append(paths, patchPath)
		notes = append(notes, fmt.Sprintf("Installed embedded plugin to %s and updated %s.", pluginDir, patchPath))
	}

	notes = append(notes, "Restart DeepSeek Harness Desktop (if currently running) to activate the tracing plugin.")
	return agent.InstallResult{
		ConfigPath: strings.Join(paths, ", "),
		Notes:      notes,
	}, nil
}

// Uninstall removes our managed OTLP entry from `$DSH_HOME/profiles/<profile>/cordis.patch.yml`
// and cleans up the extracted `traceslice-dsh-plugin` directory.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	dshHome, err := a.dshHomeDir()
	if err != nil {
		return err
	}
	for _, profile := range parseProfiles(opts.Profile) {
		profileDir := filepath.Join(dshHome, "profiles", profile)
		patchPath := filepath.Join(profileDir, "cordis.patch.yml")
		if err := removeCordisPatch(patchPath); err != nil {
			return err
		}
		pluginDir := filepath.Join(profileDir, PluginDirName)
		if err := os.RemoveAll(pluginDir); err != nil {
			return fmt.Errorf("remove plugin dir %s: %w", pluginDir, err)
		}
	}
	return nil
}

// Check verifies whether any configured dsh-desktop profile contains both our managed OTLP patch
// entry and the extracted plugin entrypoint file.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	dshHome, err := a.dshHomeDir()
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	profiles := parseProfiles(opts.Profile)
	var configured []string
	var paths []string
	for _, profile := range profiles {
		profileDir := filepath.Join(dshHome, "profiles", profile)
		patchPath := filepath.Join(profileDir, "cordis.patch.yml")
		pluginEntry := filepath.Join(profileDir, PluginDirName, "index.mjs")
		ok, err := hasCordisPatch(patchPath)
		if err == nil && ok {
			if _, statErr := os.Stat(pluginEntry); statErr == nil {
				configured = append(configured, profile)
				paths = append(paths, patchPath)
			}
		}
	}
	if len(configured) == 0 {
		return agent.CheckResult{
			ConfigPath: filepath.Join(dshHome, "profiles", profiles[0], "cordis.patch.yml"),
			Detail:     "native OTel plugin not configured",
		}
	}
	return agent.CheckResult{
		Installed:  true,
		ConfigPath: strings.Join(paths, ", "),
		Detail:     fmt.Sprintf("native OTel plugin configured for profile(s): %s", strings.Join(configured, ", ")),
	}
}

// --- cordis.patch.yml helpers ---
//
// In DeepSeek Harness, a profile's `cordis.patch.yml` is a list of Cordis loader patches:
//   - Bare objects `{ id: ..., config: ... }` patch an *existing* entry by id.
//   - Objects `{ insert: [ { id: ..., name: ..., config: ... } ] }` append *new* entries.
// Inserted relative plugin paths (e.g. `./traceslice-dsh-plugin/index.mjs`) are anchored beside
// `cordis.patch.yml`, so no pnpm or `dsh` CLI installation step is required.

func readCordisPatch(path string) ([]map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil
	}
	var items []map[string]any
	if err := yaml.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return items, nil
}

func writeCordisPatch(path string, items []map[string]any) error {
	var data []byte
	if len(items) > 0 {
		var err error
		data, err = yaml.Marshal(items)
		if err != nil {
			return fmt.Errorf("marshal %s: %w", path, err)
		}
	} else {
		data = []byte("[]\n")
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write temp %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit %s: %w", path, err)
	}
	return nil
}

func extractInsertList(item map[string]any) ([]map[string]any, bool) {
	raw, ok := item["insert"]
	if !ok || raw == nil {
		return nil, false
	}
	switch list := raw.(type) {
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, elem := range list {
			if m, ok := elem.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out, true
	case []map[string]any:
		return list, true
	default:
		return nil, false
	}
}

func upsertCordisPatch(path string, entry map[string]any) error {
	items, err := readCordisPatch(path)
	if err != nil {
		return err
	}

	var kept []map[string]any
	replaced := false
	for _, item := range items {
		if id, _ := item["id"].(string); id == ManagedEntryID {
			continue
		}
		if ins, ok := extractInsertList(item); ok {
			for i, sub := range ins {
				if id, _ := sub["id"].(string); id == ManagedEntryID {
					ins[i] = entry
					replaced = true
					break
				}
			}
			item["insert"] = ins
		}
		kept = append(kept, item)
	}
	if !replaced {
		kept = append(kept, map[string]any{
			"insert": []map[string]any{entry},
		})
	}
	return writeCordisPatch(path, kept)
}

func removeCordisPatch(path string) error {
	items, err := readCordisPatch(path)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	var kept []map[string]any
	for _, item := range items {
		if id, _ := item["id"].(string); id == ManagedEntryID {
			continue
		}
		if ins, ok := extractInsertList(item); ok {
			var filtered []map[string]any
			for _, sub := range ins {
				if id, _ := sub["id"].(string); id != ManagedEntryID {
					filtered = append(filtered, sub)
				}
			}
			if len(filtered) == 0 && len(item) == 1 {
				continue
			}
			item["insert"] = filtered
		}
		kept = append(kept, item)
	}
	return writeCordisPatch(path, kept)
}

func hasCordisPatch(path string) (bool, error) {
	items, err := readCordisPatch(path)
	if err != nil {
		return false, err
	}
	for _, item := range items {
		if ins, ok := extractInsertList(item); ok {
			for _, sub := range ins {
				if id, _ := sub["id"].(string); id == ManagedEntryID {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
