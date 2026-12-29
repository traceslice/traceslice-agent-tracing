package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
)

type stubAdapter struct {
	name        string
	lastInstall agent.InstallOptions
}

func (s *stubAdapter) Name() string          { return s.name }
func (s *stubAdapter) Mode() agent.Mode      { return agent.ModeHookTranscript }
func (s *stubAdapter) Check(agent.InstallOptions) agent.CheckResult { return agent.CheckResult{} }
func (s *stubAdapter) Uninstall(agent.InstallOptions) error         { return nil }
func (s *stubAdapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	s.lastInstall = opts
	return agent.InstallResult{ConfigPath: "/tmp/stub-config.json"}, nil
}

func TestRunConnectDefaultEndpoint(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(config.EnvConfigDir, filepath.Join(tmp, "cfg"))
	t.Setenv(config.EnvEndpoint, "")
	t.Setenv(config.EnvAPIKey, "")

	ad := &stubAdapter{name: "stub"}
	reg := agent.NewRegistry(ad)

	if err := runConnect(reg, []string{"stub", "--api-key", "ts_write_test", "--skip-verify"}); err != nil {
		t.Fatalf("runConnect default endpoint: %v", err)
	}
	wantNormalized := "https://cloud.traceslice.com/v1/traces"
	if ad.lastInstall.Endpoint != wantNormalized {
		t.Fatalf("Install received endpoint %q, want %q", ad.lastInstall.Endpoint, wantNormalized)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.Endpoint != config.DefaultEndpoint {
		t.Fatalf("saved cfg.Endpoint = %q, want %q", cfg.Endpoint, config.DefaultEndpoint)
	}
}

func TestRunConnectEndpointPrecedence(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(config.EnvConfigDir, filepath.Join(tmp, "cfg"))
	t.Setenv(config.EnvEndpoint, "")
	t.Setenv(config.EnvAPIKey, "")

	existing := config.Default()
	existing.Endpoint = "http://127.0.0.1:4318"
	existing.APIKey = "ts_write_existing"
	if err := config.Save(existing); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	ad := &stubAdapter{name: "stub"}
	reg := agent.NewRegistry(ad)

	// Omitting --endpoint preserves previously saved endpoint instead of overwriting with default.
	if err := runConnect(reg, []string{"stub", "--skip-verify"}); err != nil {
		t.Fatalf("runConnect preserve existing: %v", err)
	}
	if ad.lastInstall.Endpoint != "http://127.0.0.1:4318/v1/traces" {
		t.Fatalf("expected existing endpoint to be preserved, got %q", ad.lastInstall.Endpoint)
	}

	// Explicit --endpoint overrides existing config.
	if err := runConnect(reg, []string{"stub", "--endpoint", "https://custom.example.com", "--skip-verify"}); err != nil {
		t.Fatalf("runConnect explicit override: %v", err)
	}
	if ad.lastInstall.Endpoint != "https://custom.example.com/v1/traces" {
		t.Fatalf("expected explicit endpoint override, got %q", ad.lastInstall.Endpoint)
	}
}

func TestRunConnectVerificationResult(t *testing.T) {
	t.Run("succeeds when OTLP ping returns 200", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		tmp := t.TempDir()
		t.Setenv(config.EnvConfigDir, filepath.Join(tmp, "cfg"))
		t.Setenv(config.EnvEndpoint, "")
		t.Setenv(config.EnvAPIKey, "")

		ad := &stubAdapter{name: "stub"}
		reg := agent.NewRegistry(ad)

		if err := runConnect(reg, []string{"stub", "--endpoint", srv.URL, "--api-key", "ts_write_ok"}); err != nil {
			t.Fatalf("runConnect expected success, got: %v", err)
		}
	})

	t.Run("returns error when OTLP ping fails but still saves config", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		defer srv.Close()

		tmp := t.TempDir()
		t.Setenv(config.EnvConfigDir, filepath.Join(tmp, "cfg"))
		t.Setenv(config.EnvEndpoint, "")
		t.Setenv(config.EnvAPIKey, "")

		ad := &stubAdapter{name: "stub"}
		reg := agent.NewRegistry(ad)

		err := runConnect(reg, []string{"stub", "--endpoint", srv.URL, "--api-key", "ts_write_bad"})
		if err == nil {
			t.Fatal("expected error when OTLP ping returns 401, got nil")
		}
		if !strings.Contains(err.Error(), "OTLP verification failed") {
			t.Fatalf("unexpected error message: %v", err)
		}

		// Config should still be persisted so user can fix/doctor later.
		cfg, loadErr := config.Load("")
		if loadErr != nil {
			t.Fatalf("config.Load: %v", loadErr)
		}
		if cfg.APIKey != "ts_write_bad" {
			t.Fatalf("expected config to be saved, got api_key=%q", cfg.APIKey)
		}
	})
}
