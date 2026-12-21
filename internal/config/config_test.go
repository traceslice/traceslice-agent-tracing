package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeTraceEndpoint(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"http://127.0.0.1:4318", "http://127.0.0.1:4318/v1/traces", false},
		{"http://127.0.0.1:4318/", "http://127.0.0.1:4318/v1/traces", false},
		{"https://ingest.traceslice.ai/v1/traces", "https://ingest.traceslice.ai/v1/traces", false},
		{"https://ingest.traceslice.ai/otlp", "https://ingest.traceslice.ai/otlp/v1/traces", false},
		{"", "", true},
		{"ftp://example.com", "", true},
		{"not-a-url", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeTraceEndpoint(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("NormalizeTraceEndpoint(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Fatalf("NormalizeTraceEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSaveLoadAndOverrides(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(EnvConfigDir, filepath.Join(tmp, "cfg"))
	t.Setenv(EnvEndpoint, "")
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvDisabled, "")

	orig := Default()
	orig.Endpoint = "http://127.0.0.1:4318"
	orig.APIKey = "ts_write_1234567890"
	orig.Environment = "dev"
	orig.Agents["codex"] = AgentConfig{Enabled: true, Scope: "global"}

	if err := Save(orig); err != nil {
		t.Fatalf("Save: %v", err)
	}

	projDir := filepath.Join(tmp, "repo", "sub")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "repo", ProjectConfigFileName), []byte(`{"environment":"staging","tags":["team:a"]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(projDir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Endpoint != orig.Endpoint || loaded.APIKey != orig.APIKey {
		t.Fatalf("unexpected credentials: %+v", loaded)
	}
	if loaded.Environment != "staging" {
		t.Fatalf("expected project override environment=staging, got %q", loaded.Environment)
	}
	if len(loaded.Tags) != 1 || loaded.Tags[0] != "team:a" {
		t.Fatalf("unexpected tags: %+v", loaded.Tags)
	}

	t.Setenv(EnvDisabled, "1")
	disabled, err := Load(projDir)
	if err != nil {
		t.Fatalf("Load with disabled env: %v", err)
	}
	if disabled.Enabled {
		t.Fatalf("expected Enabled=false when TRACESLICE_DISABLED=1")
	}
}
