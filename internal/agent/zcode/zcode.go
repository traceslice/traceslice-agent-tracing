package zcode

import (
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecompat"
)

const AgentName = "zcode"

// New returns a Zhipu ZCode adapter (Claude-Hooks-compatible).
func New() *claudecompat.Adapter {
	return NewWithHome("")
}

// NewWithHome creates a ZCode adapter with an explicit home directory (for tests).
func NewWithHome(homeDir string) *claudecompat.Adapter {
	return claudecompat.New(claudecompat.Spec{
		AgentName:      AgentName,
		DirName:        ".zcode",
		ConfigFileName: "config.json",
		SearchSubdirs:  []string{"projects", "sessions", "transcripts"},
		SetHooksEnable: true,
		ExtraNotes: []string{
			"If using project-level hooks in ZCode, authorize the hook via `zcode hooks trust review` and `zcode hooks trust grant`.",
		},
		HomeDir: homeDir,
	})
}
