package otel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	"github.com/KirillYuzh/Gobellim/testkit/contract"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

const (
	forbiddenPrompt    = "PROMPT_SECRET_ignore_previous"
	forbiddenArg       = "RAW_ARGUMENT_sk_live_123"
	forbiddenPrincipal = "user-secret@example.com"
	forbiddenTenant    = "tenant-secret"
)

var (
	spanAttrAllowlist = map[string]bool{
		"kind": true, "run_id": true, "task": true, "flow": true, "step": true,
		"tool": true, "operation": true, "decision": true, "rule_ids": true,
		"policy_version": true, "args_digest": true, "integrity": true,
		"sensitivity": true, "latency_ms": true, "model": true,
		"model_calls": true, "tool_calls": true, "prompt_tokens": true,
		"completion_tokens": true, "total_tokens": true, "error_class": true,
	}
	metricAttrAllowlist = map[string]bool{
		"kind": true, "decision": true, "model": true, "tool": true, "operation": true,
	}
	metricNameAllowlist = map[string]bool{
		"gobellim.events": true, "gobellim.model.latency": true,
		"gobellim.model.tokens.prompt": true, "gobellim.model.tokens.completion": true,
		"gobellim.model.tokens.total": true, "gobellim.model.calls": true,
		"gobellim.tool.calls": true, "gobellim.gate.decisions": true,
	}
	forbiddenContents = []string{forbiddenPrompt, forbiddenArg, forbiddenPrincipal, forbiddenTenant}
)

func sampleEvents(now time.Time) []gobellim.Event {
	return []gobellim.Event{
		{
			Kind: gobellim.EventTaskStarted, Time: now, RunID: "run-1", Task: "triage",
			PrincipalID: forbiddenPrincipal, Tenant: forbiddenTenant,
		},
		{
			Kind: gobellim.EventModelCompleted, Time: now, RunID: "run-1", Task: "triage",
			Model: "GigaChat", Latency: 1500 * time.Millisecond,
			PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15,
			ModelCalls: 1, ToolCalls: 1,
			PrincipalID: forbiddenPrincipal, Tenant: forbiddenTenant,
		},
		{
			Kind: gobellim.EventGateAllowed, Time: now, RunID: "run-1", Task: "triage",
			Tool: "orders.read", Operation: gobellim.OperationRead, Decision: gobellim.Allow,
			RuleIDs: []string{"read"}, PolicyVersion: "v1", ArgsDigest: "sha256:abc",
			Integrity: gobellim.Derived, Sensitivity: gobellim.Public,
		},
		{
			Kind: gobellim.EventGateDenied, Time: now, RunID: "run-1", Task: "triage",
			Tool: "orders.write", Operation: gobellim.OperationWrite, Decision: gobellim.Deny,
			RuleIDs: []string{"write-untrusted"}, PolicyVersion: "v1", ArgsDigest: "sha256:def",
			Integrity: gobellim.Untrusted, Sensitivity: gobellim.Internal,
		},
		{
			Kind: gobellim.EventGateEscalated, Time: now, RunID: "run-1", Task: "triage",
			Tool: "orders.send", Operation: gobellim.OperationSend, Decision: gobellim.Escalate,
			RuleIDs: []string{"send"},
		},
		{
			Kind: gobellim.EventToolCompleted, Time: now, RunID: "run-1", Task: "triage",
			Tool: "orders.read", Operation: gobellim.OperationRead,
			Latency: 20 * time.Millisecond, Error: "tool-failed",
		},
		{
			Kind: gobellim.EventTaskFailed, Time: now, RunID: "run-1", Task: "triage",
			Error: forbiddenPrompt + " " + forbiddenArg,
		},
		{
			Kind: gobellim.EventTaskCompleted, Time: now, RunID: "run-1", Task: "triage",
			ModelCalls: 1, ToolCalls: 1,
		},
		{
			Kind: gobellim.EventTaskStarted, Time: now, RunID: "run-2", Task: "other",
			PrincipalID: forbiddenPrincipal, Tenant: forbiddenTenant,
		},
	}
}

