// Package otel exports gobellim audit events as OpenTelemetry spans and
// metrics over OTLP/HTTP.
//
// The sink is non-blocking. Emit appends to a bounded queue and drops when the
// queue is full; a single worker builds spans and metric measurements, and
// exports them from its own goroutine. The allowlist of exported fields keeps
// prompt text, raw arguments, secrets, principals and tenants out of telemetry.
package otel

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	gobellim "github.com/KirillYuzh/Gobellim"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otelmetric "go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	defaultServiceName = "gobellim"
	scopeName          = "github.com/KirillYuzh/Gobellim/plugins/audit/otel"

	maxBatchSize     = 65536
	maxQueueSize     = 65536
	maxSpanStringLen = 256
	maxRuleIDs       = 32
	maxRuleIDLen     = 64
	maxMetricLabel   = 64
	maxMetricSeries  = 64
	// metricCardinalityLimit is a backstop above the own bound on metric
	// labels; WithCardinalityLimit would otherwise emit an overflow attribute
	// outside the documented allowlist.
	metricCardinalityLimit = 4096
	maxServiceNameLen      = 256
	maxHeaderNameLen       = 128
	maxHeaderValueLen      = 4096
	maxHeaders             = 64
)

// Config configures a Sink.
type Config struct {
	// Endpoint is the OTLP/HTTP base URL, for example
	// "https://collector.example:4318". Signal paths (/v1/traces and
	// /v1/metrics) are appended unless the path already provides a prefix.
	Endpoint string
	// Headers are sent on every export request (for example Authorization).
	Headers map[string]string
	// Insecure selects plaintext HTTP. It exists for local collectors and
	// tests; an https endpoint must leave it false.
	Insecure bool
	// ServiceName becomes the service.name resource attribute.
	ServiceName string
	// BatchSize is the positive number of spans accumulated before an export.
	BatchSize int
	// FlushInterval is the positive interval for exporting pending spans and
	// metrics.
	FlushInterval time.Duration
	// ExportTimeout is the positive bound on one export attempt.
	ExportTimeout time.Duration
	// QueueSize is the positive capacity of the non-blocking Emit queue.
	QueueSize int
	// HTTPClient is used for OTLP/HTTP requests. A default client with
	// ExportTimeout is created when nil.
	HTTPClient *http.Client
	// OnError receives background export errors. It must not log secrets.
	OnError func(error)
	// OnDrop receives an event the queue could not accept. Audit loss must be
	// visible to the application, not only to Dropped().
	OnDrop func(gobellim.Event)
}

// Sink is a non-blocking gobellim.Sink.
type Sink struct {
	cfg Config

	events       chan gobellim.Event
	dropped      atomic.Uint64
	metricsDirty atomic.Bool

	mu      sync.RWMutex
	closed  bool
	closeOn sync.Once

	runCtx    context.Context
	cancelRun context.CancelFunc

	labelMu   sync.Mutex
	labelSeen map[string]map[string]struct{}

	tracer         trace.Tracer
	tp             *sdktrace.TracerProvider
	mp             *sdkmetric.MeterProvider
	reader         *sdkmetric.ManualReader
	metricExporter sdkmetric.Exporter
	spanProc       *spanBatcher
	inst           instruments

	wg           sync.WaitGroup
	shutdownOnce sync.Once
	shutdownDone chan struct{}
	shutdownMu   sync.Mutex
	shutdownErr  error
}

var _ gobellim.Sink = (*Sink)(nil)

type instruments struct {
	latency          otelmetric.Float64Histogram
	promptTokens     otelmetric.Int64Counter
	completionTokens otelmetric.Int64Counter
	totalTokens      otelmetric.Int64Counter
	modelCalls       otelmetric.Int64Counter
	toolCalls        otelmetric.Int64Counter
	gateDecisions    otelmetric.Int64Counter
	events           otelmetric.Int64Counter
}

