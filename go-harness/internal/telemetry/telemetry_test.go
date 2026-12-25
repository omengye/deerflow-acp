package telemetry

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDefaultOffIsNoop(t *testing.T) {
	t.Setenv("DEERFLOW_OTEL_ENABLED", "")
	tr, err := Init(Config{})
	if err != nil || tr != nil || Enabled() {
		t.Fatalf("expected disabled tracer, got tr=%v err=%v enabled=%v", tr, err, Enabled())
	}
	ctx, span := StartSpan(context.Background(), "test.op", SpanKindInternal, String("k", "v"))
	if span != nil {
		t.Fatal("expected nil span when disabled")
	}
	span.SetAttr(String("x", "y"))
	span.SetContent("gen_ai.prompt", "secret")
	span.SetError(errors.New("boom"))
	span.End()
	if TraceparentFrom(ctx) != "" {
		t.Fatal("disabled tracer emitted traceparent")
	}
}

func TestOTLPExportAndTraceparentPropagation(t *testing.T) {
	var mu sync.Mutex
	var gotAuth, gotVersion, gotPath string
	var gotReq otlpExportRequest
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotVersion = r.Header.Get("x-langfuse-ingestion-version")
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(nil)),
			Header:     make(http.Header),
		}, nil
	})}

	tr, err := NewTracer(Config{
		Enabled:     true,
		Endpoint:    "https://langfuse.example.test/api/public/otel",
		PublicKey:   "pk-lf-test",
		SecretKey:   "sk-lf-test",
		ServiceName: "deerflow-test",
	}, client)
	if err != nil || tr == nil {
		t.Fatalf("new tracer: %v", err)
	}
	if prev := globalTracer.Swap(tr); prev != nil {
		_ = prev.Shutdown(context.Background())
	}
	parentTP := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	ctx := ContextWithTraceparent(context.Background(), parentTP)
	ctx, root := StartSpan(ctx, "deerflow.run", SpanKindServer, String("session.id", "s1"))
	childCtx, child := StartSpan(ctx, "gen_ai.chat", SpanKindClient, Int64("gen_ai.usage.input_tokens", 120))
	child.SetContent("gen_ai.prompt", "must-not-capture-when-disabled")
	child.End()
	if childTP := TraceparentFrom(childCtx); !strings.HasPrefix(childTP, "00-4bf92f3577b34da6a3ce929d0e0e4736-") {
		t.Fatalf("unexpected child traceparent: %s", childTP)
	}
	root.End()

	if err := Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/api/public/otel/v1/traces" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-test:sk-lf-test"))
	if gotAuth != wantAuth || gotVersion != "4" {
		t.Fatalf("auth=%q version=%q", gotAuth, gotVersion)
	}
	if len(gotReq.ResourceSpans) != 1 || len(gotReq.ResourceSpans[0].ScopeSpans) != 1 {
		t.Fatalf("unexpected OTLP envelope: %+v", gotReq)
	}
	spans := gotReq.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 2 {
		t.Fatalf("expected 2 spans, got %d", len(spans))
	}
	for _, sp := range spans {
		if sp.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
			t.Fatalf("wrong trace id: %s", sp.TraceID)
		}
		for _, a := range sp.Attributes {
			if a.Key == "gen_ai.prompt" {
				t.Fatal("content was captured while CaptureContent=false")
			}
		}
	}
}
