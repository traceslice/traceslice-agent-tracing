package otlp

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	collectortracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
	"github.com/traceslice/traceslice-agent-tracing/internal/version"
)

const (
	// MaxPastWriteDelay matches TraceSlice's traces table max_past_write_delay_sec (24h).
	// We leave a small safety margin (23h50m) so borderline spans are not rejected.
	MaxPastWriteDelay   = 23*time.Hour + 50*time.Minute
	MaxFutureWriteDelay = 4 * time.Minute

	scopeName = "github.com/traceslice/traceslice-agent-tracing"
)

// Exporter converts IR turns to OTLP protobuf traces and sends them over HTTP with gzip + Bearer auth.
type Exporter struct {
	endpoint     string
	apiKey       string
	environment  string
	userID       string
	tags         []string
	maxAttrBytes int
	client       *http.Client
	now          func() time.Time
}

// ExportResult reports how many turns were sent vs skipped (e.g., outside 24h window).
type ExportResult struct {
	Exported int
	Skipped  int
}

// NewExporter creates an OTLP/HTTP exporter from the merged Config.
func NewExporter(cfg config.Config) (*Exporter, error) {
	ep, err := cfg.TraceEndpoint()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, fmt.Errorf("api key is empty")
	}
	maxBytes := cfg.MaxAttrBytes
	if maxBytes <= 0 {
		maxBytes = config.DefaultMaxAttrBytes
	}
	return &Exporter{
		endpoint:     ep,
		apiKey:       strings.TrimSpace(cfg.APIKey),
		environment:  strings.TrimSpace(cfg.Environment),
		userID:       strings.TrimSpace(cfg.UserID),
		tags:         append([]string(nil), cfg.Tags...),
		maxAttrBytes: maxBytes,
		client:       &http.Client{Timeout: cfg.Timeout()},
		now:          time.Now,
	}, nil
}

// Export converts turns into an OTLP ExportTraceServiceRequest and posts it to TraceSlice.
func (e *Exporter) Export(ctx context.Context, turns []ir.Turn) (ExportResult, error) {
	var res ExportResult
	if len(turns) == 0 {
		return res, nil
	}

	req, exported, skipped := e.BuildRequest(turns)
	res.Exported = exported
	res.Skipped = skipped
	if exported == 0 {
		return res, nil
	}

	if err := e.send(ctx, req); err != nil {
		return ExportResult{}, err
	}
	return res, nil
}

// Ping verifies endpoint reachability and Bearer API key validity by sending an empty OTLP trace batch.
func (e *Exporter) Ping(ctx context.Context) error {
	return e.send(ctx, &collectortracepb.ExportTraceServiceRequest{})
}

// BuildRequest translates IR turns into an OTLP protobuf request, filtering out turns outside
// TraceSlice's write time window.
func (e *Exporter) BuildRequest(turns []ir.Turn) (*collectortracepb.ExportTraceServiceRequest, int, int) {
	now := e.now()
	minStart := now.Add(-MaxPastWriteDelay)
	maxStart := now.Add(MaxFutureWriteDelay)

	byService := map[string]*tracepb.ResourceSpans{}
	var order []string
	var exported, skipped int

	for _, turn := range turns {
		start := turn.StartTime
		if start.IsZero() {
			start = now
		}
		if start.Before(minStart) || start.After(maxStart) {
			skipped++
			continue
		}

		svc := turn.AgentName
		if svc == "" {
			svc = "unknown-agent"
		}
		rs, ok := byService[svc]
		if !ok {
			rs = &tracepb.ResourceSpans{
				Resource: e.buildResource(svc, turn.AgentVersion),
				ScopeSpans: []*tracepb.ScopeSpans{{
					Scope: &commonpb.InstrumentationScope{
						Name:    scopeName,
						Version: version.Short(),
					},
				}},
			}
			byService[svc] = rs
			order = append(order, svc)
		}
		spans := e.buildTurnSpans(turn, start)
		rs.ScopeSpans[0].Spans = append(rs.ScopeSpans[0].Spans, spans...)
		exported++
	}

	req := &collectortracepb.ExportTraceServiceRequest{
		ResourceSpans: make([]*tracepb.ResourceSpans, 0, len(order)),
	}
	for _, svc := range order {
		req.ResourceSpans = append(req.ResourceSpans, byService[svc])
	}
	return req, exported, skipped
}

