package otlp

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	collectortracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

func TestExporterSendsGzipProtobufWithBearer(t *testing.T) {
	var gotAuth, gotEncoding, gotContentType, gotPath string
	var gotReq collectortracepb.ExportTraceServiceRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotEncoding = r.Header.Get("Content-Encoding")
		gotContentType = r.Header.Get("Content-Type")
		gotPath = r.URL.Path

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
		if err := proto.Unmarshal(raw, &gotReq); err != nil {
			t.Errorf("unmarshal proto: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Endpoint = srv.URL
	cfg.APIKey = "ts_write_secret"
	cfg.Environment = "dev"
	cfg.UserID = "u1"
	cfg.Tags = []string{"team:core"}

	exp, err := NewExporter(cfg)
	if err != nil {
		t.Fatalf("NewExporter: %v", err)
	}
	now := time.Now().UTC()
	exp.now = func() time.Time { return now }

	turns := []ir.Turn{
		{
			AgentName:    "codex",
			AgentVersion: "0.42.0",
			SessionID:    "sess-1",
			TurnID:       "turn-1",
			StartTime:    now.Add(-10 * time.Second),
			EndTime:      now.Add(-2 * time.Second),
			UserInput:    "fix the build",
			FinalOutput:  "build fixed",
			LLMCalls: []ir.LLMCall{{
				ID:       "resp-1",
				Provider: "openai",
				Model:    "gpt-5.4",
				Usage:    ir.TokenUsage{Input: 1200, Output: 300, Total: 1500, CacheRead: 400},
			}},
			ToolCalls: []ir.ToolCall{{
				CallID:    "call_1",
				Name:      "exec_command",
				Arguments: `{"cmd":"go test ./..."}`,
				Result:    "ok",
			}},
		},
		{
			// Older than 24h -> must be skipped
			AgentName: "codex",
			SessionID: "sess-old",
			TurnID:    "turn-old",
			StartTime: now.Add(-48 * time.Hour),
			EndTime:   now.Add(-48*time.Hour + time.Minute),
			UserInput: "ancient",
		},
	}

	res, err := exp.Export(context.Background(), turns)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if res.Exported != 1 || res.Skipped != 1 {
		t.Fatalf("expected Exported=1 Skipped=1, got %+v", res)
	}
	if gotPath != "/v1/traces" {
		t.Fatalf("path = %q, want /v1/traces", gotPath)
	}
	if gotAuth != "Bearer ts_write_secret" {
		t.Fatalf("auth = %q", gotAuth)
	}
	if gotEncoding != "gzip" || gotContentType != "application/x-protobuf" {
		t.Fatalf("headers encoding=%q content-type=%q", gotEncoding, gotContentType)
	}
	if len(gotReq.ResourceSpans) != 1 {
		t.Fatalf("expected 1 ResourceSpans, got %d", len(gotReq.ResourceSpans))
	}
	spans := gotReq.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 3 {
		t.Fatalf("expected 3 spans (1 root + 1 llm + 1 tool), got %d", len(spans))
	}
	if len(spans[0].ParentSpanId) != 0 {
		t.Fatalf("expected root span to have empty parent_span_id")
	}
	if string(spans[1].ParentSpanId) != string(spans[0].SpanId) {
		t.Fatalf("expected llm span parent to equal root span id")
	}
	if string(spans[2].ParentSpanId) != string(spans[0].SpanId) {
		t.Fatalf("expected tool span parent to equal root span id")
	}
}

func TestRedactSecrets(t *testing.T) {
	in := "Authorization: Bearer abcdefghijklmnopqrstuvwx and sk-proj-1234567890abcdefghijklmno and ts_write_1234567890abcdef"
	got := redactSecrets(in)
	for _, secret := range []string{"abcdefghijklmnopqrstuvwx", "sk-proj-1234567890abcdefghijklmno", "ts_write_1234567890abcdef"} {
		if got == in || containsStr(got, secret) {
			t.Fatalf("secret %q was not redacted: %s", secret, got)
		}
	}
}

func containsStr(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || indexStr(s, sub) >= 0)
}

func indexStr(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
