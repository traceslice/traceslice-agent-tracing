package otlp

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	collectortracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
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

func spanStringAttr(span *tracepb.Span, key string) (string, bool) {
	for _, kv := range span.Attributes {
		if kv.Key == key {
			return kv.Value.GetStringValue(), true
		}
	}
	return "", false
}

func TestExporterToolDefinitionsPerLLMSpanAndSizeLimit(t *testing.T) {
	now := time.Now().UTC()
	cfg := config.Default()
	cfg.Endpoint = "http://localhost:4318"
	cfg.APIKey = "ts_write_test"

	exp, err := NewExporter(cfg)
	if err != nil {
		t.Fatalf("NewExporter: %v", err)
	}
	exp.now = func() time.Time { return now }

	turnPerCall := ir.Turn{
		AgentName: "codex",
		SessionID: "sess-defs",
		TurnID:    "turn-1",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(-1 * time.Second),
		ToolDefinitions: []ir.ToolDefinition{
			{Name: "functions.exec"},
			{Name: "mcp.github.create_issue"},
		},
		LLMCalls: []ir.LLMCall{
			{
				ID:              "resp-0",
				Model:           "gpt-5.4",
				ToolDefinitions: []ir.ToolDefinition{}, // explicitly empty at call time
			},
			{
				ID:    "resp-1",
				Model: "gpt-5.4",
				ToolDefinitions: []ir.ToolDefinition{
					{Name: "functions.exec", Description: "Run shell"},
				},
			},
			{
				ID:    "resp-2",
				Model: "gpt-5.4",
				ToolDefinitions: []ir.ToolDefinition{
					{Name: "functions.exec", Description: "Run shell"},
					{Name: "mcp.github.create_issue", Description: "Create issue"},
				},
			},
		},
	}

	turnFallback := ir.Turn{
		AgentName: "other-agent",
		SessionID: "sess-fallback",
		TurnID:    "turn-2",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(-1 * time.Second),
		ToolDefinitions: []ir.ToolDefinition{
			{Name: "read_file"},
		},
		LLMCalls: []ir.LLMCall{
			{ID: "call-0", Model: "model-a"},
			{ID: "call-1", Model: "model-a"},
		},
	}

	req, exported, skipped := exp.BuildRequest([]ir.Turn{turnPerCall, turnFallback})
	if exported != 2 || skipped != 0 {
		t.Fatalf("exported=%d skipped=%d, want 2, 0", exported, skipped)
	}

	// Verify codex per-call tool definitions (spans[0] is root, spans[1..3] are LLM spans)
	codexSpans := req.ResourceSpans[0].ScopeSpans[0].Spans
	if len(codexSpans) != 4 {
		t.Fatalf("expected 4 codex spans, got %d", len(codexSpans))
	}
	if v, ok := spanStringAttr(codexSpans[1], "gen_ai.tool.definitions"); ok {
		t.Fatalf("expected llm[0] with empty ToolDefinitions to omit gen_ai.tool.definitions, got %s", v)
	}
	checkDefs := func(label string, span *tracepb.Span, want ...string) {
		t.Helper()
		raw, ok := spanStringAttr(span, "gen_ai.tool.definitions")
		if !ok {
			t.Fatalf("%s: missing gen_ai.tool.definitions", label)
		}
		var defs []ir.ToolDefinition
		if err := json.Unmarshal([]byte(raw), &defs); err != nil {
			t.Fatalf("%s: invalid json %q: %v", label, raw, err)
		}
		if len(defs) != len(want) {
			t.Fatalf("%s: got %d defs (%v), want %d (%v)", label, len(defs), defs, len(want), want)
		}
		for i, w := range want {
			if defs[i].Name != w {
				t.Fatalf("%s[%d]: got %q, want %q", label, i, defs[i].Name, w)
			}
		}
	}
	checkDefs("codex.llm[1]", codexSpans[2], "functions.exec")
	checkDefs("codex.llm[2]", codexSpans[3], "functions.exec", "mcp.github.create_issue")

	// Verify fallback to turn.ToolDefinitions on ALL LLM spans when call.ToolDefinitions is nil
	otherSpans := req.ResourceSpans[1].ScopeSpans[0].Spans
	if len(otherSpans) != 3 {
		t.Fatalf("expected 3 other-agent spans, got %d", len(otherSpans))
	}
	checkDefs("other.llm[0]", otherSpans[1], "read_file")
	checkDefs("other.llm[1]", otherSpans[2], "read_file")

	// Verify MaxAttrBytes limit is preserved
	cfgSmall := cfg
	cfgSmall.MaxAttrBytes = 40
	expSmall, err := NewExporter(cfgSmall)
	if err != nil {
		t.Fatalf("NewExporter(small): %v", err)
	}
	expSmall.now = func() time.Time { return now }
	reqSmall, _, _ := expSmall.BuildRequest([]ir.Turn{turnPerCall})
	smallSpans := reqSmall.ResourceSpans[0].ScopeSpans[0].Spans
	for i := 1; i < len(smallSpans); i++ {
		if v, ok := spanStringAttr(smallSpans[i], "gen_ai.tool.definitions"); ok {
			t.Fatalf("expected llm[%d] gen_ai.tool.definitions to be omitted when exceeding MaxAttrBytes, got %s", i-1, v)
		}
	}
}
