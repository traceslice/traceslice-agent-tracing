package dsh

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
)

const (
	AgentName      = "dsh"
	EnvDSHHome     = "DSH_HOME"
	PluginPackage  = "@loongsuite/dsh-plugin"
	ManagedEntryID = "traceslice-dsh-otel"
	DefaultProfile = "web,headless"
)

// Adapter implements agent.Adapter for DeepSeek Harness (dsh) using Paradigm B (native runtime OTel plugin).
// Instead of parsing local transcript files, it configures `@loongsuite/dsh-plugin` in
// `$DSH_HOME/profiles/<profile>/cordis.patch.yml` so dsh exports standard OTel GenAI spans directly to TraceSlice.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests (ignored if DSH_HOME env is set unless DSHHome is set).
	HomeDir string
	// DSHHome overrides $DSH_HOME directly in tests.
	DSHHome string
	// RunPluginAdd overrides invoking `dsh plugin --profile <p> add @loongsuite/dsh-plugin` in tests.
	RunPluginAdd func(profile string) error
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

// Install writes the TraceSlice OTLP configuration into `$DSH_HOME/profiles/<profile>/cordis.patch.yml`
// and attempts to install `@loongsuite/dsh-plugin` via the `dsh` CLI if available on PATH.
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
	profiles := parseProfiles(opts.Profile)

	var paths []string
	var notes []string
	for _, profile := range profiles {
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

		if err := a.ensurePluginInstalled(profile); err != nil {
			notes = append(notes, fmt.Sprintf("Profile %q config written to %s; run `dsh plugin --profile %s add %s` to install the plugin package (%v).",
				profile, patchPath, profile, PluginPackage, err))
		} else {
			notes = append(notes, fmt.Sprintf("Installed %s and wrote OTLP config for profile %q (%s).", PluginPackage, profile, patchPath))
		}
	}

	notes = append(notes, fmt.Sprintf("Verify with: dsh --profile %s --dump-config | grep loongsuite", profiles[0]))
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

func (a *Adapter) ensurePluginInstalled(profile string) error {
	if a.RunPluginAdd != nil {
		return a.RunPluginAdd(profile)
	}
	bin, err := exec.LookPath("dsh")
	if err != nil {
		return errors.New("`dsh` CLI not found in PATH")
	}
	cmd := exec.Command(bin, "plugin", "--profile", profile, "add", PluginPackage)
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

func upsertCordisPatch(path string, entry map[string]any) error {
	items, err := readCordisPatch(path)
	if err != nil {
		return err
	}
	replaced := false
	for i, item := range items {
		if id, _ := item["id"].(string); id == ManagedEntryID {
			items[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		items = append(items, entry)
	}
	return writeCordisPatch(path, items)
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
		if id, _ := item["id"].(string); id != ManagedEntryID {
			kept = append(kept, item)
		}
	}
	return writeCordisPatch(path, kept)
}

func hasCordisPatch(path string) (bool, error) {
	items, err := readCordisPatch(path)
	if err != nil {
		return false, err
	}
	for _, item := range items {
		if id, _ := item["id"].(string); id == ManagedEntryID {
			return true, nil
		}
	}
	return false, nil
}
