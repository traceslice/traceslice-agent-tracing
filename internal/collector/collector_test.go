package collector

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/codex"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/state"
)

func TestSyncFileDeduplicatesAcrossRuns(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	now := time.Now().UTC().Add(-10 * time.Second).Format(time.RFC3339)
	rollout := strings.Join([]string{
		`{"timestamp":"` + now + `","type":"session_meta","payload":{"id":"sess-1","cwd":"/tmp/demo","cli_version":"0.42.0"}}`,
		`{"timestamp":"` + now + `","type":"turn_context","payload":{"turn_id":"turn-1","model":"gpt-5.4"}}`,
		`{"timestamp":"` + now + `","type":"event_msg","payload":{"type":"user_message","message":"hello"}}`,
		`{"timestamp":"` + now + `","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}}`,
	}, "\n")

	tmp := t.TempDir()
	rolloutPath := filepath.Join(tmp, "rollout.jsonl")
	if err := os.WriteFile(rolloutPath, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Endpoint = srv.URL
	cfg.APIKey = "ts_write_test"

	store := state.OpenDir(filepath.Join(tmp, "state"))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	s1, err := syncFileWithStore(context.Background(), codex.New(), cfg, store, rolloutPath, false, agent.ParseOptions{IncludeUnfinalized: true}, logger)
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if s1.Exported != 1 || hits.Load() != 1 {
		t.Fatalf("expected 1 exported turn and 1 HTTP hit, got %+v hits=%d", s1, hits.Load())
	}

	// Second run on same file must deduplicate and send 0 requests.
	s2, err := syncFileWithStore(context.Background(), codex.New(), cfg, store, rolloutPath, false, agent.ParseOptions{IncludeUnfinalized: true}, logger)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if s2.NewTurns != 0 || s2.Exported != 0 || s2.DedupedTurns != 1 || hits.Load() != 1 {
		t.Fatalf("expected 0 new turns and 1 deduped on second run, got %+v hits=%d", s2, hits.Load())
	}
}
