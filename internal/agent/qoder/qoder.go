package qoder

import (
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecompat"
)

const AgentName = "qoder"

// New returns an Alibaba Qoder adapter (Claude-Hooks-compatible).
func New() *claudecompat.Adapter {
	return NewWithHome("")
}

// NewWithHome creates a Qoder adapter with an explicit home directory (for tests).
func NewWithHome(homeDir string) *claudecompat.Adapter {
	return claudecompat.New(claudecompat.Spec{
		AgentName:      AgentName,
		DirName:        ".qoder",
		ConfigFileName: "settings.json",
		SearchSubdirs:  []string{"projects", "sessions", "transcripts"},
		HomeDir:        homeDir,
	})
}