func (e *Exporter) buildResource(serviceName, serviceVersion string) *resourcepb.Resource {
	attrs := []*commonpb.KeyValue{
		kvStr("service.name", serviceName),
	}
	if serviceVersion != "" {
		attrs = append(attrs, kvStr("service.version", serviceVersion))
	}
	if e.environment != "" {
		attrs = append(attrs, kvStr("deployment.environment.name", e.environment))
	}
	return &resourcepb.Resource{Attributes: attrs}
}

func (e *Exporter) buildTurnSpans(turn ir.Turn, start time.Time) []*tracepb.Span {
	end := turn.EndTime
	if end.IsZero() || end.Before(start) {
		end = start
	}

	traceID := deterministicTraceID(turn.AgentName, turn.SessionID, turn.TurnID)
	rootSpanID := deterministicSpanID(traceID, "root")

	rootName := turn.Name
	if rootName == "" {
		rootName = turn.AgentName + ".turn"
	}

	rootAttrs := []*commonpb.KeyValue{
		kvStr("gen_ai.operation.name", "invoke_agent"),
		kvStr("gen_ai.agent.name", turn.AgentName),
	}
	if turn.AgentVersion != "" {
		rootAttrs = append(rootAttrs, kvStr("gen_ai.agent.version", turn.AgentVersion))
	}
	if turn.SessionID != "" {
		rootAttrs = append(rootAttrs, kvStr("gen_ai.conversation.id", turn.SessionID))
	}
	if e.userID != "" {
		rootAttrs = append(rootAttrs, kvStr("traceslice.user.id", e.userID))
	}
	tags := e.mergedTags(turn)
	if len(tags) > 0 {
		rootAttrs = append(rootAttrs, kvStrArray("traceslice.tags", tags))
	}
	if turn.SystemPrompt != "" {
		val, truncated := truncateUTF8(redactSecrets(turn.SystemPrompt), e.maxAttrBytes)
		rootAttrs = append(rootAttrs, kvStr("gen_ai.system_instructions", val))
		if truncated {
			rootAttrs = append(rootAttrs, kvBool("traceslice.metadata.system_truncated", true))
		}
	}
	if turn.UserInput != "" {
		inJSON, truncated := marshalMessages([]ir.Message{{Role: "user", Content: redactSecrets(turn.UserInput)}}, e.maxAttrBytes)
		rootAttrs = append(rootAttrs, kvStr("gen_ai.input.messages", inJSON))
		if truncated {
			rootAttrs = append(rootAttrs, kvBool("traceslice.metadata.input_truncated", true))
		}
	}
	if turn.FinalOutput != "" {
		outJSON, truncated := marshalMessages([]ir.Message{{Role: "assistant", Content: redactSecrets(turn.FinalOutput)}}, e.maxAttrBytes)
		rootAttrs = append(rootAttrs, kvStr("gen_ai.output.messages", outJSON))
		if truncated {
			rootAttrs = append(rootAttrs, kvBool("traceslice.metadata.output_truncated", true))
		}
	}
	if turn.Aborted {
		rootAttrs = append(rootAttrs, kvBool("traceslice.metadata.aborted", true))
	}
	if turn.CWD != "" {
		rootAttrs = append(rootAttrs, kvStr("traceslice.metadata.cwd", turn.CWD))
	}
	if turn.GitBranch != "" {
		rootAttrs = append(rootAttrs, kvStr("traceslice.metadata.git_branch", turn.GitBranch))
	}
	for k, v := range turn.Metadata {
		if k != "" && v != "" {
			rootAttrs = append(rootAttrs, kvStr("traceslice.metadata."+k, redactSecrets(v)))
		}
	}

	rootStatus := &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK}
	if turn.Aborted {
		rootStatus.Message = turn.StatusMessage
		if rootStatus.Message == "" {
			rootStatus.Message = "Turn interrupted by user"
		}
	}

	spans := make([]*tracepb.Span, 0, 1+len(turn.LLMCalls)+len(turn.ToolCalls))
	spans = append(spans, &tracepb.Span{
		TraceId:           traceID,
		SpanId:            rootSpanID,
		Name:              rootName,
		Kind:              tracepb.Span_SPAN_KIND_INTERNAL,
		StartTimeUnixNano: uint64(start.UnixNano()),
		EndTimeUnixNano:   uint64(end.UnixNano()),
		Attributes:        rootAttrs,
		Status:            rootStatus,
	})

	for i, call := range turn.LLMCalls {
		spans = append(spans, e.buildLLMSpan(traceID, rootSpanID, turn, call, i, start, end))
	}
	for i, tc := range turn.ToolCalls {
		spans = append(spans, e.buildToolSpan(traceID, rootSpanID, turn, tc, i, start, end))
	}

	return spans
}

