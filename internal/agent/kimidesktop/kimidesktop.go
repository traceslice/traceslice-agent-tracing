package kimidesktop

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent/kimi"
)

const (
	AgentName         = "kimi-desktop"
	EnvKimiDesktopDir = "KIMI_DESKTOP_HOME"
)

// New returns an adapter for Moonshot AI's Kimi Desktop app (embedded kimi-code-v2 runtime).
func New() *kimi.Adapter {
	return NewWithHome("")
}

// NewWithHome creates a Kimi Desktop adapter anchored to an explicit user home directory (for tests).
func NewWithHome(homeDir string) *kimi.Adapter {
	return &kimi.Adapter{
		AgentNameOverride: AgentName,
		EnvHomeOverride:   EnvKimiDesktopDir,
		DefaultDirFunc: func(home string) string {
			return defaultKimiDesktopHome(home, homeDir == "")
		},
		DisplayName:          "Kimi Desktop",
		SkipInternalSessions: true,
		HomeDir:              homeDir,
	}
}

// defaultKimiDesktopHome resolves Kimi Desktop's embedded kimi-code home directory
// relative to the given user home directory.
func defaultKimiDesktopHome(home string, allowEnvOverride bool) string {
	var appDataRoot string
	switch runtime.GOOS {
	case "darwin":
		appDataRoot = filepath.Join(home, "Library", "Application Support")
	case "windows":
		if allowEnvOverride {
			if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
				appDataRoot = appData
			}
		}
		if appDataRoot == "" {
			appDataRoot = filepath.Join(home, "AppData", "Roaming")
		}
	default:
		if allowEnvOverride {
			if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
				appDataRoot = xdg
			}
		}
		if appDataRoot == "" {
			appDataRoot = filepath.Join(home, ".config")
		}
	}
	return filepath.Join(appDataRoot, "kimi-desktop", "daimon-share", "daimon", "runtime", "kimi-code", "home")
}
