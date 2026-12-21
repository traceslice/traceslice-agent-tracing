package workbuddy

import (
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecompat"
)

const AgentName = "workbuddy"

// New returns a Tencent WorkBuddy adapter (Claude-Hooks-compatible).
func New() *claudecompat.Adapter {
	return NewWithHome("")
}

// NewWithHome creates a WorkBuddy adapter with an explicit home directory (for tests).
func NewWithHome(homeDir string) *claudecompat.Adapter {
	return claudecompat.New(claudecompat.Spec{
		AgentName:      AgentName,
		DirName:        ".workbuddy",
		ConfigFileName: "settings.json",
		SearchSubdirs:  []string{"projects", "sessions", "transcripts"},
		HomeDir:        homeDir,
	})
}