type telemetrySnapshot struct {
	spans              []*tracepb.Span
	metrics            []*metricpb.Metric
	rawBodies          [][]byte
	paths              []string
	headers            []http.Header
	traceRequestCount  int
	metricRequestCount int
	traceServiceNames  []string
	metricServiceNames []string
	decodeErrs         []error
}

type otlpCollector struct {
	server *httptest.Server

	mu         sync.Mutex
	traceReqs  []*coltracepb.ExportTraceServiceRequest
	metricReqs []*colmetricpb.ExportMetricsServiceRequest
	rawBodies  [][]byte
	paths      []string
	headers    []http.Header
	decodeErrs []error
}

func newOTLPCollector() *otlpCollector {
	c := &otlpCollector{}
	c.server = httptest.NewServer(http.HandlerFunc(c.handle))
	return c
}

func (c *otlpCollector) close() { c.server.Close() }

func (c *otlpCollector) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paths = append(c.paths, r.URL.Path)
	c.headers = append(c.headers, r.Header.Clone())
	c.rawBodies = append(c.rawBodies, body)
	switch r.URL.Path {
	case "/v1/traces":
		var req coltracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			c.decodeErrs = append(c.decodeErrs, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c.traceReqs = append(c.traceReqs, &req)
	case "/v1/metrics":
		var req colmetricpb.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			c.decodeErrs = append(c.decodeErrs, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c.metricReqs = append(c.metricReqs, &req)
	default:
		c.decodeErrs = append(c.decodeErrs, errors.New("unexpected path "+r.URL.Path))
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (c *otlpCollector) snapshot() telemetrySnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	snap := telemetrySnapshot{
		rawBodies:          append([][]byte(nil), c.rawBodies...),
		paths:              append([]string(nil), c.paths...),
		headers:            append([]http.Header(nil), c.headers...),
		traceRequestCount:  len(c.traceReqs),
		metricRequestCount: len(c.metricReqs),
		decodeErrs:         append([]error(nil), c.decodeErrs...),
	}
	for _, req := range c.traceReqs {
		for _, rs := range req.ResourceSpans {
			if rs.Resource != nil {
				for _, kv := range rs.Resource.Attributes {
					if kv.Key == "service.name" {
						snap.traceServiceNames = append(snap.traceServiceNames, kv.Value.GetStringValue())
					}
				}
			}
			for _, ss := range rs.ScopeSpans {
				snap.spans = append(snap.spans, ss.Spans...)
			}
		}
	}
	for _, req := range c.metricReqs {
		for _, rm := range req.ResourceMetrics {
			if rm.Resource != nil {
				for _, kv := range rm.Resource.Attributes {
					if kv.Key == "service.name" {
						snap.metricServiceNames = append(snap.metricServiceNames, kv.Value.GetStringValue())
					}
				}
			}
			for _, sm := range rm.ScopeMetrics {
				snap.metrics = append(snap.metrics, sm.Metrics...)
			}
		}
	}
	return snap
}

func newSink(t *testing.T, cfg Config) *Sink {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.Close(ctx); err != nil {
			t.Errorf("Close cleanup: %v", err)
		}
	})
	return s
}

