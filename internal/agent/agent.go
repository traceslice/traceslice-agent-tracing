package agent

import (
	"fmt"
	"sort"

	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

// InstallOptions controls how an agent hook/config is installed.
type InstallOptions struct {
	BinaryPath string
	Scope      string // "global" (default) or "project"
	ProjectDir string // used when Scope == "project"
}

// InstallResult reports what files were modified and any follow-up hint for the user.
type InstallResult struct {
	ConfigPath string
	Notes      []string
}

// CheckResult describes the current local installation state of an agent.
type CheckResult struct {
	Installed  bool
	ConfigPath string
	Detail     string
}

// HookEvent is the normalized payload received from an agent's lifecycle hook on stdin.
type HookEvent struct {
	SessionID      string
	TranscriptPath string
	CWD            string
	EventName      string
}

// Adapter encapsulates all agent-specific installation and transcript parsing logic.
type Adapter interface {
	Name() string
	Install(opts InstallOptions) (InstallResult, error)
	Uninstall(opts InstallOptions) error
	Check(opts InstallOptions) CheckResult
	ParseHookStdin(data []byte) (HookEvent, error)
	ResolveTranscript(ev HookEvent) (string, error)
	ParseTranscript(path string) ([]ir.Turn, error)
}

// Registry holds all registered agent adapters.
type Registry struct {
	adapters map[string]Adapter
}

// NewRegistry builds a registry from the provided adapters.
func NewRegistry(adapters ...Adapter) *Registry {
	m := make(map[string]Adapter, len(adapters))
	for _, a := range adapters {
		m[a.Name()] = a
	}
	return &Registry{adapters: m}
}

// Get looks up an adapter by name.
func (r *Registry) Get(name string) (Adapter, error) {
	a, ok := r.adapters[name]
	if !ok {
		return nil, fmt.Errorf("unsupported agent %q (supported: %v)", name, r.Names())
	}
	return a, nil
}

// Names returns all registered adapter names in sorted order.
func (r *Registry) Names() []string {
	out := make([]string, 0, len(r.adapters))
	for k := range r.adapters {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
