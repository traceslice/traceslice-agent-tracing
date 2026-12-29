package collector

import (
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	collectortracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecode"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/codex"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/opencode"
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

func TestIncrementalSyncPreservesCodexTurnNumbersAndDedup(t *testing.T) {
	var mu sync.Mutex
	var exportedRoots []*tracepb.Span

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Errorf("gzip reader: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer gz.Close()
		raw, err := io.ReadAll(gz)
		if err != nil {
			t.Errorf("read gzip: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req collectortracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(raw, &req); err != nil {
			t.Errorf("unmarshal otlp: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					if len(sp.ParentSpanId) == 0 {
						exportedRoots = append(exportedRoots, sp)
					}
				}
			}
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	base := time.Now().UTC().Add(-2 * time.Minute)
	ts := func(offset time.Duration) string {
		return base.Add(offset).Format(time.RFC3339Nano)
	}

	turn1 := strings.Join([]string{
		`{"timestamp":"` + ts(0) + `","type":"session_meta","payload":{"id":"sess-inc","cwd":"/tmp/demo","cli_version":"0.150.0"}}`,
		`{"timestamp":"` + ts(time.Second) + `","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"timestamp":"` + ts(2*time.Second) + `","type":"event_msg","payload":{"type":"user_message","message":"first"}}`,
		`{"timestamp":"` + ts(3*time.Second) + `","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a1"}]}}`,
		`{"timestamp":"` + ts(4*time.Second) + `","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}`,
	}, "\n") + "\n"

	tmp := t.TempDir()
	rolloutPath := filepath.Join(tmp, "rollout-inc.jsonl")
	if err := os.WriteFile(rolloutPath, []byte(turn1), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Endpoint = srv.URL
	cfg.APIKey = "ts_write_test"

	store := state.OpenDir(filepath.Join(tmp, "state"))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	s1, err := syncFileWithStore(context.Background(), codex.New(), cfg, store, rolloutPath, false, agent.ParseOptions{IncludeUnfinalized: false}, logger)
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if s1.Exported != 1 || s1.DedupedTurns != 0 {
		t.Fatalf("unexpected first sync summary: %+v", s1)
	}

	// Append aborted turn-2 and normal turn-3 (incremental / resumed session).
	more := strings.Join([]string{
		`{"timestamp":"` + ts(10*time.Second) + `","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"timestamp":"` + ts(11*time.Second) + `","type":"event_msg","payload":{"type":"user_message","message":"cancelled"}}`,
		`{"timestamp":"` + ts(12*time.Second) + `","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-2"}}`,
		`{"timestamp":"` + ts(20*time.Second) + `","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-3"}}`,
		`{"timestamp":"` + ts(21*time.Second) + `","type":"event_msg","payload":{"type":"user_message","message":"third"}}`,
		`{"timestamp":"` + ts(22*time.Second) + `","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a3"}]}}`,
		`{"timestamp":"` + ts(23*time.Second) + `","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-3"}}`,
	}, "\n") + "\n"
	f, err := os.OpenFile(rolloutPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(more); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	s2, err := syncFileWithStore(context.Background(), codex.New(), cfg, store, rolloutPath, false, agent.ParseOptions{IncludeUnfinalized: false}, logger)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if s2.TotalTurns != 3 || s2.DedupedTurns != 1 || s2.NewTurns != 2 || s2.Exported != 2 {
		t.Fatalf("unexpected second sync summary: %+v", s2)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(exportedRoots) != 3 {
		t.Fatalf("expected 3 exported root spans total, got %d", len(exportedRoots))
	}
	wantNames := []string{"codex.turn #1", "codex.turn #2", "codex.turn #3"}
	wantNums := []string{"1", "2", "3"}
	for i, sp := range exportedRoots {
		if sp.Name != wantNames[i] {
			t.Fatalf("root[%d] name = %q, want %q", i, sp.Name, wantNames[i])
		}
		var gotNum string
		for _, kv := range sp.Attributes {
			if kv.Key == "traceslice.metadata.codex.turn_number" {
				gotNum = kv.Value.GetStringValue()
			}
		}
		if gotNum != wantNums[i] {
			t.Fatalf("root[%d] traceslice.metadata.codex.turn_number = %q, want %q", i, gotNum, wantNums[i])
		}
	}
}

func TestRunHookSyncWithRetryWaitsForClaudeTranscriptFlush(t *testing.T) {
	origDelays := hookFlushRetryDelays
	hookFlushRetryDelays = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 60 * time.Millisecond}
	defer func() { hookFlushRetryDelays = origDelays }()

	var mu sync.Mutex
	var spanCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer gz.Close()
		raw, err := io.ReadAll(gz)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req collectortracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(raw, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				spanCount += len(ss.Spans)
			}
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	base := time.Now().UTC().Add(-5 * time.Second)
	userLine := `{"type":"user","uuid":"u-flush","sessionId":"sess-flush","timestamp":"` + base.Format(time.RFC3339Nano) + `","message":{"role":"user","content":"hi"}}` + "\n"
	assistantLine := `{"type":"assistant","uuid":"a-flush","sessionId":"sess-flush","timestamp":"` + base.Add(2*time.Second).Format(time.RFC3339Nano) + `","message":{"id":"msg_flush","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"Hello!"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"

	tmp := t.TempDir()
	transcriptPath := filepath.Join(tmp, "sess-flush.jsonl")
	if err := os.WriteFile(transcriptPath, []byte(userLine), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate Claude Code flushing the assistant line shortly after Stop hook starts.
	go func() {
		time.Sleep(15 * time.Millisecond)
		f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		_, _ = f.WriteString(assistantLine)
		_ = f.Close()
	}()

	cfg := config.Default()
	cfg.Endpoint = srv.URL
	cfg.APIKey = "ts_write_test"
	store := state.OpenDir(filepath.Join(tmp, "state"))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	summary, err := runHookSyncWithRetry(context.Background(), claudecode.New(), cfg, store, transcriptPath, agent.ParseOptions{
		IncludeUnfinalized: false,
		Logger:             logger,
	}, logger)
	if err != nil {
		t.Fatalf("runHookSyncWithRetry: %v", err)
	}
	if summary.Exported != 1 || summary.SkippedUnfinalized != 0 {
		t.Fatalf("expected 1 exported finalized turn after retry, got %+v", summary)
	}
	mu.Lock()
	defer mu.Unlock()
	if spanCount != 2 {
		t.Fatalf("expected 2 spans (root AGENT + child LLM), got %d", spanCount)
	}
}

func TestHelperOpenCodeHookProcess(t *testing.T) {
	if os.Getenv("TRACESLICE_TEST_OPENCODE_HELPER") != "1" {
		return
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := RunHook(context.Background(), opencode.New(), os.Stdin, logger); err != nil {
		t.Fatalf("RunHook helper failed: %v", err)
	}
}

func TestOpenCodeThreeConcurrentProcessesDedup(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Slow down export slightly so all 3 independent processes overlap in flight.
		time.Sleep(150 * time.Millisecond)
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	nowMs := time.Now().UTC().Add(-5 * time.Second).UnixMilli()
	payload := `{"session_id":"ses_concurrent_3","cwd":"/repo/demo","hook_event_name":"session.execution.succeeded","messages":[` +
		`{"id":"u1","sessionID":"ses_concurrent_3","role":"user","time":{"created":` + formatInt64(nowMs) + `},"content":"hello"},` +
		`{"id":"a1","sessionID":"ses_concurrent_3","role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","finish":"stop","time":{"created":` + formatInt64(nowMs+100) + `,"completed":` + formatInt64(nowMs+500) + `},"content":"world"}` +
		`]}`

	const numProcs = 3
	cmds := make([]*exec.Cmd, numProcs)
	outputs := make([][]byte, numProcs)
	errs := make([]error, numProcs)

	var wg sync.WaitGroup
	startCh := make(chan struct{})
	for i := 0; i < numProcs; i++ {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperOpenCodeHookProcess$")
		cmd.Env = append(os.Environ(),
			"TRACESLICE_TEST_OPENCODE_HELPER=1",
			config.EnvConfigDir+"="+cfgDir,
			config.EnvEndpoint+"="+srv.URL,
			config.EnvAPIKey+"=ts_write_test",
		)
		cmd.Stdin = strings.NewReader(payload)
		cmds[i] = cmd

		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			outputs[idx], errs[idx] = cmds[idx].CombinedOutput()
		}(i)
	}

	close(startCh)
	wg.Wait()

	for i := 0; i < numProcs; i++ {
		if errs[i] != nil {
			t.Fatalf("process %d failed: %v\noutput:\n%s", i, errs[i], string(outputs[i]))
		}
	}

	if got := hits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 OTLP export across %d concurrent processes, got %d", numProcs, got)
	}

	lockPath := filepath.Join(cfgDir, "state", "opencode.lock")
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("expected opencode.lock at %s: %v", lockPath, err)
	}
}

func TestOpenCodeRunHookAndSyncFileShareLock(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv(config.EnvConfigDir, cfgDir)

	lockPath := filepath.Join(cfgDir, "state", "opencode.lock")
	unlock, err := state.LockFile(context.Background(), lockPath)
	if err != nil {
		t.Fatalf("LockFile: %v", err)
	}
	defer unlock()

	cfg := config.Default()
	cfg.Endpoint = "http://127.0.0.1:4318"
	cfg.APIKey = "ts_write_test"

	snapPath := filepath.Join(cfgDir, "snap.json")
	if err := os.WriteFile(snapPath, []byte(`{"session_id":"ses_lock","messages":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := SyncFile(ctx, opencode.New(), cfg, snapPath, false, nil); err == nil {
		t.Fatalf("expected SyncFile to block on shared opencode.lock while held")
	}

	unlock()

	summary, err := SyncFile(context.Background(), opencode.New(), cfg, snapPath, false, nil)
	if err != nil {
		t.Fatalf("expected SyncFile to succeed after opencode.lock released: %v", err)
	}
	if summary.TotalTurns != 0 {
		t.Fatalf("expected 0 turns, got %+v", summary)
	}
}

func formatInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