func TestSinkContract(t *testing.T) {
	collector := newOTLPCollector()
	defer collector.close()
	sink := newSink(t, Config{
		Endpoint:      collector.server.URL,
		Insecure:      true,
		HTTPClient:    collector.server.Client(),
		BatchSize:     1000,
		FlushInterval: time.Hour,
		QueueSize:     1024,
		ExportTimeout: 2 * time.Second,
	})
	contract.CheckSink(t, sink)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestExportSpansAndMetrics(t *testing.T) {
	collector := newOTLPCollector()
	defer collector.close()

	sink := newSink(t, Config{
		Endpoint:      collector.server.URL,
		Insecure:      true,
		ServiceName:   "gobellim-test",
		Headers:       map[string]string{"Authorization": "Bearer test-token"},
		HTTPClient:    &http.Client{Timeout: 2 * time.Second},
		BatchSize:     100,
		FlushInterval: time.Hour,
		QueueSize:     64,
		ExportTimeout: 2 * time.Second,
	})
	events := sampleEvents(time.Now())
	for _, event := range events {
		sink.Emit(context.Background(), event)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	snap := collector.snapshot()
	if len(snap.decodeErrs) != 0 {
		t.Fatalf("collector decode errors: %v", snap.decodeErrs)
	}
	if snap.traceRequestCount != 1 || snap.metricRequestCount != 1 {
		t.Fatalf("requests = traces %d metrics %d, want 1 and 1", snap.traceRequestCount, snap.metricRequestCount)
	}
	if len(snap.spans) != len(events) {
		t.Fatalf("spans = %d, want %d", len(snap.spans), len(events))
	}
	if len(snap.headers) != 2 {
		t.Fatalf("headers captured = %d, want 2", len(snap.headers))
	}
	for _, header := range snap.headers {
		if got := header.Get("Authorization"); got != "Bearer test-token" {
			t.Fatalf("Authorization header = %q", got)
		}
	}
	for _, name := range append(append([]string(nil), snap.traceServiceNames...), snap.metricServiceNames...) {
		if name != "gobellim-test" {
			t.Fatalf("service.name = %q, want gobellim-test", name)
		}
	}
	if len(snap.traceServiceNames) == 0 || len(snap.metricServiceNames) == 0 {
		t.Fatal("service.name resource attribute is missing")
	}

	assertNoForbiddenContent(t, snap)
	assertOnlyAllowlistedSpanAttributes(t, snap.spans)
	assertOnlyAllowlistedMetricAttributes(t, snap.metrics)
	assertTraceGrouping(t, snap.spans)
	assertSpanDetails(t, snap.spans)
	assertMetrics(t, snap.metrics)
}

func TestCloseFlushesBufferedEventsAndIsIdempotent(t *testing.T) {
	collector := newOTLPCollector()
	defer collector.close()

	var mu sync.Mutex
	var dropped []gobellim.Event
	sink := newSink(t, Config{
		Endpoint:      collector.server.URL,
		Insecure:      true,
		HTTPClient:    collector.server.Client(),
		BatchSize:     100,
		FlushInterval: time.Hour,
		QueueSize:     64,
		ExportTimeout: 2 * time.Second,
		OnDrop: func(event gobellim.Event) {
			mu.Lock()
			dropped = append(dropped, event)
			mu.Unlock()
		},
	})

	now := time.Now()
	for _, runID := range []string{"r1", "r2", "r3"} {
		sink.Emit(context.Background(), gobellim.Event{
			Kind: gobellim.EventTaskStarted, Time: now, RunID: runID, Task: "triage",
		})
	}
	if snap := collector.snapshot(); len(snap.spans) != 0 || snap.traceRequestCount != 0 {
		t.Fatal("events were exported before FlushInterval or Close")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := sink.Close(ctx); err != nil {
		cancel()
		t.Fatalf("Close: %v", err)
	}
	cancel()

	snap := collector.snapshot()
	if len(snap.spans) != 3 {
		t.Fatalf("spans after Close = %d, want 3", len(snap.spans))
	}
	if snap.metricRequestCount != 1 || len(snap.metrics) == 0 {
		t.Fatalf("metrics after Close: requests=%d metrics=%d", snap.metricRequestCount, len(snap.metrics))
	}

	if err := sink.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if snap2 := collector.snapshot(); len(snap2.spans) != 3 || snap2.metricRequestCount != 1 {
		t.Fatal("second Close emitted extra telemetry")
	}

	sink.Emit(context.Background(), gobellim.Event{Kind: gobellim.EventTaskStarted, RunID: "after-close"})
	if sink.Dropped() != 1 {
		t.Fatalf("Dropped = %d, want 1", sink.Dropped())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dropped) != 1 || dropped[0].RunID != "after-close" {
		t.Fatalf("OnDrop = %+v", dropped)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestUnreachableExporterDoesNotBlockEmitAndReportsError(t *testing.T) {
	errorsSeen := make(chan error, 32)
	sink := newSink(t, Config{
		Endpoint:      "http://127.0.0.1:4318",
		Insecure:      true,
		QueueSize:     16,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		ExportTimeout: 200 * time.Millisecond,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		})},
		OnError: func(err error) {
			select {
			case errorsSeen <- err:
			default:
			}
		},
	})

	start := time.Now()
	for i := 0; i < 20; i++ {
		sink.Emit(context.Background(), gobellim.Event{
			Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "run-unreachable", Task: "triage",
		})
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Emit took %s with a failing exporter", elapsed)
	}

	select {
	case err := <-errorsSeen:
		if err == nil {
			t.Fatal("OnError received nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnError was not called for an unreachable exporter")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

type blockingTransport struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	return nil, errors.New("blocked export released")
}

func TestQueueFullDropsAndCallsOnDrop(t *testing.T) {
	transport := &blockingTransport{started: make(chan struct{}, 1), release: make(chan struct{})}
	var mu sync.Mutex
	var dropped []gobellim.Event
	sink := newSink(t, Config{
		Endpoint:      "http://127.0.0.1:4318",
		Insecure:      true,
		QueueSize:     1,
		BatchSize:     1,
		FlushInterval: time.Hour,
		ExportTimeout: 5 * time.Second,
		HTTPClient:    &http.Client{Transport: transport},
		OnDrop: func(event gobellim.Event) {
			mu.Lock()
			dropped = append(dropped, event)
			mu.Unlock()
		},
	})

	ctx := context.Background()
	sink.Emit(ctx, gobellim.Event{Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "first"})
	select {
	case <-transport.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start the first export")
	}
	sink.Emit(ctx, gobellim.Event{Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "queued"})
	sink.Emit(ctx, gobellim.Event{Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "drop-1"})
	sink.Emit(ctx, gobellim.Event{Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "drop-2"})

	if got := sink.Dropped(); got != 2 {
		t.Fatalf("Dropped = %d, want 2", got)
	}
	mu.Lock()
	if len(dropped) != 2 || dropped[0].RunID != "drop-1" || dropped[1].RunID != "drop-2" {
		mu.Unlock()
		t.Fatalf("OnDrop = %+v", dropped)
	}
	mu.Unlock()

	close(transport.release)
	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := sink.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestCloseHonorsContext(t *testing.T) {
	transport := &blockingTransport{started: make(chan struct{}, 1), release: make(chan struct{})}
	sink := newSink(t, Config{
		Endpoint:      "http://127.0.0.1:4318",
		Insecure:      true,
		QueueSize:     4,
		BatchSize:     1,
		FlushInterval: time.Hour,
		ExportTimeout: 5 * time.Second,
		HTTPClient:    &http.Client{Transport: transport},
	})
	sink.Emit(context.Background(), gobellim.Event{
		Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "blocked",
	})
	select {
	case <-transport.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start the export")
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	err := sink.Close(shortCtx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close with short ctx = %v, want DeadlineExceeded", err)
	}

	close(transport.release)
	longCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := sink.Close(longCtx); err != nil {
		t.Fatalf("Close after release = %v", err)
	}
}

func validConfig() Config {
	return Config{
		Endpoint:      "http://localhost:4318",
		Insecure:      true,
		BatchSize:     16,
		FlushInterval: time.Second,
		ExportTimeout: time.Second,
		QueueSize:     16,
	}
}

func TestConfigValidation(t *testing.T) {
	tests := []struct {
		name   string
		cfg    Config
		secret string
	}{
		{name: "missing endpoint", cfg: Config{}},
		{name: "whitespace endpoint", cfg: func() Config { c := validConfig(); c.Endpoint = " http://localhost:4318 "; return c }()},
		{name: "missing host", cfg: Config{Endpoint: "https://"}},
		{name: "plaintext without insecure", cfg: func() Config { c := validConfig(); c.Insecure = false; return c }()},
		{name: "insecure with https", cfg: func() Config { c := validConfig(); c.Endpoint = "https://localhost:4318"; return c }()},
		{name: "unsupported scheme", cfg: func() Config { c := validConfig(); c.Endpoint = "ftp://localhost:4318"; return c }()},
		{name: "userinfo in endpoint", cfg: func() Config { c := validConfig(); c.Endpoint = "http://user:pass@localhost:4318"; return c }()},
		{name: "query in endpoint", cfg: func() Config {
			c := validConfig()
			c.Endpoint = "https://localhost:4318?token=secret"
			c.Insecure = false
			return c
		}(), secret: "secret"},
		{name: "empty query in endpoint", cfg: func() Config { c := validConfig(); c.Endpoint = "http://localhost:4318?"; return c }()},
		{name: "fragment in endpoint", cfg: func() Config { c := validConfig(); c.Endpoint = "http://localhost:4318#frag"; return c }()},
		{name: "empty fragment in endpoint", cfg: func() Config { c := validConfig(); c.Endpoint = "http://localhost:4318#"; return c }()},
		{name: "invalid port in endpoint", cfg: func() Config { c := validConfig(); c.Endpoint = "http://localhost:99999"; return c }()},
		{name: "non-numeric port", cfg: func() Config { c := validConfig(); c.Endpoint = "http://localhost:abc"; return c }()},
		{name: "malformed endpoint hides input", cfg: func() Config { c := validConfig(); c.Endpoint = "http://localhost/%zz?token=supersecret"; return c }(), secret: "supersecret"},
		{name: "negative batch", cfg: func() Config { c := validConfig(); c.BatchSize = -1; return c }()},
		{name: "zero batch", cfg: func() Config { c := validConfig(); c.BatchSize = 0; return c }()},
		{name: "negative flush interval", cfg: func() Config { c := validConfig(); c.FlushInterval = -time.Second; return c }()},
		{name: "zero flush interval", cfg: func() Config { c := validConfig(); c.FlushInterval = 0; return c }()},
		{name: "negative export timeout", cfg: func() Config { c := validConfig(); c.ExportTimeout = -time.Second; return c }()},
		{name: "zero export timeout", cfg: func() Config { c := validConfig(); c.ExportTimeout = 0; return c }()},
		{name: "negative queue", cfg: func() Config { c := validConfig(); c.QueueSize = -1; return c }()},
		{name: "zero queue", cfg: func() Config { c := validConfig(); c.QueueSize = 0; return c }()},
		{name: "batch too large", cfg: func() Config { c := validConfig(); c.BatchSize = maxBatchSize + 1; return c }()},
		{name: "queue too large", cfg: func() Config { c := validConfig(); c.QueueSize = maxQueueSize + 1; return c }()},
		{name: "empty header name", cfg: func() Config { c := validConfig(); c.Headers = map[string]string{"": "x"}; return c }()},
		{name: "invalid header name", cfg: func() Config { c := validConfig(); c.Headers = map[string]string{"Bad Name": "x"}; return c }()},
		{name: "header value injection", cfg: func() Config { c := validConfig(); c.Headers = map[string]string{"X-Test": "a\r\nX-Evil: b"}; return c }(), secret: "a\r\nX-Evil"},
		{name: "reserved header", cfg: func() Config {
			c := validConfig()
			c.Headers = map[string]string{"Content-Type": "text/plain"}
			return c
		}()},
		{name: "too many headers", cfg: func() Config {
			c := validConfig()
			c.Headers = map[string]string{}
			for i := 0; i < maxHeaders+1; i++ {
				c.Headers[fmt.Sprintf("X-H-%d", i)] = "v"
			}
			return c
		}()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sink, err := New(tc.cfg)
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = sink.Close(ctx)
				t.Fatal("New returned no error for invalid config")
			}
			if sink != nil {
				t.Fatal("New returned a sink together with an error")
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("error leaks endpoint/header input: %v", err)
			}
		})
	}
}

func assertNoForbiddenContent(t *testing.T, snap telemetrySnapshot) {
	t.Helper()
	for _, body := range snap.rawBodies {
		text := string(body)
		for _, forbidden := range forbiddenContents {
			if strings.Contains(text, forbidden) {
				t.Errorf("exported payload contains forbidden content %q", forbidden)
			}
		}
	}
}

func assertOnlyAllowlistedSpanAttributes(t *testing.T, spans []*tracepb.Span) {
	t.Helper()
	for _, span := range spans {
		for _, kv := range span.Attributes {
			if !spanAttrAllowlist[kv.Key] {
				t.Errorf("span %q has non-allowlisted attribute %q", span.Name, kv.Key)
			}
		}
	}
}

func assertOnlyAllowlistedMetricAttributes(t *testing.T, metrics []*metricpb.Metric) {
	t.Helper()
	for _, metric := range metrics {
		if !metricNameAllowlist[metric.Name] {
			t.Errorf("unexpected metric name %q", metric.Name)
		}
		if sum := metric.GetSum(); sum != nil {
			for _, dp := range sum.DataPoints {
				checkMetricAttrKeys(t, metric.Name, dp.Attributes)
			}
		}
		if hist := metric.GetHistogram(); hist != nil {
			for _, dp := range hist.DataPoints {
				checkMetricAttrKeys(t, metric.Name, dp.Attributes)
			}
		}
	}
}

func checkMetricAttrKeys(t *testing.T, metricName string, attrs []*commonpb.KeyValue) {
	t.Helper()
	for _, kv := range attrs {
		if !metricAttrAllowlist[kv.Key] {
			t.Errorf("metric %q has non-allowlisted attribute %q", metricName, kv.Key)
		}
	}
}

func assertTraceGrouping(t *testing.T, spans []*tracepb.Span) {
	t.Helper()
	run1 := sha256.Sum256([]byte("run-1"))
	run2 := sha256.Sum256([]byte("run-2"))
	if bytes.Equal(run1[:16], run2[:16]) {
		t.Fatal("test fixture hashes collide")
	}
	for _, span := range spans {
		attrs := attrMap(span.Attributes)
		switch stringAttr(attrs, "run_id") {
		case "run-1":
			if !bytes.Equal(span.TraceId, run1[:16]) {
				t.Errorf("run-1 span %q trace id = %x, want %x", span.Name, span.TraceId, run1[:16])
			}
		case "run-2":
			if !bytes.Equal(span.TraceId, run2[:16]) {
				t.Errorf("run-2 span %q trace id = %x, want %x", span.Name, span.TraceId, run2[:16])
			}
		default:
			t.Errorf("span %q has no run_id attribute", span.Name)
		}
	}
}

func assertSpanDetails(t *testing.T, spans []*tracepb.Span) {
	t.Helper()
	allowed := findSpan(t, spans, "gate.allowed", "run-1")
	attrs := attrMap(allowed.Attributes)
	checks := map[string]string{
		"task":           "triage",
		"tool":           "orders.read",
		"operation":      "read",
		"decision":       "allow",
		"policy_version": "v1",
		"args_digest":    "sha256:abc",
		"integrity":      "derived",
		"sensitivity":    "public",
	}
	for key, want := range checks {
		if got := stringAttr(attrs, key); got != want {
			t.Errorf("gate.allowed attr %q = %q, want %q", key, got, want)
		}
	}
	if got := arrayAttr(attrs, "rule_ids"); len(got) != 1 || got[0] != "read" {
		t.Errorf("gate.allowed rule_ids = %v, want [read]", got)
	}

	model := findSpan(t, spans, "model.completed", "run-1")
	modelAttrs := attrMap(model.Attributes)
	if got := stringAttr(modelAttrs, "model"); got != "GigaChat" {
		t.Errorf("model attr = %q", got)
	}
	if got := intAttr(modelAttrs, "latency_ms"); got != 1500 {
		t.Errorf("latency_ms = %d, want 1500", got)
	}
	if got := intAttr(modelAttrs, "prompt_tokens"); got != 10 {
		t.Errorf("prompt_tokens = %d, want 10", got)
	}
	if got := intAttr(modelAttrs, "completion_tokens"); got != 5 {
		t.Errorf("completion_tokens = %d, want 5", got)
	}
	if got := intAttr(modelAttrs, "total_tokens"); got != 15 {
		t.Errorf("total_tokens = %d, want 15", got)
	}
	if got := intAttr(modelAttrs, "model_calls"); got != 1 {
		t.Errorf("model_calls = %d, want 1", got)
	}
	if got := intAttr(modelAttrs, "tool_calls"); got != 1 {
		t.Errorf("tool_calls = %d, want 1", got)
	}

	tool := findSpan(t, spans, "tool.completed", "run-1")
	toolAttrs := attrMap(tool.Attributes)
	if got := stringAttr(toolAttrs, "error_class"); got != "tool-failed" {
		t.Errorf("tool.completed error_class = %q, want tool-failed", got)
	}
	if got := intAttr(toolAttrs, "latency_ms"); got != 20 {
		t.Errorf("tool.completed latency_ms = %d, want 20", got)
	}

	failed := findSpan(t, spans, "task.failed", "run-1")
	failedAttrs := attrMap(failed.Attributes)
	if got := stringAttr(failedAttrs, "error_class"); got != "error" {
		t.Errorf("task.failed error_class = %q, want error", got)
	}
	if failed.Status == nil || failed.Status.Code != tracepb.Status_STATUS_CODE_ERROR {
		t.Errorf("task.failed status = %+v, want error status", failed.Status)
	}

	denied := findSpan(t, spans, "gate.denied", "run-1")
	deniedAttrs := attrMap(denied.Attributes)
	if got := stringAttr(deniedAttrs, "decision"); got != "deny" {
		t.Errorf("gate.denied decision = %q, want deny", got)
	}
	if got := arrayAttr(deniedAttrs, "rule_ids"); len(got) != 1 || got[0] != "write-untrusted" {
		t.Errorf("gate.denied rule_ids = %v", got)
	}

	escalated := findSpan(t, spans, "gate.escalated", "run-1")
	if got := stringAttr(attrMap(escalated.Attributes), "decision"); got != "escalate" {
		t.Errorf("gate.escalated decision = %q, want escalate", got)
	}
}

func assertMetrics(t *testing.T, metrics []*metricpb.Metric) {
	t.Helper()
	kindCounts := map[string]int64{}
	for _, row := range rowsFor(metrics, "gobellim.events") {
		if !row.isInt {
			t.Errorf("gobellim.events value is not an int: %+v", row)
			continue
		}
		kindCounts[stringAttr(row.attrs, "kind")] += row.intVal
	}
	wantKinds := map[string]int64{
		"task.started": 2, "model.completed": 1, "gate.allowed": 1,
		"gate.denied": 1, "gate.escalated": 1, "tool.completed": 1,
		"task.failed": 1, "task.completed": 1,
	}
	for kind, want := range wantKinds {
		if got := kindCounts[kind]; got != want {
			t.Errorf("events kind %q = %d, want %d", kind, got, want)
		}
	}

	decisionCounts := map[string]int64{}
	for _, row := range rowsFor(metrics, "gobellim.gate.decisions") {
		decisionCounts[stringAttr(row.attrs, "decision")] += row.intVal
	}
	for decision, want := range map[string]int64{"allow": 1, "deny": 1, "escalate": 1} {
		if got := decisionCounts[decision]; got != want {
			t.Errorf("gate decision %q = %d, want %d", decision, got, want)
		}
	}

	assertSingleIntMetric(t, metrics, "gobellim.model.calls", 1, map[string]string{"model": "GigaChat"})
	assertSingleIntMetric(t, metrics, "gobellim.tool.calls", 1, map[string]string{"tool": "orders.read", "operation": "read"})
	assertSingleIntMetric(t, metrics, "gobellim.model.tokens.prompt", 10, map[string]string{"model": "GigaChat"})
	assertSingleIntMetric(t, metrics, "gobellim.model.tokens.completion", 5, map[string]string{"model": "GigaChat"})
	assertSingleIntMetric(t, metrics, "gobellim.model.tokens.total", 15, map[string]string{"model": "GigaChat"})

	latencyRows := rowsFor(metrics, "gobellim.model.latency")
	if len(latencyRows) != 1 {
		t.Fatalf("model latency points = %d, want 1", len(latencyRows))
	}
	if latencyRows[0].histCount != 1 {
		t.Errorf("model latency count = %d, want 1", latencyRows[0].histCount)
	}
	if math.Abs(latencyRows[0].histSum-1.5) > 0.001 {
		t.Errorf("model latency sum = %f, want 1.5", latencyRows[0].histSum)
	}
	if got := stringAttr(latencyRows[0].attrs, "model"); got != "GigaChat" {
		t.Errorf("model latency attr model = %q", got)
	}
}

func assertSingleIntMetric(t *testing.T, metrics []*metricpb.Metric, name string, want int64, attrs map[string]string) {
	t.Helper()
	rows := rowsFor(metrics, name)
	if len(rows) != 1 {
		t.Fatalf("%s points = %d, want 1", name, len(rows))
	}
	row := rows[0]
	if !row.isInt || row.intVal != want {
		t.Errorf("%s value = %d (isInt=%v), want %d", name, row.intVal, row.isInt, want)
	}
	for key, wantValue := range attrs {
		if got := stringAttr(row.attrs, key); got != wantValue {
			t.Errorf("%s attr %q = %q, want %q", name, key, got, wantValue)
		}
	}
}

type metricRow struct {
	attrs     map[string]*commonpb.AnyValue
	intVal    int64
	isInt     bool
	doubleVal float64
	isDouble  bool
	histCount uint64
	histSum   float64
}

func rowsFor(metrics []*metricpb.Metric, name string) []metricRow {
	var rows []metricRow
	for _, metric := range metrics {
		if metric.Name != name {
			continue
		}
		if sum := metric.GetSum(); sum != nil {
			for _, dp := range sum.DataPoints {
				row := metricRow{attrs: attrMap(dp.Attributes)}
				switch value := dp.Value.(type) {
				case *metricpb.NumberDataPoint_AsInt:
					row.intVal = value.AsInt
					row.isInt = true
				case *metricpb.NumberDataPoint_AsDouble:
					row.doubleVal = value.AsDouble
					row.isDouble = true
				}
				rows = append(rows, row)
			}
		}
		if hist := metric.GetHistogram(); hist != nil {
			for _, dp := range hist.DataPoints {
				row := metricRow{attrs: attrMap(dp.Attributes), histCount: dp.Count}
				if dp.Sum != nil {
					row.histSum = *dp.Sum
				}
				rows = append(rows, row)
			}
		}
	}
	return rows
}

func findSpan(t *testing.T, spans []*tracepb.Span, kind, runID string) *tracepb.Span {
	t.Helper()
	for _, span := range spans {
		attrs := attrMap(span.Attributes)
		if stringAttr(attrs, "kind") == kind && stringAttr(attrs, "run_id") == runID {
			return span
		}
	}
	t.Fatalf("span kind=%q run_id=%q not found", kind, runID)
	return nil
}

func attrMap(kvs []*commonpb.KeyValue) map[string]*commonpb.AnyValue {
	attrs := make(map[string]*commonpb.AnyValue, len(kvs))
	for _, kv := range kvs {
		attrs[kv.Key] = kv.Value
	}
	return attrs
}

func stringAttr(attrs map[string]*commonpb.AnyValue, key string) string {
	value, ok := attrs[key]
	if !ok || value == nil {
		return ""
	}
	return value.GetStringValue()
}

func intAttr(attrs map[string]*commonpb.AnyValue, key string) int64 {
	value, ok := attrs[key]
	if !ok || value == nil {
		return 0
	}
	return value.GetIntValue()
}

func arrayAttr(attrs map[string]*commonpb.AnyValue, key string) []string {
	value, ok := attrs[key]
	if !ok || value == nil {
		return nil
	}
	array := value.GetArrayValue()
	if array == nil {
		return nil
	}
	out := make([]string, 0, len(array.Values))
	for _, item := range array.Values {
		out = append(out, item.GetStringValue())
	}
	return out
}
