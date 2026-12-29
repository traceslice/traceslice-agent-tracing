package version

import (
	"fmt"
	"runtime"
	"strings"
)

// Build-time variables injected via -ldflags.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// Display returns the human-readable version string (e.g. "v0.1.0" or "dev").
func Display() string {
	v := strings.TrimSpace(Version)
	if v == "" {
		return "dev"
	}
	if v == "dev" || strings.HasPrefix(v, "v") {
		return v
	}
	return "v" + v
}

// Short returns the bare version string without a leading "v" (e.g. "0.1.0" or "dev"),
// suitable for OTLP instrumentation scope version and HTTP User-Agent headers.
func Short() string {
	v := strings.TrimSpace(Version)
	if v == "" {
		return "dev"
	}
	return strings.TrimPrefix(v, "v")
}

// Platform returns the current OS/architecture pair (e.g. "darwin/arm64").
func Platform() string {
	return runtime.GOOS + "/" + runtime.GOARCH
}

// Format returns the multi-line CLI version output.
func Format() string {
	c := strings.TrimSpace(Commit)
	if c == "" {
		c = "none"
	}
	d := strings.TrimSpace(Date)
	if d == "" {
		d = "unknown"
	}
	return fmt.Sprintf("traceslice-agent-tracing %s\nCommit: %s\nBuilt: %s\nPlatform: %s",
		Display(), c, d, Platform())
}