func (e *Exporter) buildLLMSpan(
	traceID, parentSpanID []byte,
	turn ir.Turn,
	call ir.LLMCall,
	idx int,
	fallbackStart, fallbackEnd time.Time,
) *tracepb.Span {
	st := call.StartTime
	if st.IsZero() {
		st = fallbackStart
	}
	en := call.EndTime
	if en.IsZero() || en.Before(st) {
		if !fallbackEnd.Before(st) {
			en = fallbackEnd
		} else {
			en = st
		}
	}

	spanName := "chat"
	if call.Model != "" {
		spanName = "chat " + call.Model
	}

	attrs := []*commonpb.KeyValue{
		kvStr("gen_ai.operation.name", "chat"),
	}
	if turn.SessionID != "" {
		attrs = append(attrs, kvStr("gen_ai.conversation.id", turn.SessionID))
	}
	if e.userID != "" {
		attrs = append(attrs, kvStr("traceslice.user.id", e.userID))
	}
	if call.Provider != "" {
		attrs = append(attrs, kvStr("gen_ai.provider.name", call.Provider))
	}
	if call.Model != "" {
		attrs = append(attrs, kvStr("gen_ai.request.model", call.Model))
	}
	if call.ResponseModel != "" {
		attrs = append(attrs, kvStr("gen_ai.response.model", call.ResponseModel))
	}
	if call.FinishReason != "" {
		attrs = append(attrs, kvStrArray("gen_ai.response.finish_reasons", []string{call.FinishReason}))
	}
	if turn.ReasoningEffort != "" {
		attrs = append(attrs, kvStr("gen_ai.request.reasoning_effort", turn.ReasoningEffort))
	}
	toolDefs := call.ToolDefinitions
	if toolDefs == nil {
		toolDefs = turn.ToolDefinitions
	}
	if len(toolDefs) > 0 {
		if defsJSON, err := json.Marshal(toolDefs); err == nil && len(defsJSON) <= e.maxAttrBytes {
			attrs = append(attrs, kvStr("gen_ai.tool.definitions", string(defsJSON)))
		}
	}
	if call.TimingEstimated {
		attrs = append(attrs, kvBool("traceslice.metadata.timing_estimated", true))
	}
	for k, v := range call.Metadata {
		if k != "" && v != "" {
			attrs = append(attrs, kvStr("traceslice.metadata."+k, redactSecrets(v)))
		}
	}
	if len(call.Input) > 0 {
		inJSON, truncated := marshalMessages(redactMessages(call.Input), e.maxAttrBytes)
		attrs = append(attrs, kvStr("gen_ai.input.messages", inJSON))
		if truncated {
			attrs = append(attrs, kvBool("traceslice.metadata.input_truncated", true))
		}
	}
	if len(call.Output) > 0 {
		outJSON, truncated := marshalMessages(redactMessages(call.Output), e.maxAttrBytes)
		attrs = append(attrs, kvStr("gen_ai.output.messages", outJSON))
		if truncated {
			attrs = append(attrs, kvBool("traceslice.metadata.output_truncated", true))
		}
	}
	if call.Usage.Input > 0 {
		attrs = append(attrs, kvInt("gen_ai.usage.input_tokens", call.Usage.Input))
	}
	if call.Usage.Output > 0 {
		attrs = append(attrs, kvInt("gen_ai.usage.output_tokens", call.Usage.Output))
	}
	if call.Usage.Total > 0 {
		attrs = append(attrs, kvInt("gen_ai.usage.total_tokens", call.Usage.Total))
	}
	if call.Usage.CacheRead > 0 {
		attrs = append(attrs, kvInt("gen_ai.usage.cache_read.input_tokens", call.Usage.CacheRead))
	}
	if call.Usage.CacheWrite > 0 {
		attrs = append(attrs, kvInt("gen_ai.usage.cache_write.input_tokens", call.Usage.CacheWrite))
	}
	if call.Usage.Reasoning > 0 {
		attrs = append(attrs, kvInt("gen_ai.usage.reasoning.output_tokens", call.Usage.Reasoning))
	}

	key := fmt.Sprintf("llm:%d:%s", idx, call.ID)
	return &tracepb.Span{
		TraceId:           traceID,
		SpanId:            deterministicSpanID(traceID, key),
		ParentSpanId:      parentSpanID,
		Name:              spanName,
		Kind:              tracepb.Span_SPAN_KIND_CLIENT,
		StartTimeUnixNano: uint64(st.UnixNano()),
		EndTimeUnixNano:   uint64(en.UnixNano()),
		Attributes:        attrs,
		Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK},
	}
}