// New builds a Sink and starts its background worker. Call Close to flush
// buffered spans and metrics.
func New(cfg Config) (*Sink, error) {
	cfg, endpoint, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}

	traceOpts := []otlptracehttp.Option{
		otlptracehttp.WithEndpoint(endpoint.Host),
		otlptracehttp.WithURLPath(signalPath(endpoint.Path, "/v1/traces")),
		otlptracehttp.WithHeaders(cfg.Headers),
		otlptracehttp.WithCompression(otlptracehttp.NoCompression),
		otlptracehttp.WithTimeout(cfg.ExportTimeout),
		otlptracehttp.WithHTTPClient(cfg.HTTPClient),
		// Retry stays off so an unavailable collector fails one batch
		// quickly and OnError reports it, instead of holding the worker in a
		// minute-long backoff while the audit queue fills.
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}),
	}
	metricOpts := []otlpmetrichttp.Option{
		otlpmetrichttp.WithEndpoint(endpoint.Host),
		otlpmetrichttp.WithURLPath(signalPath(endpoint.Path, "/v1/metrics")),
		otlpmetrichttp.WithHeaders(cfg.Headers),
		otlpmetrichttp.WithCompression(otlpmetrichttp.NoCompression),
		otlpmetrichttp.WithTimeout(cfg.ExportTimeout),
		otlpmetrichttp.WithHTTPClient(cfg.HTTPClient),
		otlpmetrichttp.WithRetry(otlpmetrichttp.RetryConfig{Enabled: false}),
	}
	if cfg.Insecure {
		traceOpts = append(traceOpts, otlptracehttp.WithInsecure())
		metricOpts = append(metricOpts, otlpmetrichttp.WithInsecure())
	}

	traceExp, err := otlptracehttp.New(context.Background(), traceOpts...)
	if err != nil {
		return nil, errors.New("otel: trace exporter setup failed")
	}
	metricExp, err := otlpmetrichttp.New(context.Background(), metricOpts...)
	if err != nil {
		cleanupContext(cfg.ExportTimeout, traceExp.Shutdown)
		return nil, errors.New("otel: metric exporter setup failed")
	}

	res := resource.NewSchemaless(attribute.String("service.name", cfg.ServiceName))
	proc := &spanBatcher{
		exporter:      traceExp,
		exportTimeout: cfg.ExportTimeout,
		report:        func(err error) { reportError(cfg.OnError, err) },
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithIDGenerator(&runIDGenerator{}),
		sdktrace.WithSpanProcessor(proc),
	)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(reader),
		sdkmetric.WithCardinalityLimit(metricCardinalityLimit),
	)
	inst, err := newInstruments(mp.Meter(scopeName))
	if err != nil {
		cleanupContext(cfg.ExportTimeout, tp.Shutdown)
		cleanupContext(cfg.ExportTimeout, mp.Shutdown)
		cleanupContext(cfg.ExportTimeout, metricExp.Shutdown)
		return nil, err
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	s := &Sink{
		cfg:            cfg,
		events:         make(chan gobellim.Event, cfg.QueueSize),
		runCtx:         runCtx,
		cancelRun:      cancelRun,
		tracer:         tp.Tracer(scopeName),
		tp:             tp,
		mp:             mp,
		reader:         reader,
		metricExporter: metricExp,
		spanProc:       proc,
		inst:           inst,
		shutdownDone:   make(chan struct{}),
	}
	s.wg.Add(1)
	go s.loop()
	return s, nil
}

func cleanupContext(timeout time.Duration, fn func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = fn(ctx)
}

