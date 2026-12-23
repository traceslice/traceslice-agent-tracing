package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	EnvConfigDir   = "TRACESLICE_CONFIG_DIR"
	EnvEndpoint    = "TRACESLICE_OTLP_ENDPOINT"
	EnvAPIKey      = "TRACESLICE_API_KEY"
	EnvEnvironment = "TRACESLICE_ENVIRONMENT"
	EnvUserID      = "TRACESLICE_USER_ID"
	EnvDisabled    = "TRACESLICE_DISABLED"

	ProjectConfigFileName = ".traceslice.json"
	DefaultEndpoint       = "https://cloud.traceslice.com"
	DefaultTimeoutSeconds = 5
	DefaultMaxAttrBytes   = 256 * 1024 // 256 KiB per content attribute to stay well below 1 MiB row budget
)

// Config represents the merged global + project + env configuration.
type Config struct {
	Enabled        bool                   `json:"enabled"`
	Endpoint       string                 `json:"endpoint"`
	APIKey         string                 `json:"api_key"`
	Environment    string                 `json:"environment,omitempty"`
	UserID         string                 `json:"user_id,omitempty"`
	Tags           []string               `json:"tags,omitempty"`
	TimeoutSeconds int                    `json:"timeout_seconds,omitempty"`
	MaxAttrBytes   int                    `json:"max_attr_bytes,omitempty"`
	Agents         map[string]AgentConfig `json:"agents,omitempty"`
}

// AgentConfig holds per-agent enablement and metadata.
type AgentConfig struct {
	Enabled     bool   `json:"enabled"`
	Scope       string `json:"scope,omitempty"`
	ConfigPath  string `json:"config_path,omitempty"`
	ConnectedAt string `json:"connected_at,omitempty"`
}

// ProjectOverride allows project-level overrides in <project>/.traceslice.json.
type ProjectOverride struct {
	Enabled     *bool    `json:"enabled,omitempty"`
	Endpoint    string   `json:"endpoint,omitempty"`
	APIKey      string   `json:"api_key,omitempty"`
	Environment string   `json:"environment,omitempty"`
	UserID      string   `json:"user_id,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

// Dir returns the configuration root directory (default ~/.traceslice).
func Dir() (string, error) {
	if v := strings.TrimSpace(os.Getenv(EnvConfigDir)); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home dir: %w", err)
	}
	return filepath.Join(home, ".traceslice"), nil
}

// FilePath returns the path to ~/.traceslice/config.json.
func FilePath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// StateDir returns ~/.traceslice/state.
func StateDir() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "state"), nil
}

// LogFilePath returns ~/.traceslice/logs/collector.log.
func LogFilePath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "logs", "collector.log"), nil
}

// Default returns a Config populated with safe defaults.
func Default() Config {
	return Config{
		Enabled:        true,
		TimeoutSeconds: DefaultTimeoutSeconds,
		MaxAttrBytes:   DefaultMaxAttrBytes,
		Agents:         map[string]AgentConfig{},
	}
}

// Load reads global config, overlays optional project config (searched upward from cwd),
// and finally applies environment variables.
func Load(cwd string) (Config, error) {
	cfg := Default()

	path, err := FilePath()
	if err != nil {
		return cfg, err
	}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parse config %s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return cfg, fmt.Errorf("read config %s: %w", path, err)
	}

	if cfg.Agents == nil {
		cfg.Agents = map[string]AgentConfig{}
	}

	if cwd != "" {
		if override, ok, err := loadProjectOverride(cwd); err != nil {
			return cfg, err
		} else if ok {
			applyProjectOverride(&cfg, override)
		}
	}

	applyEnv(&cfg)

	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = DefaultTimeoutSeconds
	}
	if cfg.MaxAttrBytes <= 0 {
		cfg.MaxAttrBytes = DefaultMaxAttrBytes
	}

	return cfg, nil
}

// Save writes the global config atomically with 0600 permissions.
func Save(cfg Config) error {
	path, err := FilePath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit config: %w", err)
	}
	return nil
}

// Timeout returns the configured HTTP export timeout.
func (c Config) Timeout() time.Duration {
	if c.TimeoutSeconds <= 0 {
		return time.Duration(DefaultTimeoutSeconds) * time.Second
	}
	return time.Duration(c.TimeoutSeconds) * time.Second
}

// TraceEndpoint normalizes the OTLP HTTP traces endpoint URL so it always ends with /v1/traces.
func (c Config) TraceEndpoint() (string, error) {
	return NormalizeTraceEndpoint(c.Endpoint)
}

// NormalizeTraceEndpoint validates and normalizes an OTLP HTTP endpoint to end with /v1/traces.
func NormalizeTraceEndpoint(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("otlp endpoint is empty")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid otlp endpoint %q", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported otlp endpoint scheme %q", u.Scheme)
	}
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(p, "/v1/traces") {
		p += "/v1/traces"
	}
	u.Path = p
	return u.String(), nil
}

// MaskAPIKey returns a safe prefix-only representation for logs and status output.
func MaskAPIKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return "(not set)"
	}
	if len(key) <= 8 {
		return key[:2] + "****"
	}
	return key[:8] + "..." + key[len(key)-4:]
}

func loadProjectOverride(cwd string) (ProjectOverride, bool, error) {
	dir, err := filepath.Abs(cwd)
	if err != nil {
		return ProjectOverride{}, false, nil
	}
	for {
		candidate := filepath.Join(dir, ProjectConfigFileName)
		data, err := os.ReadFile(candidate)
		if err == nil {
			var ov ProjectOverride
			if err := json.Unmarshal(data, &ov); err != nil {
				return ProjectOverride{}, false, fmt.Errorf("parse project config %s: %w", candidate, err)
			}
			return ov, true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return ProjectOverride{}, false, fmt.Errorf("read project config %s: %w", candidate, err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ProjectOverride{}, false, nil
		}
		dir = parent
	}
}

func applyProjectOverride(cfg *Config, ov ProjectOverride) {
	if ov.Enabled != nil {
		cfg.Enabled = *ov.Enabled
	}
	if strings.TrimSpace(ov.Endpoint) != "" {
		cfg.Endpoint = strings.TrimSpace(ov.Endpoint)
	}
	if strings.TrimSpace(ov.APIKey) != "" {
		cfg.APIKey = strings.TrimSpace(ov.APIKey)
	}
	if strings.TrimSpace(ov.Environment) != "" {
		cfg.Environment = strings.TrimSpace(ov.Environment)
	}
	if strings.TrimSpace(ov.UserID) != "" {
		cfg.UserID = strings.TrimSpace(ov.UserID)
	}
	if len(ov.Tags) > 0 {
		cfg.Tags = append([]string(nil), ov.Tags...)
	}
}

func applyEnv(cfg *Config) {
	if v := strings.TrimSpace(os.Getenv(EnvEndpoint)); v != "" {
		cfg.Endpoint = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvAPIKey)); v != "" {
		cfg.APIKey = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvEnvironment)); v != "" {
		cfg.Environment = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvUserID)); v != "" {
		cfg.UserID = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvDisabled)); v == "1" || strings.EqualFold(v, "true") {
		cfg.Enabled = false
	}
}
