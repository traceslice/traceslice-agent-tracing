package agent

import (
	"fmt"
	"log/slog"
	"sort"

	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

// Mode describes how an agent's traces are collected.
type Mode string

const (
	// ModeHookTranscript uses host lifecycle hooks + local transcript parsing (e.g. Codex, Claude Code).
	ModeHookTranscript Mode = "hook-transcript"
	// ModeNativeOTel configures the host agent's native runtime OTel plugin/exporter directly (e.g. DeepSeek Harness).
	ModeNativeOTel Mode = "native-otel"
)

// InstallOptions controls how an agent hook or native OTel plugin is installed.
type InstallOptions struct {
	BinaryPath     string
	Scope          string // "global" (default) or "project"
	ProjectDir     string // used when Scope == "project"
	Endpoint       string // normalized OTLP /v1/traces endpoint (used by native-otel agents)
	APIKey         string // TraceSlice write-scope API key (used by native-otel agents)
	Profile        string // optional agent profile(s), e.g. "desktop" for dsh-desktop
	CaptureContent bool   // whether native-otel plugins should capture prompt/response content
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
	TurnID         string
	TranscriptPath string
	CWD            string
	EventName      string
}

// ParseOptions passes hook/sync context and diagnostic logging into adapters that support it.
type ParseOptions struct {
	StoppedTurnID      string       // non-empty when invoked from a Stop hook that includes turn_id
	IncludeUnfinalized bool         // true in manual `sync` mode; false in hook mode
	Logger             *slog.Logger // optional diagnostic logger for parse warnings
}

// ParseResult contains parsed turns plus diagnostic counters.
type ParseResult struct {
	Turns              []ir.Turn
	SkippedUnfinalized int
	Warnings           int
}

// ContextualTranscriptAdapter is an optional extension of TranscriptAdapter for adapters
// that need hook context (e.g. stoppedTurnId) and emit structured parse diagnostics.
type ContextualTranscriptAdapter interface {
	TranscriptAdapter
	ParseTranscriptWithOptions(path string, opts ParseOptions) (ParseResult, error)
}

// HookResponder is an optional interface for adapters whose host agent expects a JSON
// response on stdout (e.g. Antigravity's protojson Stop hook contract).
type HookResponder interface {
	HookStdout() string
}

// ProcessLockProvider is an optional interface for adapters that require a
// cross-process lock file around hook and sync execution (e.g. OpenCode).
type ProcessLockProvider interface {
	ProcessLockName() string
}

// Adapter is the common interface implemented by every supported agent.
type Adapter interface {
	Name() string
	Mode() Mode
	Install(opts InstallOptions) (InstallResult, error)
	Uninstall(opts InstallOptions) error
	Check(opts InstallOptions) CheckResult
}

// TranscriptAdapter is implemented by Paradigm A agents (ModeHookTranscript)
// that trigger via lifecycle hooks and export by parsing local transcript files.
type TranscriptAdapter interface {
	Adapter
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
