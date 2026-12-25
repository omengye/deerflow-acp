// Package telemetry provides an optional, default-off OpenTelemetry OTLP/HTTP
// JSON tracer compatible with Langfuse (/api/public/otel/v1/traces) and any
// standard OTLP/HTTP JSON collector (Phoenix, Jaeger, Grafana Tempo).
//
// When disabled (the default), StartSpan returns a nil *Span with zero network
// activity, zero background goroutines, and negligible CPU/allocation overhead.
package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

// SpanKind matches OpenTelemetry OTLP SpanKind enum values.
type SpanKind int

const (
	SpanKindInternal SpanKind = 1
	SpanKindServer   SpanKind = 2
	SpanKindClient   SpanKind = 3
)

// Config controls optional OTLP/HTTP JSON trace export.
// Enabled defaults to false (off).
type Config struct {
	Enabled        bool              `json:"enabled" yaml:"enabled"`
	Endpoint       string            `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`
	PublicKey      string            `json:"public_key,omitempty" yaml:"public_key,omitempty"`
	SecretKey      string            `json:"secret_key,omitempty" yaml:"secret_key,omitempty"`
	ProjectID      string            `json:"project_id,omitempty" yaml:"project_id,omitempty"`
	Headers        map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	ServiceName    string            `json:"service_name,omitempty" yaml:"service_name,omitempty"`
	CaptureContent bool              `json:"capture_content,omitempty" yaml:"capture_content,omitempty"`
}

// ConfigFromEnv populates missing Config fields from standard OTLP / Langfuse
// environment variables while preserving strict default-off behavior.
func ConfigFromEnv(base Config) Config {
	cfg := base
	if !cfg.Enabled {
		if v := strings.TrimSpace(os.Getenv("DEERFLOW_OTEL_ENABLED")); v != "" {
			cfg.Enabled = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
		}
	}
	if !cfg.Enabled {
		return cfg
	}
	if strings.TrimSpace(cfg.PublicKey) == "" {
		cfg.PublicKey = strings.TrimSpace(os.Getenv("LANGFUSE_PUBLIC_KEY"))
	}
	if strings.TrimSpace(cfg.SecretKey) == "" {
		cfg.SecretKey = strings.TrimSpace(os.Getenv("LANGFUSE_SECRET_KEY"))
	}
	if strings.TrimSpace(cfg.ProjectID) == "" {
		cfg.ProjectID = strings.TrimSpace(os.Getenv("LANGFUSE_PROJECT_ID"))
	}
	if strings.TrimSpace(cfg.Endpoint) == "" {
		switch {
		case strings.TrimSpace(os.Getenv("DEERFLOW_OTEL_ENDPOINT")) != "":
			cfg.Endpoint = strings.TrimSpace(os.Getenv("DEERFLOW_OTEL_ENDPOINT"))
		case strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")) != "":
			cfg.Endpoint = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
		case strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) != "":
			cfg.Endpoint = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
		case strings.TrimSpace(os.Getenv("LANGFUSE_HOST")) != "":
			cfg.Endpoint = strings.TrimRight(strings.TrimSpace(os.Getenv("LANGFUSE_HOST")), "/") + "/api/public/otel"
		case strings.TrimSpace(os.Getenv("LANGFUSE_BASE_URL")) != "":
			cfg.Endpoint = strings.TrimRight(strings.TrimSpace(os.Getenv("LANGFUSE_BASE_URL")), "/") + "/api/public/otel"
		}
	}
	if !cfg.CaptureContent {
		if v := strings.TrimSpace(os.Getenv("DEERFLOW_OTEL_CAPTURE_CONTENT")); v != "" {
			cfg.CaptureContent = strings.EqualFold(v, "true") || v == "1"
		}
	}
	if strings.TrimSpace(cfg.ServiceName) == "" {
		if v := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")); v != "" {
			cfg.ServiceName = v
		} else {
			cfg.ServiceName = "deerflow-harness"
		}
	}
	return cfg
}

// TraceContext identifies an active W3C Trace Context span.
type TraceContext struct {
	TraceID string
	SpanID  string
	Sampled bool
}

