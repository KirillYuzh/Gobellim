package otel

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gobellim "github.com/KirillYuzh/Gobellim"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type hangingSpanExporter struct {
	started chan struct{}
}

func (e *hangingSpanExporter) ExportSpans(ctx context.Context, _ []sdktrace.ReadOnlySpan) error {
	select {
	case e.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

func (e *hangingSpanExporter) Shutdown(context.Context) error { return nil }

type errorSpanExporter struct {
	err error
}

func (e errorSpanExporter) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error {
	return e.err
}

func (e errorSpanExporter) Shutdown(context.Context) error { return nil }

type ctxAwareTransport struct {
	started chan struct{}
}

func (t *ctxAwareTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case t.started <- struct{}{}:
	default:
	}
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestSpanExportTimeoutWithLongParentDeadline(t *testing.T) {
	exp := &hangingSpanExporter{started: make(chan struct{}, 1)}
	proc := &spanBatcher{
		exporter:      exp,
		exportTimeout: 50 * time.Millisecond,
		report:        func(error) {},
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(proc))
	_, span := tp.Tracer("test").Start(context.Background(), "op")
	span.End()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	_ = proc.ForceFlush(ctx)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ForceFlush ignored ExportTimeout with a long parent deadline: %s", elapsed)
	}
	select {
	case <-exp.started:
	default:
		t.Fatal("exporter was not called")
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
	defer shutdownCancel()
	if err := tp.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestSpanBatcherToleratesNilReportAndNilExporter(t *testing.T) {
	proc := &spanBatcher{
		exporter:      errorSpanExporter{err: errors.New("export failed")},
		exportTimeout: time.Second,
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(proc))
	_, span := tp.Tracer("test").Start(context.Background(), "op")
	span.End()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = proc.ForceFlush(ctx) // must not panic without a report callback
	if err := tp.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	empty := &spanBatcher{exportTimeout: time.Second}
	if err := empty.Shutdown(ctx); err != nil {
		t.Fatalf("empty Shutdown: %v", err)
	}
}

func TestCloseWithExpiredContextExitsGoroutines(t *testing.T) {
	transport := &ctxAwareTransport{started: make(chan struct{}, 1)}
	sink := newSink(t, Config{
		Endpoint:      "http://127.0.0.1:4318",
		Insecure:      true,
		BatchSize:     1,
		FlushInterval: time.Hour,
		QueueSize:     4,
		ExportTimeout: 5 * time.Second,
		HTTPClient:    &http.Client{Transport: transport},
	})
	sink.Emit(context.Background(), gobellim.Event{
		Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "expired",
	})
	select {
	case <-transport.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start the export")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	err := sink.Close(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Close with expired ctx = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Close with expired ctx blocked for %s", elapsed)
	}

	done := make(chan struct{})
	go func() {
		sink.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher goroutine did not exit after canceled Close")
	}
	select {
	case <-sink.shutdownDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown goroutine did not exit after canceled Close")
	}
}

func TestAttributesAreBoundedAndSanitized(t *testing.T) {
	collector := newOTLPCollector()
	defer collector.close()
	sink := newSink(t, Config{
		Endpoint:      collector.server.URL,
		Insecure:      true,
		HTTPClient:    collector.server.Client(),
		BatchSize:     100,
		FlushInterval: time.Hour,
		QueueSize:     64,
		ExportTimeout: 2 * time.Second,
	})

	const lowerSecret = "lowercasesecret123"
	huge := strings.Repeat("X", 50000)
	ruleIDs := []string{"read"}
	for i := 0; i < 500; i++ {
		ruleIDs = append(ruleIDs, forbiddenPrompt, forbiddenArg, forbiddenPrincipal, forbiddenTenant, huge)
	}
	now := time.Now()
	sink.Emit(context.Background(), gobellim.Event{
		Kind:          gobellim.EventKind(forbiddenPrompt + " " + huge),
		Time:          now,
		RunID:         strings.Repeat("r", 10000),
		Task:          huge,
		Flow:          strings.Repeat("f", 10000),
		Step:          strings.Repeat("s", 10000),
		Tool:          strings.Repeat("t", 10000),
		PolicyVersion: huge,
		ArgsDigest:    huge,
		Model:         huge,
		Error:         lowerSecret,
		RuleIDs:       ruleIDs,
		Integrity:     gobellim.Derived,
		Sensitivity:   gobellim.Public,
	})
	sink.Emit(context.Background(), gobellim.Event{
		Kind:      gobellim.EventGateAllowed,
		Time:      now,
		RunID:     "run-utf8",
		Tool:      "tool-\xff-more",
		Operation: gobellim.OperationRead,
		Decision:  gobellim.Allow,
		RuleIDs:   []string{"read", "custom-rule", forbiddenTenant},
		Error:     forbiddenPrompt,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	snap := collector.snapshot()
	if len(snap.decodeErrs) != 0 {
		t.Fatalf("collector decode errors: %v", snap.decodeErrs)
	}
	if len(snap.spans) != 2 {
		t.Fatalf("spans = %d, want 2", len(snap.spans))
	}
	for _, body := range snap.rawBodies {
		if len(body) > 64*1024 {
			t.Fatalf("export payload is unbounded: %d bytes", len(body))
		}
		for _, secret := range append(append([]string(nil), forbiddenContents...), lowerSecret) {
			if strings.Contains(string(body), secret) {
				t.Errorf("exported payload contains forbidden content %q", secret)
			}
		}
	}
	assertOnlyAllowlistedSpanAttributes(t, snap.spans)
	for _, span := range snap.spans {
		for _, kv := range span.Attributes {
			if kv.Key == "kind" && strings.HasPrefix(kv.Value.GetStringValue(), "PROMPT") {
				t.Fatalf("kind leaked raw event kind: %q", kv.Value.GetStringValue())
			}
			if kv.Value == nil {
				continue
			}
			if str := kv.Value.GetStringValue(); len(str) > maxSpanStringLen {
				t.Errorf("span attribute %q is unbounded: %d bytes", kv.Key, len(str))
			}
			if arr := kv.Value.GetArrayValue(); arr != nil {
				if len(arr.Values) > maxRuleIDs {
					t.Errorf("span attribute %q has %d values, cap is %d", kv.Key, len(arr.Values), maxRuleIDs)
				}
				for _, item := range arr.Values {
					if len(item.GetStringValue()) > maxSpanStringLen {
						t.Errorf("span attribute %q value is unbounded: %d bytes", kv.Key, len(item.GetStringValue()))
					}
				}
			}
		}
		if span.TraceId == nil || len(span.TraceId) != 16 || bytes.Equal(span.TraceId, make([]byte, 16)) {
			t.Errorf("invalid trace id %x on span %q", span.TraceId, span.Name)
		}
		if span.SpanId == nil || len(span.SpanId) != 8 || bytes.Equal(span.SpanId, make([]byte, 8)) {
			t.Errorf("invalid span id %x on span %q", span.SpanId, span.Name)
		}
	}
	unknown := findSpan(t, snap.spans, "other", strings.Repeat("r", maxSpanStringLen))
	if got := stringAttr(attrMap(unknown.Attributes), "error_class"); got != "error" {
		t.Fatalf("error_class = %q, want error", got)
	}
	allowed := findSpan(t, snap.spans, "gate.allowed", "run-utf8")
	if got := stringAttr(attrMap(allowed.Attributes), "tool"); !strings.ContainsRune(got, '\uFFFD') {
		t.Fatalf("invalid UTF-8 tool was not sanitized: %q", got)
	}
	if got := stringAttr(attrMap(allowed.Attributes), "error_class"); got != "error" {
		t.Fatalf("gate error_class = %q, want error", got)
	}
}

func TestMetricCardinalityBounded(t *testing.T) {
	collector := newOTLPCollector()
	defer collector.close()
	sink := newSink(t, Config{
		Endpoint:      collector.server.URL,
		Insecure:      true,
		HTTPClient:    collector.server.Client(),
		BatchSize:     500,
		FlushInterval: time.Hour,
		QueueSize:     1024,
		ExportTimeout: 2 * time.Second,
	})
	now := time.Now()
	const n = 200
	for i := 0; i < n; i++ {
		sink.Emit(context.Background(), gobellim.Event{
			Kind: gobellim.EventModelCompleted, Time: now, RunID: "r",
			Model:   "model-" + strings.Repeat("x", i%10) + string(rune('a'+i%26)) + "-" + itoa(i),
			Latency: time.Millisecond, PromptTokens: 1,
		})
		sink.Emit(context.Background(), gobellim.Event{
			Kind: gobellim.EventGateAllowed, Time: now, RunID: "r",
			Tool: "tool-" + itoa(i), Operation: gobellim.OperationRead,
			Decision: gobellim.Allow, RuleIDs: []string{"read"},
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	snap := collector.snapshot()
	assertOnlyAllowlistedMetricAttributes(t, snap.metrics)

	modelRows := rowsFor(snap.metrics, "gobellim.model.calls")
	if len(modelRows) > maxMetricSeries+1 {
		t.Fatalf("model metric cardinality = %d, cap is %d", len(modelRows), maxMetricSeries+1)
	}
	var modelTotal int64
	for _, row := range modelRows {
		modelTotal += row.intVal
		if got := stringAttr(row.attrs, "model"); len(got) > maxMetricLabel {
			t.Errorf("metric model label is unbounded: %d bytes", len(got))
		}
	}
	if modelTotal != n {
		t.Fatalf("model calls total = %d, want %d", modelTotal, n)
	}

	gateRows := rowsFor(snap.metrics, "gobellim.gate.decisions")
	if len(gateRows) > maxMetricSeries*4+1 {
		t.Fatalf("gate metric cardinality = %d, exceeds bound", len(gateRows))
	}
	var gateTotal int64
	for _, row := range gateRows {
		gateTotal += row.intVal
	}
	if gateTotal != n {
		t.Fatalf("gate decisions total = %d, want %d", gateTotal, n)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

func TestConcurrentEmitCloseAndRuleIDCopy(t *testing.T) {
	collector := newOTLPCollector()
	defer collector.close()
	sink := newSink(t, Config{
		Endpoint:      collector.server.URL,
		Insecure:      true,
		HTTPClient:    collector.server.Client(),
		BatchSize:     8,
		FlushInterval: time.Millisecond,
		QueueSize:     32,
		ExportTimeout: time.Second,
	})

	start := make(chan struct{})
	emitted := make(chan struct{}, 1)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < 200; i++ {
				ruleIDs := []string{"read"}
				sink.Emit(context.Background(), gobellim.Event{
					Kind: gobellim.EventGateAllowed, Time: time.Now(),
					RunID: "run-" + itoa(g%2), Tool: "orders.read",
					Operation: gobellim.OperationRead, Decision: gobellim.Allow,
					RuleIDs: ruleIDs,
				})
				// The caller reuses its slice immediately; the sink must have
				// taken its own bounded copy in Emit.
				ruleIDs[0] = "write"
				select {
				case emitted <- struct{}{}:
				default:
				}
			}
		}(g)
	}
	closeDone := make(chan error, 1)
	go func() {
		<-start
		<-emitted
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		closeDone <- sink.Close(ctx)
	}()
	close(start)
	wg.Wait()
	if err := <-closeDone; err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sink.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	before := sink.Dropped()
	sink.Emit(context.Background(), gobellim.Event{Kind: gobellim.EventTaskStarted, RunID: "after"})
	if sink.Dropped() != before+1 {
		t.Fatalf("Dropped after close = %d, want %d", sink.Dropped(), before+1)
	}
	snap := collector.snapshot()
	if len(snap.decodeErrs) != 0 {
		t.Fatalf("collector decode errors: %v", snap.decodeErrs)
	}
	if len(snap.spans) == 0 {
		t.Fatal("no spans exported before Close")
	}
	for _, span := range snap.spans {
		if got := arrayAttr(attrMap(span.Attributes), "rule_ids"); len(got) != 1 || got[0] != "read" {
			t.Fatalf("span %q rule_ids = %v, want [read]", span.Name, got)
		}
	}
}

func TestHeadersAreCopied(t *testing.T) {
	collector := newOTLPCollector()
	defer collector.close()
	headers := map[string]string{"Authorization": "Bearer first"}
	sink := newSink(t, Config{
		Endpoint:      collector.server.URL,
		Insecure:      true,
		Headers:       headers,
		HTTPClient:    collector.server.Client(),
		BatchSize:     16,
		FlushInterval: time.Hour,
		QueueSize:     16,
		ExportTimeout: 2 * time.Second,
	})
	headers["Authorization"] = "Bearer mutated"
	sink.Emit(context.Background(), gobellim.Event{
		Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "r",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	snap := collector.snapshot()
	if len(snap.headers) == 0 {
		t.Fatal("no requests seen")
	}
	for _, header := range snap.headers {
		if got := header.Get("Authorization"); got != "Bearer first" {
			t.Fatalf("Authorization header = %q, want copied value", got)
		}
	}
}

func TestEndpointPathPrefix(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	sink := newSink(t, Config{
		Endpoint:      server.URL + "/collector/",
		Insecure:      true,
		HTTPClient:    server.Client(),
		BatchSize:     16,
		FlushInterval: time.Hour,
		QueueSize:     16,
		ExportTimeout: 2 * time.Second,
	})
	sink.Emit(context.Background(), gobellim.Event{
		Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "r",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	got := map[string]int{}
	for _, path := range paths {
		got[path]++
	}
	if got["/collector/v1/traces"] != 1 || got["/collector/v1/metrics"] != 1 {
		t.Fatalf("paths = %v, want prefixed traces and metrics once", got)
	}
}

func TestExporterRetriesDisabled(t *testing.T) {
	var mu sync.Mutex
	counts := map[string]int{}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		counts[req.URL.Path]++
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("collector unavailable")),
			Request:    req,
		}, nil
	})
	sink := newSink(t, Config{
		Endpoint:      "http://127.0.0.1:4318",
		Insecure:      true,
		HTTPClient:    &http.Client{Transport: transport},
		BatchSize:     16,
		FlushInterval: time.Hour,
		QueueSize:     16,
		ExportTimeout: 500 * time.Millisecond,
	})
	sink.Emit(context.Background(), gobellim.Event{
		Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "r",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if counts["/v1/traces"] != 1 || counts["/v1/metrics"] != 1 {
		t.Fatalf("export attempts = %v, want one per signal with retries disabled", counts)
	}
}

func TestZeroEventTimeAndNegativeLatency(t *testing.T) {
	collector := newOTLPCollector()
	defer collector.close()
	sink := newSink(t, Config{
		Endpoint:      collector.server.URL,
		Insecure:      true,
		HTTPClient:    collector.server.Client(),
		BatchSize:     100,
		FlushInterval: time.Hour,
		QueueSize:     64,
		ExportTimeout: 2 * time.Second,
	})
	sink.Emit(context.Background(), gobellim.Event{
		Kind: gobellim.EventModelCompleted, Model: "m1",
		Latency: 1500 * time.Millisecond, PromptTokens: 2,
	})
	sink.Emit(context.Background(), gobellim.Event{
		Kind: gobellim.EventModelCompleted, Time: time.Now(),
		RunID: "r-neg", Model: "m2", Latency: -3 * time.Second, PromptTokens: 1,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	snap := collector.snapshot()
	assertSpanDetailsForZeroTime := func() {
		for _, span := range snap.spans {
			if span.EndTimeUnixNano < span.StartTimeUnixNano {
				t.Errorf("span %q has end before start", span.Name)
			}
			if len(span.TraceId) != 16 || bytes.Equal(span.TraceId, make([]byte, 16)) {
				t.Errorf("span %q has invalid trace id", span.Name)
			}
			if len(span.SpanId) != 8 || bytes.Equal(span.SpanId, make([]byte, 8)) {
				t.Errorf("span %q has invalid span id", span.Name)
			}
		}
	}
	assertSpanDetailsForZeroTime()

	var zeroSpan, negSpan []string
	for _, span := range snap.spans {
		attrs := attrMap(span.Attributes)
		switch stringAttr(attrs, "model") {
		case "m1":
			zeroSpan = append(zeroSpan, "found")
			if got := intAttr(attrs, "latency_ms"); got != 1500 {
				t.Errorf("zero-time latency_ms = %d, want 1500", got)
			}
			if span.EndTimeUnixNano-span.StartTimeUnixNano != uint64(1500*time.Millisecond) {
				t.Errorf("zero-time span duration = %d, want 1500ms", span.EndTimeUnixNano-span.StartTimeUnixNano)
			}
		case "m2":
			negSpan = append(negSpan, "found")
			if _, ok := attrs["latency_ms"]; ok {
				t.Errorf("negative latency exported latency_ms attribute")
			}
			if span.EndTimeUnixNano != span.StartTimeUnixNano {
				t.Errorf("negative latency span has nonzero duration")
			}
		}
	}
	if len(zeroSpan) != 1 || len(negSpan) != 1 {
		t.Fatalf("zero-time span found %d, negative latency span found %d", len(zeroSpan), len(negSpan))
	}
	latencyRows := rowsFor(snap.metrics, "gobellim.model.latency")
	if len(latencyRows) != 1 {
		t.Fatalf("model latency rows = %d, want 1", len(latencyRows))
	}
	if got := stringAttr(latencyRows[0].attrs, "model"); got != "m1" {
		t.Fatalf("latency model = %q, want m1", got)
	}
}

func TestNilCallbacksAreSafe(t *testing.T) {
	transport := &blockingTransport{started: make(chan struct{}, 1), release: make(chan struct{})}
	sink := newSink(t, Config{
		Endpoint:      "http://127.0.0.1:4318",
		Insecure:      true,
		BatchSize:     1,
		FlushInterval: time.Hour,
		QueueSize:     1,
		ExportTimeout: time.Second,
		HTTPClient:    &http.Client{Transport: transport},
	})
	sink.Emit(context.Background(), gobellim.Event{
		Kind: gobellim.EventTaskStarted, Time: time.Now(), RunID: "first",
	})
	select {
	case <-transport.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start the first export")
	}
	sink.Emit(context.Background(), gobellim.Event{Kind: gobellim.EventTaskStarted, RunID: "queued"})
	sink.Emit(context.Background(), gobellim.Event{Kind: gobellim.EventTaskStarted, RunID: "drop-1"})
	sink.Emit(context.Background(), gobellim.Event{Kind: gobellim.EventTaskStarted, RunID: "drop-2"})
	if got := sink.Dropped(); got != 2 {
		t.Fatalf("Dropped = %d, want 2", got)
	}
	close(transport.release)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