func normalizeConfig(cfg Config) (Config, *url.URL, error) {
	raw := cfg.Endpoint
	if strings.TrimSpace(raw) == "" {
		return Config{}, nil, errors.New("otel: endpoint is required")
	}
	if strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n") {
		return Config{}, nil, errors.New("otel: endpoint contains whitespace")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Config{}, nil, errors.New("otel: endpoint is not a valid URL")
	}
	if u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return Config{}, nil, errors.New("otel: endpoint must be an absolute host URL")
	}
	if strings.HasSuffix(u.Host, ":") {
		return Config{}, nil, errors.New("otel: endpoint port is invalid")
	}
	if port := u.Port(); port != "" {
		n, convErr := strconv.Atoi(port)
		if convErr != nil || n < 1 || n > 65535 {
			return Config{}, nil, errors.New("otel: endpoint port is invalid")
		}
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" ||
		strings.ContainsAny(raw, "?#") {
		return Config{}, nil, errors.New("otel: endpoint must not contain a query or fragment")
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		if !cfg.Insecure {
			return Config{}, nil, errors.New("otel: plaintext endpoint requires Insecure")
		}
	case "https":
		if cfg.Insecure {
			return Config{}, nil, errors.New("otel: Insecure requires an http endpoint")
		}
	default:
		return Config{}, nil, errors.New("otel: endpoint scheme must be http or https")
	}

	if cfg.BatchSize <= 0 || cfg.BatchSize > maxBatchSize {
		return Config{}, nil, errors.New("otel: BatchSize must be positive and within bounds")
	}
	if cfg.QueueSize <= 0 || cfg.QueueSize > maxQueueSize {
		return Config{}, nil, errors.New("otel: QueueSize must be positive and within bounds")
	}
	if cfg.FlushInterval <= 0 {
		return Config{}, nil, errors.New("otel: FlushInterval must be positive")
	}
	if cfg.ExportTimeout <= 0 {
		return Config{}, nil, errors.New("otel: ExportTimeout must be positive")
	}
	if cfg.ServiceName == "" {
		cfg.ServiceName = defaultServiceName
	}
	if len(cfg.ServiceName) > maxServiceNameLen || !utf8.ValidString(cfg.ServiceName) {
		return Config{}, nil, errors.New("otel: ServiceName is too long or invalid")
	}
	if len(cfg.Headers) > maxHeaders {
		return Config{}, nil, errors.New("otel: too many headers")
	}
	if len(cfg.Headers) > 0 {
		headers := make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			if !validHeaderName(k) || !validHeaderValue(v) || reservedHeader(k) {
				return Config{}, nil, errors.New("otel: invalid header")
			}
			headers[k] = v
		}
		cfg.Headers = headers
	} else {
		cfg.Headers = nil
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: cfg.ExportTimeout}
	}
	client := *cfg.HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	cfg.HTTPClient = &client
	return cfg, u, nil
}