// ParseTraceparent parses a W3C traceparent header (`00-<32hex>-<16hex>-<2hex>`).
func ParseTraceparent(header string) (TraceContext, bool) {
	parts := strings.Split(strings.TrimSpace(header), "-")
	if len(parts) != 4 || len(parts[0]) != 2 || len(parts[1]) != 32 || len(parts[2]) != 16 || len(parts[3]) != 2 {
		return TraceContext{}, false
	}
	if parts[0] == "ff" {
		return TraceContext{}, false
	}
	if !isHexNonZero(parts[1]) || !isHexNonZero(parts[2]) {
		return TraceContext{}, false
	}
	flags, err := hex.DecodeString(parts[3])
	if err != nil || len(flags) != 1 {
		return TraceContext{}, false
	}
	return TraceContext{
		TraceID: strings.ToLower(parts[1]),
		SpanID:  strings.ToLower(parts[2]),
		Sampled: flags[0]&0x01 == 0x01,
	}, true
}

// FormatTraceparent formats a W3C traceparent header.
func FormatTraceparent(tc TraceContext) string {
	flag := "00"
	if tc.Sampled {
		flag = "01"
	}
	return fmt.Sprintf("00-%s-%s-%s", tc.TraceID, tc.SpanID, flag)
}

func isHexNonZero(s string) bool {
	allZero := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
		if c != '0' {
			allZero = false
		}
	}
	return !allZero
}

type traceContextKey struct{}

// ContextWithTraceparent attaches a parsed W3C traceparent to ctx.
// Invalid headers are silently ignored.
func ContextWithTraceparent(ctx context.Context, header string) context.Context {
	if tc, ok := ParseTraceparent(header); ok {
		return context.WithValue(ctx, traceContextKey{}, tc)
	}
	return ctx
}

// TraceContextFrom extracts the current TraceContext from ctx, if any.
func TraceContextFrom(ctx context.Context) (TraceContext, bool) {
	if ctx == nil {
		return TraceContext{}, false
	}
	tc, ok := ctx.Value(traceContextKey{}).(TraceContext)
	return tc, ok
}

// TraceparentFrom returns the W3C traceparent header for the active span in ctx.
func TraceparentFrom(ctx context.Context) string {
	if tc, ok := TraceContextFrom(ctx); ok {
		return FormatTraceparent(tc)
	}
	return ""
}

// Attr is a key-value span attribute.
type Attr struct {
	Key   string
	Value any
}

// String creates a string attribute.
func String(k, v string) Attr { return Attr{Key: k, Value: v} }

// Int64 creates an int64 attribute.
func Int64(k string, v int64) Attr { return Attr{Key: k, Value: v} }

// Bool creates a boolean attribute.
func Bool(k string, v bool) Attr { return Attr{Key: k, Value: v} }

// Span represents an active OpenTelemetry span. All methods are nil-safe.
type Span struct {
	tracer    *Tracer
	tc        TraceContext
	parentID  string
	name      string
	kind      SpanKind
	startTime time.Time

	mu      sync.Mutex
	attrs   []Attr
	errMsg  string
	hasErr  bool
	ended   bool
}

// SetAttr attaches an attribute to the span. Nil-safe.
func (s *Span) SetAttr(attr Attr) {
	if s == nil || attr.Key == "" {
		return
	}
	s.mu.Lock()
	if !s.ended {
		s.attrs = append(s.attrs, attr)
	}
	s.mu.Unlock()
}

// SetAttrs attaches multiple attributes to the span. Nil-safe.
func (s *Span) SetAttrs(attrs ...Attr) {
	if s == nil || len(attrs) == 0 {
		return
	}
	s.mu.Lock()
	if !s.ended {
		for _, a := range attrs {
			if a.Key != "" {
				s.attrs = append(s.attrs, a)
			}
		}
	}
	s.mu.Unlock()
}

// SetContent attaches sensitive prompt/tool content only when CaptureContent is
// enabled on the tracer, always masking known secrets and capping length.
func (s *Span) SetContent(key, text string) {
	if s == nil || s.tracer == nil || !s.tracer.captureContent || text == "" {
		return
	}
	masked := secrets.Mask(text)
	const maxCapturedBytes = 16 * 1024
	if len(masked) > maxCapturedBytes {
		masked = masked[:maxCapturedBytes] + "...[truncated]"
	}
	s.SetAttr(String(key, masked))
}

// SetError marks the span as failed with a masked error message. Nil-safe.
func (s *Span) SetError(err error) {
	if s == nil || err == nil {
		return
	}
	s.mu.Lock()
	if !s.ended {
		s.hasErr = true
		s.errMsg = secrets.Mask(err.Error())
	}
	s.mu.Unlock()
}

