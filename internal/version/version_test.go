package version

import (
	"runtime"
	"strings"
	"testing"
)

func TestVersionFormatting(t *testing.T) {
	origVer, origCommit, origDate := Version, Commit, Date
	t.Cleanup(func() {
		Version, Commit, Date = origVer, origCommit, origDate
	})

	t.Run("default dev", func(t *testing.T) {
		Version, Commit, Date = "dev", "none", "unknown"
		if got := Display(); got != "dev" {
			t.Fatalf("Display() = %q, want %q", got, "dev")
		}
		if got := Short(); got != "dev" {
			t.Fatalf("Short() = %q, want %q", got, "dev")
		}
		out := Format()
		want := "traceslice-agent-tracing dev\nCommit: none\nBuilt: unknown\nPlatform: " + runtime.GOOS + "/" + runtime.GOARCH
		if out != want {
			t.Fatalf("Format() =\n%s\nwant:\n%s", out, want)
		}
	})

	t.Run("release version without v prefix", func(t *testing.T) {
		Version, Commit, Date = "0.1.0", "abc1234", "2026-06-01T10:00:00Z"
		if got := Display(); got != "v0.1.0" {
			t.Fatalf("Display() = %q, want %q", got, "v0.1.0")
		}
		if got := Short(); got != "0.1.0" {
			t.Fatalf("Short() = %q, want %q", got, "0.1.0")
		}
		out := Format()
		if !strings.Contains(out, "traceslice-agent-tracing v0.1.0\nCommit: abc1234\nBuilt: 2026-06-01T10:00:00Z\nPlatform: ") {
			t.Fatalf("unexpected Format() output:\n%s", out)
		}
	})

	t.Run("release version with v prefix", func(t *testing.T) {
		Version, Commit, Date = "v0.2.3", "def5678", "2026-06-02T12:00:00Z"
		if got := Display(); got != "v0.2.3" {
			t.Fatalf("Display() = %q, want %q", got, "v0.2.3")
		}
		if got := Short(); got != "0.2.3" {
			t.Fatalf("Short() = %q, want %q", got, "0.2.3")
		}
	})
}