func (e *Exporter) buildToolSpan(
	traceID, parentSpanID []byte,
	turn ir.Turn,
	tc ir.ToolCall,
	idx int,
	fallbackStart, fallbackEnd time.Time,
) *tracepb.Span {
	st := tc.StartTime
	if st.IsZero() {
		st = fallbackStart
	}
	en := tc.EndTime
	if en.IsZero() || en.Before(st) {
		if !fallbackEnd.Before(st) {
			en = fallbackEnd
		} else {
			en = st
		}
	}

	name := tc.Name
	if name == "" {
		name = "tool"
	}

	attrs := []*commonpb.KeyValue{
		kvStr("gen_ai.operation.name", "execute_tool"),
		kvStr("gen_ai.tool.name", name),
	}
	if turn.SessionID != "" {
		attrs = append(attrs, kvStr("gen_ai.conversation.id", turn.SessionID))
	}
	if e.userID != "" {
		attrs = append(attrs, kvStr("traceslice.user.id", e.userID))
	}
	if tc.CallID != "" {
		attrs = append(attrs, kvStr("gen_ai.tool.call.id", tc.CallID))
	}
	if tc.SkillName != "" {
		attrs = append(attrs, kvStr("gen_ai.skill.name", tc.SkillName))
	}
	if tc.Arguments != "" {
		val, truncated := truncateUTF8(redactSecrets(tc.Arguments), e.maxAttrBytes)
		attrs = append(attrs, kvStr("gen_ai.tool.call.arguments", val))
		if truncated {
			attrs = append(attrs, kvBool("traceslice.metadata.input_truncated", true))
		}
	}
	if tc.Result != "" {
		val, truncated := truncateUTF8(redactSecrets(tc.Result), e.maxAttrBytes)
		attrs = append(attrs, kvStr("gen_ai.tool.call.result", val))
		if truncated {
			attrs = append(attrs, kvBool("traceslice.metadata.output_truncated", true))
		}
	}

	status := &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK}
	if tc.IsError {
		status.Code = tracepb.Status_STATUS_CODE_ERROR
		if tc.ErrorMessage != "" {
			msg, _ := truncateUTF8(redactSecrets(tc.ErrorMessage), 1024)
			status.Message = msg
		}
	}

	key := fmt.Sprintf("tool:%d:%s:%s", idx, tc.CallID, name)
	return &tracepb.Span{
		TraceId:           traceID,
		SpanId:            deterministicSpanID(traceID, key),
		ParentSpanId:      parentSpanID,
		Name:              name,
		Kind:              tracepb.Span_SPAN_KIND_INTERNAL,
		StartTimeUnixNano: uint64(st.UnixNano()),
		EndTimeUnixNano:   uint64(en.UnixNano()),
		Attributes:        attrs,
		Status:            status,
	}
}