// End finishes the span and enqueues it for async export. Nil-safe and idempotent.
func (s *Span) End() {
	if s == nil || s.tracer == nil {
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	rec := otlpSpan{
		TraceID:           s.tc.TraceID,
		SpanID:            s.tc.SpanID,
		ParentSpanID:      s.parentID,
		Name:              s.name,
		Kind:              int(s.kind),
		StartTimeUnixNano: strconv.FormatInt(s.startTime.UnixNano(), 10),
		EndTimeUnixNano:   strconv.FormatInt(time.Now().UTC().UnixNano(), 10),
		Attributes:        encodeAttrs(s.attrs),
	}
	if s.hasErr {
		rec.Status = &otlpStatus{Code: 2, Message: s.errMsg}
	} else {
		rec.Status = &otlpStatus{Code: 1}
	}
	s.mu.Unlock()
	s.tracer.enqueue(rec)
}

// Tracer manages batched OTLP/HTTP JSON span export.
type Tracer struct {
	tracesURL      string
	serviceName    string
	headers        map[string]string
	captureContent bool
	client         *http.Client

	ch      chan otlpSpan
	done    chan struct{}
	stop    chan struct{}
	stopped atomic.Bool
}

var globalTracer atomic.Pointer[Tracer]

// Enabled reports whether global telemetry export is currently active.
func Enabled() bool {
	return globalTracer.Load() != nil
}

// CaptureContent reports whether content capture is enabled on the active tracer.
func CaptureContent() bool {
	t := globalTracer.Load()
	return t != nil && t.captureContent
}

// Init configures the process-global tracer. When cfg.Enabled is false (or
// endpoint is empty), telemetry remains disabled with zero background work.
func Init(cfg Config) (*Tracer, error) {
	cfg = ConfigFromEnv(cfg)
	if !cfg.Enabled || strings.TrimSpace(cfg.Endpoint) == "" {
		if prev := globalTracer.Swap(nil); prev != nil {
			_ = prev.Shutdown(context.Background())
		}
		return nil, nil
	}
	t, err := NewTracer(cfg, nil)
	if err != nil {
		return nil, err
	}
	if prev := globalTracer.Swap(t); prev != nil {
		_ = prev.Shutdown(context.Background())
	}
	return t, nil
}

// Shutdown flushes and stops the process-global tracer, if active.
func Shutdown(ctx context.Context) error {
	prev := globalTracer.Swap(nil)
	if prev == nil {
		return nil
	}
	return prev.Shutdown(ctx)
}

// NewTracer constructs an OTLP/HTTP JSON tracer instance.
func NewTracer(cfg Config, client *http.Client) (*Tracer, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		return nil, fmt.Errorf("telemetry endpoint is required when enabled")
	}
	tracesURL := strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(tracesURL, "/v1/traces") {
		tracesURL += "/v1/traces"
	}
	headers := make(map[string]string, len(cfg.Headers)+3)
	maps.Copy(headers, cfg.Headers)
	if cfg.PublicKey != "" && cfg.SecretKey != "" {
		if _, exists := headers["Authorization"]; !exists {
			token := base64.StdEncoding.EncodeToString([]byte(cfg.PublicKey + ":" + cfg.SecretKey))
			headers["Authorization"] = "Basic " + token
		}
		if _, exists := headers["x-langfuse-ingestion-version"]; !exists {
			headers["x-langfuse-ingestion-version"] = "4"
		}
	}
	if cfg.ProjectID != "" {
		if _, exists := headers["langfuse-project-id"]; !exists {
			headers["langfuse-project-id"] = cfg.ProjectID
		}
	}
	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName == "" {
		serviceName = "deerflow-harness"
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	t := &Tracer{
		tracesURL:      tracesURL,
		serviceName:    serviceName,
		headers:        headers,
		captureContent: cfg.CaptureContent,
		client:         client,
		ch:             make(chan otlpSpan, 2048),
		done:           make(chan struct{}),
		stop:           make(chan struct{}),
	}
	go t.loop()
	return t, nil
}

// StartSpan starts a child span using the process-global tracer.
// When telemetry is disabled, it returns (ctx, nil) immediately.
func StartSpan(ctx context.Context, name string, kind SpanKind, attrs ...Attr) (context.Context, *Span) {
	t := globalTracer.Load()
	if t == nil {
		return ctx, nil
	}
	return t.StartSpan(ctx, name, kind, attrs...)
}

// StartSpan starts a child span on this Tracer.
func (t *Tracer) StartSpan(ctx context.Context, name string, kind SpanKind, attrs ...Attr) (context.Context, *Span) {
	if t == nil || t.stopped.Load() {
		return ctx, nil
	}
	var traceID, parentID string
	if parent, ok := TraceContextFrom(ctx); ok {
		traceID = parent.TraceID
		parentID = parent.SpanID
	} else {
		traceID = randomHex(16)
	}
	tc := TraceContext{
		TraceID: traceID,
		SpanID:  randomHex(8),
		Sampled: true,
	}
	span := &Span{
		tracer:    t,
		tc:        tc,
		parentID:  parentID,
		name:      name,
		kind:      kind,
		startTime: time.Now().UTC(),
		attrs:     append([]Attr(nil), attrs...),
	}
	return context.WithValue(ctx, traceContextKey{}, tc), span
}

func (t *Tracer) enqueue(span otlpSpan) {
	if t == nil || t.stopped.Load() {
		return
	}
	select {
	case t.ch <- span:
	default:
		// Never block agent execution when telemetry collector is slow/unreachable.
	}
}

// Shutdown flushes queued spans and stops the background worker.
func (t *Tracer) Shutdown(ctx context.Context) error {
	if t == nil || !t.stopped.CompareAndSwap(false, true) {
		return nil
	}
	close(t.stop)
	select {
	case <-t.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *Tracer) loop() {
	defer close(t.done)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	const maxBatch = 64
	batch := make([]otlpSpan, 0, maxBatch)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		t.export(batch)
		batch = batch[:0]
	}
	for {
		select {
		case span := <-t.ch:
			batch = append(batch, span)
			if len(batch) >= maxBatch {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-t.stop:
			for {
				select {
				case span := <-t.ch:
					batch = append(batch, span)
					if len(batch) >= maxBatch {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

func (t *Tracer) export(spans []otlpSpan) {
	payload := otlpExportRequest{
		ResourceSpans: []otlpResourceSpans{{
			Resource: otlpResource{
				Attributes: encodeAttrs([]Attr{String("service.name", t.serviceName)}),
			},
			ScopeSpans: []otlpScopeSpans{{
				Scope: otlpScope{Name: "deerflow.go-harness", Version: "1.0.0"},
				Spans: spans,
			}},
		}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	req, err := http.NewRequest(http.MethodPost, t.tracesURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

func randomHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

type otlpExportRequest struct {
	ResourceSpans []otlpResourceSpans `json:"resourceSpans"`
}

type otlpResourceSpans struct {
	Resource   otlpResource     `json:"resource"`
	ScopeSpans []otlpScopeSpans `json:"scopeSpans"`
}

type otlpResource struct {
	Attributes []otlpKeyValue `json:"attributes,omitempty"`
}

type otlpScopeSpans struct {
	Scope otlpScope  `json:"scope"`
	Spans []otlpSpan `json:"spans"`
}

type otlpScope struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

type otlpSpan struct {
	TraceID           string         `json:"traceId"`
	SpanID            string         `json:"spanId"`
	ParentSpanID      string         `json:"parentSpanId,omitempty"`
	Name              string         `json:"name"`
	Kind              int            `json:"kind"`
	StartTimeUnixNano string         `json:"startTimeUnixNano"`
	EndTimeUnixNano   string         `json:"endTimeUnixNano"`
	Attributes        []otlpKeyValue `json:"attributes,omitempty"`
	Status            *otlpStatus    `json:"status,omitempty"`
}

type otlpStatus struct {
	Message string `json:"message,omitempty"`
	Code    int    `json:"code"`
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	StringValue *string `json:"stringValue,omitempty"`
	IntValue    *string `json:"intValue,omitempty"`
	BoolValue   *bool   `json:"boolValue,omitempty"`
}

func encodeAttrs(attrs []Attr) []otlpKeyValue {
	if len(attrs) == 0 {
		return nil
	}
	out := make([]otlpKeyValue, 0, len(attrs))
	for _, a := range attrs {
		switch v := a.Value.(type) {
		case string:
			s := v
			out = append(out, otlpKeyValue{Key: a.Key, Value: otlpAnyValue{StringValue: &s}})
		case int:
			s := strconv.Itoa(v)
			out = append(out, otlpKeyValue{Key: a.Key, Value: otlpAnyValue{IntValue: &s}})
		case int64:
			s := strconv.FormatInt(v, 10)
			out = append(out, otlpKeyValue{Key: a.Key, Value: otlpAnyValue{IntValue: &s}})
		case bool:
			b := v
			out = append(out, otlpKeyValue{Key: a.Key, Value: otlpAnyValue{BoolValue: &b}})
		default:
			s := fmt.Sprint(v)
			out = append(out, otlpKeyValue{Key: a.Key, Value: otlpAnyValue{StringValue: &s}})
		}
	}
	return out
}
