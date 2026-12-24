package dsh

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
)

//go:embed plugin/*
var embeddedPluginFS embed.FS

const (
	AgentName      = "dsh"
	EnvDSHHome     = "DSH_HOME"
	PluginPackage  = "traceslice-dsh-plugin"
	ManagedEntryID = "traceslice-dsh-otel"
	DefaultProfile = "web,headless"
)

// Adapter implements agent.Adapter for DeepSeek Harness (dsh) using Paradigm B (native runtime OTel plugin).
// Instead of requiring an npm registry package, it extracts an embedded zero-dependency Cordis plugin
// (`traceslice-dsh-plugin`) to a local directory, installs it via `dsh plugin --profile <p> add file:<dir>`,
// and mounts it in `$DSH_HOME/profiles/<profile>/cordis.patch.yml` using a Cordis `insert` patch entry.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests (ignored if DSH_HOME env is set unless DSHHome is set).
	HomeDir string
	// DSHHome overrides $DSH_HOME directly in tests.
	DSHHome string
	// PluginDir overrides the local extraction directory (default ~/.traceslice/plugins/dsh) in tests.
	PluginDir string
	// RunPluginAdd overrides invoking `dsh plugin --profile <p> add <spec>` in tests.
	RunPluginAdd func(profile, spec string) error
}

// New returns a DeepSeek Harness adapter.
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

func (a *Adapter) pluginDir() (string, error) {
	if a.PluginDir != "" {
		return filepath.Abs(a.PluginDir)
	}
	if a.HomeDir != "" {
		return filepath.Abs(filepath.Join(a.HomeDir, ".traceslice", "plugins", "dsh"))
	}
	cfgDir, err := config.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(cfgDir, "plugins", "dsh"))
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
		return []string{"web", "headless"}
	}
	return out
}

// extractEmbeddedPlugin writes the embedded plugin files into dir, overwriting any previous version.
func extractEmbeddedPlugin(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create dsh plugin dir %s: %w", dir, err)
	}
	entries, err := fs.ReadDir(embeddedPluginFS, "plugin")
	if err != nil {
		return fmt.Errorf("read embedded dsh plugin: %w", err)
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

// Install extracts the embedded `traceslice-dsh-plugin` locally, registers it with each target
// dsh profile via `dsh plugin --profile <p> add file:<dir>`, and writes the TraceSlice OTLP
// configuration into `$DSH_HOME/profiles/<profile>/cordis.patch.yml` as an `insert` patch entry.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	if strings.TrimSpace(opts.Endpoint) == "" {
		return agent.InstallResult{}, errors.New("otlp endpoint is required for dsh")
	}
	if strings.TrimSpace(opts.APIKey) == "" {
		return agent.InstallResult{}, errors.New("api key is required for dsh")
	}

	dshHome, err := a.dshHomeDir()
	if err != nil {
		return agent.InstallResult{}, err
	}
	pluginDir, err := a.pluginDir()
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := extractEmbeddedPlugin(pluginDir); err != nil {
		return agent.InstallResult{}, err
	}
	pluginSpec := "file:" + filepath.ToSlash(pluginDir)

	profiles := parseProfiles(opts.Profile)

	var paths []string
	var notes []string
	notes = append(notes, fmt.Sprintf("Extracted embedded %s to %s.", PluginPackage, pluginDir))

	for _, profile := range profiles {
		pluginErr := a.ensurePluginInstalled(profile, pluginSpec)

		patchPath := filepath.Join(dshHome, "profiles", profile, "cordis.patch.yml")
		if err := os.MkdirAll(filepath.Dir(patchPath), 0o755); err != nil {
			return agent.InstallResult{}, fmt.Errorf("create dsh profile dir %s: %w", profile, err)
		}

		entry := map[string]any{
			"id":   ManagedEntryID,
			"name": PluginPackage,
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

		if pluginErr != nil {
			notes = append(notes, fmt.Sprintf("Profile %q config written to %s; run `dsh plugin --profile %s add %s` to install the plugin package (%v).",
				profile, patchPath, profile, pluginSpec, pluginErr))
		} else {
			notes = append(notes, fmt.Sprintf("Installed %s and wrote OTLP config for profile %q (%s).", PluginPackage, profile, patchPath))
		}
	}

	notes = append(notes, fmt.Sprintf("Verify with: dsh --profile %s --dump-config | grep %s", profiles[0], PluginPackage))
	return agent.InstallResult{
		ConfigPath: strings.Join(paths, ", "),
		Notes:      notes,
	}, nil
}

// Uninstall removes our managed OTLP entry from `$DSH_HOME/profiles/<profile>/cordis.patch.yml`.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	dshHome, err := a.dshHomeDir()
	if err != nil {
		return err
	}
	for _, profile := range parseProfiles(opts.Profile) {
		patchPath := filepath.Join(dshHome, "profiles", profile, "cordis.patch.yml")
		if err := removeCordisPatch(patchPath); err != nil {
			return err
		}
	}
	return nil
}

// Check verifies whether any configured dsh profile contains our managed OTLP plugin entry.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	dshHome, err := a.dshHomeDir()
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	profiles := parseProfiles(opts.Profile)
	var configured []string
	var paths []string
	for _, profile := range profiles {
		patchPath := filepath.Join(dshHome, "profiles", profile, "cordis.patch.yml")
		ok, err := hasCordisPatch(patchPath)
		if err == nil && ok {
			configured = append(configured, profile)
			paths = append(paths, patchPath)
		}
	}
	if len(configured) == 0 {
		return agent.CheckResult{
			ConfigPath: filepath.Join(dshHome, "profiles"),
			Detail:     "native OTel plugin not configured",
		}
	}
	return agent.CheckResult{
		Installed:  true,
		ConfigPath: strings.Join(paths, ", "),
		Detail:     fmt.Sprintf("native OTel plugin configured for profiles: %s", strings.Join(configured, ", ")),
	}
}

func (a *Adapter) ensurePluginInstalled(profile, spec string) error {
	if a.RunPluginAdd != nil {
		return a.RunPluginAdd(profile, spec)
	}
	bin, err := exec.LookPath("dsh")
	if err != nil {
		return errors.New("`dsh` CLI not found in PATH")
	}
	cmd := exec.Command(bin, "plugin", "--profile", profile, "add", spec)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

// --- cordis.patch.yml helpers ---
//
// In DeepSeek Harness, a profile's `cordis.patch.yml` is a list of Cordis loader patches:
//   - Bare objects `{ id: ..., config: ... }` patch an *existing* entry by id.
//   - Objects `{ insert: [ { id: ..., name: ..., config: ... } ] }` append *new* entries.
// We mount `traceslice-dsh-otel` inside an `insert` patch item, while preserving all other
// user patches and cleaning up any legacy top-level `traceslice-dsh-otel` entries.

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
		// Drop any legacy top-level managed entry (from versions prior to `insert:` support).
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
			if len(filtered) == 0 {
				// Drop the insert block if it only held our managed entry (and no other fields).
				if len(item) == 1 {
					continue
				}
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