func (e *Exporter) send(ctx context.Context, payload *collectortracepb.ExportTraceServiceRequest) error {
	raw, err := proto.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal otlp protobuf: %w", err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		return fmt.Errorf("gzip otlp payload: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("close gzip writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, &buf)
	if err != nil {
		return fmt.Errorf("create otlp http request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer "+e.apiKey)
	req.Header.Set("User-Agent", "traceslice-agent-tracing/"+version.Short())

	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("post otlp traces: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("otlp endpoint returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (e *Exporter) mergedTags(turn ir.Turn) []string {
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, t := range e.tags {
		add(t)
	}
	if turn.AgentName != "" {
		add("agent:" + turn.AgentName)
	}
	for _, sk := range turn.PromptSkills {
		if sk != "" {
			add("skill:" + sk)
		}
	}
	for _, tc := range turn.ToolCalls {
		if tc.SkillName != "" {
			add("skill:" + tc.SkillName)
		}
	}
	return out
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._\-]{16,}`),
	regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{20,})\b`),
	regexp.MustCompile(`\b(sk-proj-[A-Za-z0-9_-]{20,})\b`),
	regexp.MustCompile(`\b(sk-ant-[A-Za-z0-9_-]{20,})\b`),
	regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{20,})\b`),
	regexp.MustCompile(`\b(AKIA[0-9A-Z]{16})\b`),
	regexp.MustCompile(`\b(ts_(?:write|read)_[A-Za-z0-9_-]{12,})\b`),
	regexp.MustCompile(`(?i)((?:api[_-]?key|secret[_-]?key|access[_-]?token|password)\s*[:=]\s*["']?)[^\s"',;]{8,}`),
}

func redactSecrets(s string) string {
	if s == "" {
		return s
	}
	out := s
	for i, re := range secretPatterns {
		switch i {
		case 0, 7:
			out = re.ReplaceAllString(out, "${1}[REDACTED]")
		default:
			out = re.ReplaceAllString(out, "[REDACTED]")
		}
	}
	return out
}

func redactMessages(msgs []ir.Message) []ir.Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]ir.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m
		out[i].Content = redactSecrets(m.Content)
		out[i].Reasoning = redactSecrets(m.Reasoning)
		if len(m.ToolCalls) > 0 {
			tcs := make([]ir.MessageToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tcs[j] = tc
				tcs[j].Arguments = redactSecrets(tc.Arguments)
			}
			out[i].ToolCalls = tcs
		}
	}
	return out
}

func deterministicTraceID(agent, sessionID, turnID string) []byte {
	h := sha256.Sum256([]byte("traceslice-trace:" + agent + ":" + sessionID + ":" + turnID))
	id := make([]byte, 16)
	copy(id, h[:16])
	// Guarantee non-zero trace ID per OTel spec.
	if allZero(id) {
		id[15] = 1
	}
	return id
}

func deterministicSpanID(traceID []byte, key string) []byte {
	h := sha256.New()
	h.Write(traceID)
	h.Write([]byte(":" + key))
	sum := h.Sum(nil)
	id := make([]byte, 8)
	copy(id, sum[:8])
	if allZero(id) {
		id[7] = 1
	}
	return id
}

func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func marshalMessages(msgs []ir.Message, maxBytes int) (string, bool) {
	b, err := json.Marshal(msgs)
	if err != nil {
		return "[]", false
	}
	if len(b) <= maxBytes {
		return string(b), false
	}
	// Shrink message contents evenly so the serialized JSON stays valid and within maxBytes.
	perMsg := maxBytes / max(len(msgs), 1)
	if perMsg < 128 {
		perMsg = 128
	}
	shrunk := make([]ir.Message, len(msgs))
	for i, m := range msgs {
		shrunk[i] = m
		if len(m.Content) > perMsg {
			shrunk[i].Content, _ = truncateUTF8(m.Content, perMsg)
		}
		if len(m.Reasoning) > perMsg/2 {
			shrunk[i].Reasoning, _ = truncateUTF8(m.Reasoning, perMsg/2)
		}
		if len(m.ToolCalls) > 0 {
			argLimit := perMsg / max(len(m.ToolCalls), 1)
			if argLimit < 128 {
				argLimit = 128
			}
			tcs := make([]ir.MessageToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tcs[j] = tc
				if len(tc.Arguments) > argLimit {
					tcs[j].Arguments, _ = truncateUTF8(tc.Arguments, argLimit)
				}
			}
			shrunk[i].ToolCalls = tcs
		}
	}
	b2, err := json.Marshal(shrunk)
	if err != nil {
		return "[]", true
	}
	return string(b2), true
}

func truncateUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	const suffix = "...[truncated]"
	limit := maxBytes - len(suffix)
	if limit <= 0 {
		return suffix, true
	}
	b := []byte(s[:limit])
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b) + suffix, true
}

func kvStr(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{
		Key:   k,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}},
	}
}

func kvInt(k string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{
		Key:   k,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}},
	}
}

func kvBool(k string, v bool) *commonpb.KeyValue {
	return &commonpb.KeyValue{
		Key:   k,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: v}},
	}
}

func kvStrArray(k string, vals []string) *commonpb.KeyValue {
	arr := make([]*commonpb.AnyValue, 0, len(vals))
	for _, v := range vals {
		arr = append(arr, &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}})
	}
	return &commonpb.KeyValue{
		Key:   k,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: arr}}},
	}
}