func validHeaderName(name string) bool {
	if name == "" || len(name) > maxHeaderNameLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func validHeaderValue(value string) bool {
	if len(value) > maxHeaderValueLen {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '\t' {
			continue
		}
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func reservedHeader(name string) bool {
	switch strings.ToLower(name) {
	case "host", "content-length", "content-type", "content-encoding",
		"transfer-encoding", "connection", "keep-alive", "proxy-connection",
		"te", "trailer", "upgrade":
		return true
	default:
		return false
	}
}

func signalPath(base, signal string) string {
	base = strings.TrimRight(base, "/")
	if base == "" {
		return signal
	}
	return base + signal
}

func newInstruments(meter otelmetric.Meter) (instruments, error) {
	var inst instruments
	var err error
	if inst.latency, err = meter.Float64Histogram(
		"gobellim.model.latency",
		otelmetric.WithUnit("s"),
		otelmetric.WithDescription("Model call latency from completed model events."),
	); err != nil {
		return instruments{}, fmt.Errorf("otel: model latency instrument: %w", err)
	}
	if inst.promptTokens, err = meter.Int64Counter(
		"gobellim.model.tokens.prompt",
		otelmetric.WithUnit("{token}"),
		otelmetric.WithDescription("Prompt tokens reported by completed model calls."),
	); err != nil {
		return instruments{}, fmt.Errorf("otel: prompt tokens instrument: %w", err)
	}
	if inst.completionTokens, err = meter.Int64Counter(
		"gobellim.model.tokens.completion",
		otelmetric.WithUnit("{token}"),
		otelmetric.WithDescription("Completion tokens reported by completed model calls."),
	); err != nil {
		return instruments{}, fmt.Errorf("otel: completion tokens instrument: %w", err)
	}
	if inst.totalTokens, err = meter.Int64Counter(
		"gobellim.model.tokens.total",
		otelmetric.WithUnit("{token}"),
		otelmetric.WithDescription("Total tokens reported by completed model calls."),
	); err != nil {
		return instruments{}, fmt.Errorf("otel: total tokens instrument: %w", err)
	}
	if inst.modelCalls, err = meter.Int64Counter(
		"gobellim.model.calls",
		otelmetric.WithDescription("Completed model calls."),
	); err != nil {
		return instruments{}, fmt.Errorf("otel: model calls instrument: %w", err)
	}
	if inst.toolCalls, err = meter.Int64Counter(
		"gobellim.tool.calls",
		otelmetric.WithDescription("Completed tool calls."),
	); err != nil {
		return instruments{}, fmt.Errorf("otel: tool calls instrument: %w", err)
	}
	if inst.gateDecisions, err = meter.Int64Counter(
		"gobellim.gate.decisions",
		otelmetric.WithDescription("Gate decisions by outcome."),
	); err != nil {
		return instruments{}, fmt.Errorf("otel: gate decisions instrument: %w", err)
	}
	if inst.events, err = meter.Int64Counter(
		"gobellim.events",
		otelmetric.WithDescription("Audit events by kind."),
	); err != nil {
		return instruments{}, fmt.Errorf("otel: events instrument: %w", err)
	}
	return inst, nil
}

// Emit queues one event. It never blocks the caller; when the queue is full or
// the sink is closing the event is dropped, counted and reported to OnDrop.
func (s *Sink) Emit(_ context.Context, e gobellim.Event) {
	queued := sanitizeEvent(e)
	s.mu.RLock()
	closed := s.closed
	if !closed {
		select {
		case s.events <- queued:
			s.mu.RUnlock()
			return
		default:
		}
	}
	s.mu.RUnlock()
	s.dropped.Add(1)
	if s.cfg.OnDrop != nil {
		s.cfg.OnDrop(e)
	}
}

// Close flushes queued events, exports buffered spans and metrics, and shuts
// down the providers. It is safe to call more than once; a second call returns
// the first shutdown result once it has completed.
func (s *Sink) Close(ctx context.Context) error {
	if ctx == nil {
		return errors.New("otel: nil context")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.closeOn.Do(func() {
		s.mu.Lock()
		s.closed = true
		close(s.events)
		s.mu.Unlock()
		cancelRun := s.cancelRun
		if cancelRun == nil {
			cancelRun = func() {}
		}
		stopCancel := context.AfterFunc(ctx, cancelRun)
		s.shutdownOnce.Do(func() {
			go s.shutdown(stopCancel)
		})
	})
	select {
	case <-s.shutdownDone:
		s.shutdownMu.Lock()
		defer s.shutdownMu.Unlock()
		return s.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Dropped reports how many events were lost because the queue was full or the
// sink was closed.
func (s *Sink) Dropped() uint64 { return s.dropped.Load() }

func (s *Sink) shutdown(stopCancel func() bool) {
	defer close(s.shutdownDone)
	defer func() {
		if stopCancel != nil {
			stopCancel()
		}
		if s.cancelRun != nil {
			s.cancelRun()
		}
	}()
	s.wg.Wait()
	// Flush both signals before providers stop accepting measurements. The
	// span batcher and metric export each bound the try with ExportTimeout;
	// a canceled Close context also aborts an export that is in flight.
	runCtx := s.runCtx
	if runCtx == nil {
		runCtx = context.Background()
	}
	s.spanProc.flush(runCtx)
	s.flushMetrics(runCtx)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.cfg.ExportTimeout)
	defer cancel()
	err := errors.Join(
		s.tp.Shutdown(shutdownCtx),
		s.mp.Shutdown(shutdownCtx),
		s.metricExporter.Shutdown(shutdownCtx),
	)
	s.shutdownMu.Lock()
	s.shutdownErr = err
	s.shutdownMu.Unlock()
}

func (s *Sink) loop() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cfg.FlushInterval)
	defer ticker.Stop()

	runCtx := s.runCtx
	if runCtx == nil {
		runCtx = context.Background()
	}
	pendingSpans := 0
	for {
		select {
		case e, ok := <-s.events:
			if !ok {
				return
			}
			s.record(e)
			pendingSpans++
			if pendingSpans >= s.cfg.BatchSize {
				s.spanProc.flush(runCtx)
				pendingSpans = 0
			}
		case <-ticker.C:
			if pendingSpans > 0 {
				s.spanProc.flush(runCtx)
				pendingSpans = 0
			}
			s.flushMetrics(runCtx)
		}
	}
}

func (s *Sink) flushMetrics(ctx context.Context) {
	if !s.metricsDirty.Load() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	exportCtx, cancel := withExportTimeout(ctx, s.cfg.ExportTimeout)
	defer cancel()
	var rm metricdata.ResourceMetrics
	if err := s.reader.Collect(exportCtx, &rm); err != nil {
		reportError(s.cfg.OnError, &redactedError{message: "otel: metrics collection failed", err: err})
		return
	}
	if len(rm.ScopeMetrics) == 0 {
		s.metricsDirty.Store(false)
		return
	}
	if err := s.metricExporter.Export(exportCtx, &rm); err != nil {
		reportError(s.cfg.OnError, &redactedError{message: "otel: metrics export failed", err: err})
		return
	}
	s.metricsDirty.Store(false)
}

func (s *Sink) record(e gobellim.Event) {
	e = sanitizeEvent(e)
	ts := e.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	start := ts
	if e.Latency > 0 {
		start = ts.Add(-e.Latency)
	}
	ctx := context.WithValue(context.Background(), runIDContextKey{}, runKey(e))
	_, span := s.tracer.Start(
		ctx,
		spanName(e),
		trace.WithTimestamp(start),
		trace.WithAttributes(spanAttributes(e)...),
	)
	if class := safeErrorClass(e.Error); class != "" {
		span.SetStatus(codes.Error, class)
	} else if e.Kind == gobellim.EventTaskFailed || e.Kind == gobellim.EventWorkflowFailed {
		span.SetStatus(codes.Error, string(e.Kind))
	}
	span.End(trace.WithTimestamp(ts))
	s.recordMetrics(e)
}

func (s *Sink) recordMetrics(e gobellim.Event) {
	e = sanitizeEvent(e)
	ctx := context.Background()
	kind := string(e.Kind)
	if kind == "" {
		kind = "unknown"
	}
	s.inst.events.Add(ctx, 1, otelmetric.WithAttributes(attribute.String("kind", kind)))

	modelAttrs := make([]attribute.KeyValue, 0, 1)
	if model := s.metricLabel("model", e.Model); model != "" {
		modelAttrs = append(modelAttrs, attribute.String("model", model))
	}

	switch e.Kind {
	case gobellim.EventModelCompleted:
		s.inst.modelCalls.Add(ctx, 1, otelmetric.WithAttributes(modelAttrs...))
		if e.Latency > 0 {
			s.inst.latency.Record(ctx, e.Latency.Seconds(), otelmetric.WithAttributes(modelAttrs...))
		}
		if e.PromptTokens > 0 {
			s.inst.promptTokens.Add(ctx, int64(e.PromptTokens), otelmetric.WithAttributes(modelAttrs...))
		}
		if e.CompletionTokens > 0 {
			s.inst.completionTokens.Add(ctx, int64(e.CompletionTokens), otelmetric.WithAttributes(modelAttrs...))
		}
		if e.TotalTokens > 0 {
			s.inst.totalTokens.Add(ctx, int64(e.TotalTokens), otelmetric.WithAttributes(modelAttrs...))
		}
	case gobellim.EventToolCompleted:
		attrs := make([]attribute.KeyValue, 0, 2)
		if tool := s.metricLabel("tool", e.Tool); tool != "" {
			attrs = append(attrs, attribute.String("tool", tool))
		}
		if e.Operation != gobellim.OperationUnknown {
			attrs = append(attrs, attribute.String("operation", e.Operation.String()))
		}
		s.inst.toolCalls.Add(ctx, 1, otelmetric.WithAttributes(attrs...))
	case gobellim.EventGateAllowed, gobellim.EventGateDenied, gobellim.EventGateEscalated:
		attrs := make([]attribute.KeyValue, 0, 3)
		attrs = append(attrs, attribute.String("decision", decisionFor(e)))
		if tool := s.metricLabel("tool", e.Tool); tool != "" {
			attrs = append(attrs, attribute.String("tool", tool))
		}
		if e.Operation != gobellim.OperationUnknown {
			attrs = append(attrs, attribute.String("operation", e.Operation.String()))
		}
		s.inst.gateDecisions.Add(ctx, 1, otelmetric.WithAttributes(attrs...))
	}
	s.metricsDirty.Store(true)
}

func (s *Sink) metricLabel(kind, value string) string {
	value = boundedString(value, maxMetricLabel)
	if value == "" {
		return ""
	}
	s.labelMu.Lock()
	defer s.labelMu.Unlock()
	if s.labelSeen == nil {
		s.labelSeen = make(map[string]map[string]struct{})
	}
	seen := s.labelSeen[kind]
	if seen == nil {
		seen = make(map[string]struct{})
		s.labelSeen[kind] = seen
	}
	if _, ok := seen[value]; ok {
		return value
	}
	if len(seen) >= maxMetricSeries {
		return "other"
	}
	seen[value] = struct{}{}
	return value
}

func spanName(e gobellim.Event) string {
	kind := normalizeKind(e.Kind)
	if kind == "" {
		return "gobellim.event"
	}
	return kind
}

// spanAttributes is the complete allowlist of event fields exported on spans.
// Any new attribute must be added here deliberately; event values are not
// copied wholesale.
func spanAttributes(e gobellim.Event) []attribute.KeyValue {
	e = sanitizeEvent(e)
	attrs := make([]attribute.KeyValue, 0, 21)
	addString := func(key, value string) {
		if value != "" {
			attrs = append(attrs, attribute.String(key, boundedString(value, maxSpanStringLen)))
		}
	}

	addString("kind", string(e.Kind))
	addString("run_id", e.RunID)
	addString("task", e.Task)
	addString("flow", e.Flow)
	addString("step", e.Step)
	addString("tool", e.Tool)
	if e.Operation != gobellim.OperationUnknown {
		addString("operation", e.Operation.String())
	}
	if isDecisionEvent(e.Kind) {
		addString("decision", decisionFor(e))
	} else if len(e.RuleIDs) > 0 || e.Decision != gobellim.Deny {
		addString("decision", e.Decision.String())
	}
	if len(e.RuleIDs) > 0 {
		rules := append([]string(nil), e.RuleIDs...)
		attrs = append(attrs, attribute.StringSlice("rule_ids", rules))
	}
	addString("policy_version", e.PolicyVersion)
	addString("args_digest", e.ArgsDigest)
	if e.Tool != "" {
		addString("integrity", e.Integrity.String())
		addString("sensitivity", e.Sensitivity.String())
	}
	if e.Latency > 0 {
		attrs = append(attrs, attribute.Int64("latency_ms", e.Latency.Milliseconds()))
	}
	addString("model", e.Model)
	if e.ModelCalls > 0 {
		attrs = append(attrs, attribute.Int("model_calls", e.ModelCalls))
	}
	if e.ToolCalls > 0 {
		attrs = append(attrs, attribute.Int("tool_calls", e.ToolCalls))
	}
	if e.PromptTokens > 0 {
		attrs = append(attrs, attribute.Int("prompt_tokens", e.PromptTokens))
	}
	if e.CompletionTokens > 0 {
		attrs = append(attrs, attribute.Int("completion_tokens", e.CompletionTokens))
	}
	if e.TotalTokens > 0 {
		attrs = append(attrs, attribute.Int("total_tokens", e.TotalTokens))
	}
	if class := safeErrorClass(e.Error); class != "" {
		addString("error_class", class)
	}
	return attrs
}

func sanitizeEvent(e gobellim.Event) gobellim.Event {
	e.Kind = gobellim.EventKind(normalizeKind(e.Kind))
	e.PrincipalID = ""
	e.Tenant = ""
	e.RunID = boundedString(e.RunID, maxSpanStringLen)
	e.Task = boundedString(e.Task, maxSpanStringLen)
	e.Flow = boundedString(e.Flow, maxSpanStringLen)
	e.Step = boundedString(e.Step, maxSpanStringLen)
	e.Tool = boundedString(e.Tool, maxSpanStringLen)
	e.PolicyVersion = boundedString(e.PolicyVersion, maxSpanStringLen)
	e.ArgsDigest = boundedString(e.ArgsDigest, maxSpanStringLen)
	e.Model = boundedString(e.Model, maxSpanStringLen)
	e.Error = safeErrorClass(e.Error)
	e.RuleIDs = sanitizeRuleIDs(e.RuleIDs)
	return e
}

func boundedString(s string, maxLen int) string {
	if s == "" || maxLen <= 0 {
		return ""
	}
	if len(s) <= maxLen && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(min(len(s), maxLen))
	for i := 0; i < len(s) && b.Len() < maxLen; {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if b.Len()+utf8.RuneLen(utf8.RuneError) > maxLen {
				break
			}
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		if b.Len()+size > maxLen {
			break
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

func normalizeKind(kind gobellim.EventKind) string {
	switch kind {
	case "":
		return ""
	case gobellim.EventTaskStarted, gobellim.EventTaskCompleted, gobellim.EventTaskSuspended,
		gobellim.EventTaskFailed, gobellim.EventModelCompleted, gobellim.EventGateAllowed,
		gobellim.EventGateDenied, gobellim.EventGateEscalated, gobellim.EventModelRetried,
		gobellim.EventToolCompleted, gobellim.EventWorkflowSuspended,
		gobellim.EventApprovalRequested, gobellim.EventApprovalGranted,
		gobellim.EventApprovalDenied, gobellim.EventWorkflowResumed,
		gobellim.EventWorkflowExpired, gobellim.EventWorkflowFailed:
		return string(kind)
	default:
		return "other"
	}
}

func sanitizeRuleIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	limit := min(len(ids), maxRuleIDs)
	out := make([]string, 0, limit)
	otherSeen := false
	for _, id := range ids[:limit] {
		rule := safeRuleID(id)
		if rule == "other" {
			if otherSeen {
				continue
			}
			otherSeen = true
		}
		out = append(out, rule)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func safeRuleID(value string) string {
	switch value {
	case "tenant-mismatch", "target-unbound", "ungrounded", "authz-error", "rbac-acl",
		"business-validate", "compute", "read", "write", "write-untrusted", "send",
		"send-derived", "send-untrusted", "delete", "delete-untrusted",
		"unknown-operation", "approved", "approval-forged", "approval-drift",
		"approval-expired", "approval-replay", "unknown-tool", "invalid-args", "batch-suspended":
		return value
	default:
		return "other"
	}
}

func isDecisionEvent(kind gobellim.EventKind) bool {
	switch kind {
	case gobellim.EventGateAllowed, gobellim.EventGateDenied, gobellim.EventGateEscalated,
		gobellim.EventApprovalRequested, gobellim.EventApprovalGranted, gobellim.EventApprovalDenied,
		gobellim.EventWorkflowSuspended, gobellim.EventTaskSuspended:
		return true
	default:
		return false
	}
}

func decisionFor(e gobellim.Event) string {
	if e.Decision != gobellim.Deny || e.Kind == gobellim.EventGateDenied {
		return e.Decision.String()
	}
	switch e.Kind {
	case gobellim.EventGateAllowed:
		return gobellim.Allow.String()
	case gobellim.EventGateEscalated:
		return gobellim.Escalate.String()
	default:
		return e.Decision.String()
	}
}

// safeErrorClass keeps only the stable error classes gobellim writes to audit
// events and replaces any other error text. Event.Error may be application
// written; a token-shaped secret or prompt fragment must not reach a backend.
func safeErrorClass(value string) string {
	if value == "" {
		return ""
	}
	switch value {
	case "budget", "max-steps", "egress", "invalid-args", "unauthorized",
		"unsupported-type", "approval-replay", "approval-expired", "approval-drift",
		"claim-store-full", "approval", "error", "panic", "incomplete", "tool-failed",
		"output-budget", "step-failed", "when-failed", "card-failed",
		"approver-permission", "action-permission":
		return value
	default:
		return "error"
	}
}

func runKey(e gobellim.Event) string {
	switch {
	case e.RunID != "":
		return e.RunID
	case e.Flow != "":
		return "flow:" + e.Flow
	case e.Task != "":
		return "task:" + e.Task
	default:
		return "gobellim"
	}
}

// redactedError keeps a fixed, secret-free message while preserving the cause
// for errors.Is/errors.As checks.
type redactedError struct {
	message string
	err     error
}

func (e *redactedError) Error() string { return e.message }
func (e *redactedError) Unwrap() error { return e.err }

func reportError(onError func(error), err error) {
	if err != nil && onError != nil {
		onError(err)
	}
}

func withExportTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, timeout)
}

type runIDContextKey struct{}

// runIDGenerator gives spans of one run a shared deterministic trace id while
// span ids stay unique.
type runIDGenerator struct {
	seq atomic.Uint64
}

var _ sdktrace.IDGenerator = (*runIDGenerator)(nil)

func (g *runIDGenerator) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	return traceIDFromRun(runKeyFromContext(ctx)), g.newSpanID()
}

func (g *runIDGenerator) NewSpanID(context.Context, trace.TraceID) trace.SpanID {
	return g.newSpanID()
}

func (g *runIDGenerator) newSpanID() trace.SpanID {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		// crypto/rand failing should not drop a span; fall back to a counter.
		binary.LittleEndian.PutUint64(raw[:], g.seq.Add(1))
	}
	id := trace.SpanID(raw)
	if !id.IsValid() {
		id[7] = 1
	}
	return id
}

func runKeyFromContext(ctx context.Context) string {
	if ctx != nil {
		if value, ok := ctx.Value(runIDContextKey{}).(string); ok && value != "" {
			return value
		}
	}
	return "gobellim"
}

func traceIDFromRun(key string) trace.TraceID {
	sum := sha256.Sum256([]byte(key))
	var id trace.TraceID
	copy(id[:], sum[:16])
	if !id.IsValid() {
		id[15] = 1
	}
	return id
}

// spanBatcher is the span processor of the sink. The worker ends spans in its
// own goroutine and periodically flushes them; OnEnd never performs I/O.
type spanBatcher struct {
	mu            sync.Mutex
	spans         []sdktrace.ReadOnlySpan
	exporter      sdktrace.SpanExporter
	exportTimeout time.Duration
	report        func(error)
}

var _ sdktrace.SpanProcessor = (*spanBatcher)(nil)

func (*spanBatcher) OnStart(context.Context, sdktrace.ReadWriteSpan) {}

func (p *spanBatcher) OnEnd(span sdktrace.ReadOnlySpan) {
	if span == nil {
		return
	}
	p.mu.Lock()
	p.spans = append(p.spans, span)
	p.mu.Unlock()
}

func (p *spanBatcher) ForceFlush(ctx context.Context) error {
	p.flush(ctx)
	return nil
}

func (p *spanBatcher) Shutdown(ctx context.Context) error {
	p.flush(ctx)
	if p.exporter == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return p.exporter.Shutdown(ctx)
}

func (p *spanBatcher) flush(ctx context.Context) {
	p.mu.Lock()
	if len(p.spans) == 0 {
		p.mu.Unlock()
		return
	}
	batch := p.spans
	p.spans = nil
	p.mu.Unlock()

	if p.exporter == nil {
		return
	}
	exportCtx, cancel := withExportTimeout(ctx, p.exportTimeout)
	defer cancel()
	if err := p.exporter.ExportSpans(exportCtx, batch); err != nil {
		// Report errors through OnError instead of the SDK's process-global
		// handler: the sink owns its error channel and must not duplicate or
		// leak exporter detail into global logging.
		if p.report != nil {
			p.report(&redactedError{message: "otel: spans export failed", err: err})
		}
	}
}
