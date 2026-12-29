package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ManagedBridgeMarker returns the identifying comment line embedded in managed
// host-agent bridge scripts (e.g. Pi extensions and OpenCode plugins).
func ManagedBridgeMarker(agentName string) string {
	return "// traceslice-managed-bridge: " + agentName
}

// FormatJSStringLiteral encodes s as a safe JavaScript/TypeScript string literal
// using JSON string escaping, handling Windows backslashes, spaces, quotes, and Unicode.
func FormatJSStringLiteral(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

// WriteManagedBridgeFile atomically writes a managed bridge script to path, creating parent directories.
func WriteManagedBridgeFile(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create bridge dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".traceslice-bridge-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp bridge file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write bridge file: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod bridge file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close bridge file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("install bridge file %s: %w", path, err)
	}
	return nil
}

// RemoveManagedBridgeFile deletes path only if it contains marker, leaving user-authored files untouched.
func RemoveManagedBridgeFile(path, marker string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read bridge file %s: %w", path, err)
	}
	if !strings.Contains(string(data), marker) {
		return fmt.Errorf("refusing to remove %s: file is not managed by traceslice", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove bridge file %s: %w", path, err)
	}
	return nil
}

// CheckManagedBridgeFile checks whether path exists and contains marker.
func CheckManagedBridgeFile(path, marker string) (bool, string) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, "bridge file not installed"
	}
	if err != nil {
		return false, err.Error()
	}
	if !strings.Contains(string(data), marker) {
		return false, "bridge file exists but is not managed by traceslice"
	}
	return true, "managed bridge installed"
}
