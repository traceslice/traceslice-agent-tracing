package agent

import (
	"runtime"
	"strings"
)

// FormatShellCommand builds a shell command string invoking binaryPath with args,
// applying OS-appropriate quoting only when needed so paths with spaces, quotes,
// or special characters work reliably on macOS, Linux, and Windows.
func FormatShellCommand(binaryPath string, args ...string) string {
	return FormatShellCommandForOS(runtime.GOOS, binaryPath, args...)
}

// FormatShellCommandForOS builds a shell command string for the specified GOOS.
func FormatShellCommandForOS(goos, binaryPath string, args ...string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, QuoteShellArgForOS(goos, binaryPath))
	for _, a := range args {
		parts = append(parts, QuoteShellArgForOS(goos, a))
	}
	return strings.Join(parts, " ")
}

// QuoteShellArgForOS quotes a single shell argument only when it contains whitespace
// or shell metacharacters. On Windows (or for Windows drive/UNC paths), double quotes
// are used for compatibility with cmd.exe and Windows shell wrappers; on POSIX systems,
// single quotes are used to prevent any shell expansion.
func QuoteShellArgForOS(goos, arg string) string {
	if arg == "" {
		if goos == "windows" {
			return `""`
		}
		return "''"
	}
	if goos == "windows" || looksLikeWindowsPath(arg) {
		if !strings.ContainsAny(arg, " \t\n\r\"'&|<>^()%!") {
			return arg
		}
		return `"` + strings.ReplaceAll(arg, `"`, `\"`) + `"`
	}
	if !strings.ContainsAny(arg, " \t\n\r'\"\\$`()&|;<>?*[]{}~#!") {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// MatchesHookCommand reports whether existingCmd invokes any of the given hook
// subcommands (e.g. "hook codex", "hook grok-build") as a standalone command suffix
// or token sequence, regardless of quoting or platform binary extension (.exe).
func MatchesHookCommand(existingCmd string, subcommands ...string) bool {
	cmd := strings.TrimSpace(existingCmd)
	if cmd == "" {
		return false
	}
	for _, sub := range subcommands {
		sub = strings.TrimSpace(sub)
		if sub == "" {
			continue
		}
		if cmd == sub ||
			strings.HasSuffix(cmd, " "+sub) ||
			strings.HasPrefix(cmd, sub+" ") ||
			strings.Contains(cmd, " "+sub+" ") {
			return true
		}
	}
	return false
}

func looksLikeWindowsPath(p string) bool {
	if len(p) >= 3 && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return true
	}
	if strings.HasPrefix(p, `\\`) {
		return true
	}
	return false
}
