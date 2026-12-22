package qodercn

import (
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecompat"
)

const AgentName = "qoder-cn"

// New returns an Alibaba Qoder CN adapter (Claude-Hooks-compatible).
func New() *claudecompat.Adapter {
	return NewWithHome("")
}

// NewWithHome creates a Qoder CN adapter with an explicit home directory (for tests).
func NewWithHome(homeDir string) *claudecompat.Adapter {
	return claudecompat.New(claudecompat.Spec{
		AgentName:      AgentName,
		DirName:        ".qoder-cn",
		ConfigFileName: "settings.json",
		SearchSubdirs:  []string{"projects", "sessions", "transcripts"},
		HomeDir:        homeDir,
	})
}
