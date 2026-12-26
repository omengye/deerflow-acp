package eino

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestModelStreamExactRepetition(t *testing.T) {
	var g streamRepeats
	// Interleaved, fragmented calls do not share tails or count UTF-8 bytes as characters.
	for i := 0; i < 2; i++ {
		if err := g.tool(i, "id", strings.Repeat("代码", toolRepeatChars/4)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < toolRepeatChars/2-1; i++ {
		if err := g.tool(1, "", []string{"代", "码"}[i%2]); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.tool(1, "", "码"); !errors.Is(err, harness.StopToolInputLoop) {
		t.Fatalf("unicode tail: %v", err)
	}
	if err := g.tool(0, "changed", strings.Repeat("代码", toolRepeatChars/4)); err != nil {
		t.Fatal(err)
	}
	var code strings.Builder
	for i := 0; i < 8000; i++ {
		fmt.Fprintf(&code, "case %d: return %d\n", i, i*7)
	}
	if err := g.tool(3, "legit", code.String()); err != nil {
		t.Fatalf("valid code: %v", err)
	}
	if len(g.tools[3].tail.data) > toolRepeatChars+toolCheckStep {
		t.Fatal("unbounded suffix")
	}
	for i := 0; i < 200; i++ {
		_ = g.tool(i, "", "x")
	}
	if len(g.tools) != maxGuardedCalls {
		t.Fatal("unbounded identities")
	}
	var final streamRepeats
	if err := final.tool(1, "", `{"value":"`+strings.Repeat("xy", toolRepeatChars/2)); err != nil {
		t.Fatal(err)
	}
	if err := final.finish(); !errors.Is(err, harness.StopToolInputLoop) {
		t.Fatalf("missed partial stride: %v", err)
	}
}

func TestModelStreamIndexlessInterleavedTools(t *testing.T) {
	var g streamRepeats
	for i := 0; i < 32; i++ {
		id := []string{"one", "two"}[i%2]
		err := g.calls([]schema.ToolCall{{ID: id, Function: schema.FunctionCall{Arguments: strings.Repeat(id[:1], 1024)}}})
		if i < 30 && err != nil {
			t.Fatal(err)
		}
		if i >= 30 && !errors.Is(err, harness.StopToolInputLoop) {
			t.Fatalf("lost %s", id)
		}
	}
}

func TestModelStreamReasoningRepetition(t *testing.T) {
	var g streamRepeats
	if err := g.reason(strings.Repeat("a", reasoningRepeatBytes-1)); err != nil {
		t.Fatal(err)
	}
	if err := g.finish(); err != nil {
		t.Fatalf("early stop: %v", err)
	}
	if err := g.reason("a"); err != nil {
		t.Fatal(err)
	}
	if err := g.finish(); !errors.Is(err, harness.StopReasoningLoop) {
		t.Fatal(err)
	}
	g = streamRepeats{}
	var paragraph strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&paragraph, "line %d\n", i)
	}
	if err := g.reason(strings.Repeat(paragraph.String(), 3)); err != nil {
		t.Fatal(err)
	}
	if err := g.finish(); err != nil {
		t.Fatalf("three copies: %v", err)
	}
	if err := g.reason(paragraph.String()); err != nil && !errors.Is(err, harness.StopReasoningLoop) {
		t.Fatal(err)
	}
	if err := g.finish(); !errors.Is(err, harness.StopReasoningLoop) {
		t.Fatalf("long period: %v", err)
	}
	g = streamRepeats{}
	if err := g.reason(strings.Repeat("ab", 100000)); !errors.Is(err, harness.StopReasoningLoop) {
		t.Fatalf("single large delta: %v", err)
	}
	if len(g.reasoning.data) > reasoningWindow+reasoningCheckStep {
		t.Fatal("reasoning window grew without bound")
	}
}

func TestModelStreamFinalOnlyAndSwitches(t *testing.T) {
	msg := &schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "final", Function: schema.FunctionCall{Arguments: `{"x":"` + strings.Repeat("xy", 10000) + `"}`}}}}
	s := &modelStream{attempt: &modelAttempt{}, policy: streamPolicy{toolGuard: true}}
	if err := s.responsesFinal(msg); !errors.Is(err, harness.StopToolInputLoop) {
		t.Fatalf("final-only tool bypassed guard: %v", err)
	}
	s = &modelStream{attempt: &modelAttempt{}}
	if err := s.responsesFinal(msg); err != nil {
		t.Fatalf("disabled guard: %v", err)
	}
	msg.ReasoningContent = strings.Repeat("x", 8000)
	sr := s.chatStream(schema.StreamReaderFromArray([]*schema.Message{msg}))
	defer sr.Close()
	if got, err := sr.Recv(); err != nil || got != msg {
		t.Fatalf("disabled guards changed output: %v", err)
	}
}

func TestModelStreamWatchdogTransitions(t *testing.T) {
	for _, mode := range []string{"first", "active", "keepalives", "lost", "quiet", "disabled", "closed", "parent"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				policy := streamPolicy{first: time.Minute, progress: 20 * time.Second, heartbeat: 10 * time.Second}
				if mode == "disabled" {
					policy = streamPolicy{}
				}
				ctx, cancel := context.WithCancelCause(t.Context())
				s := &modelStream{policy: policy, attempt: &modelAttempt{}}
				s.start(cancel)
				defer s.finish(nil)
				check := func(after time.Duration, want error) {
					t.Helper()
					time.Sleep(after)
					synctest.Wait()
					if got := context.Cause(ctx); !errors.Is(got, want) {
						t.Fatalf("after %s: got %v want %v", after, got, want)
					}
				}
				switch mode {
				case "first":
					check(time.Minute, harness.StopFirstTokenTimeout)
				case "active":
					check(50*time.Second, nil)
					s.progress()
					check(19*time.Second, nil)
					s.progress()
					check(20*time.Second, harness.StopProgressTimeout)
				case "keepalives":
					for i := 0; i < 11; i++ {
						s.traffic(true)
						check(5*time.Second, nil)
					}
					if s.attempt.first.Load() != nil {
						t.Fatal("heartbeat counted as output")
					}
					s.traffic(true)
					check(5*time.Second, harness.StopFirstTokenTimeout)
				case "lost":
					s.traffic(true)
					check(9*time.Second, nil)
					s.traffic(false)
					check(10*time.Second, harness.StopHeartbeatTimeout)
				case "quiet":
					s.traffic(false)
					check(50*time.Second, nil)
				case "disabled":
					s.progress()
					s.traffic(true)
					check(time.Hour, nil)
				case "closed":
					s.finish(nil)
					check(time.Hour, context.Canceled)
				case "parent":
					cancel(context.DeadlineExceeded)
					check(time.Hour, context.DeadlineExceeded)
				}
			})
		})
	}
}

func TestModelStreamControlsAndTiming(t *testing.T) {
	t.Setenv("DEERFLOW_MODEL_FIRST_TOKEN_TIMEOUT", "0")
	t.Setenv("DEERFLOW_MODEL_PROGRESS_TIMEOUT", "35s")
	t.Setenv("DEERFLOW_MODEL_HEARTBEAT_TIMEOUT", "0s")
	t.Setenv("DEERFLOW_MODEL_TOOL_INPUT_GUARD", "off")
	t.Setenv("DEERFLOW_MODEL_REASONING_GUARD", "false")
	p, err := modelStreamPolicy()
	if err != nil || p != (streamPolicy{progress: 35 * time.Second}) {
		t.Fatalf("policy=%+v err=%v", p, err)
	}
	t.Setenv("DEERFLOW_MODEL_FIRST_TOKEN_TIMEOUT", "-5s")
	if _, err := modelStreamPolicy(); err == nil {
		t.Fatal("negative duration accepted")
	}
	if effectiveMessage(&schema.Message{Role: schema.Assistant, ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 20}}}) || !effectiveMessage(&schema.Message{ReasoningContent: "x"}) {
		t.Fatal("incorrect TTFT qualification")
	}
	a := &modelAttempt{number: 2}
	ctx := context.WithValue(t.Context(), modelAttemptKey{}, a)
	start := time.Now()
	first := start.Add(15 * time.Millisecond)
	a.first.Store(&first)
	r := &modelReservation{startedAt: start, known: true, usage: harness.Usage{InputTokens: 10, OutputTokens: 2}}
	timing := func() *harness.ModelTiming { return r.timing(ctx, start.Add(40*time.Millisecond), "completed") }
	x := timing()
	if x.CacheHitRatio != nil || x.CachedTokens != nil || x.UncachedTokens != nil || x.FirstTokenMS == nil || *x.FirstTokenMS != 15 || x.DurationMS != 40 || x.RequestAttempt != 2 {
		t.Fatalf("timing=%+v", x)
	}
	a.reportCache(0)
	if x = timing(); x.CacheHitRatio == nil || *x.CacheHitRatio != 0 || *x.UncachedTokens != 10 {
		t.Fatalf("zero=%+v", x)
	}
	r.usage.CachedTokens = 11
	if timing().CacheHitRatio != nil {
		t.Fatal("inconsistent cache count accepted")
	}
	r.known = false
	if !timing().Estimated || timing().CacheHitRatio != nil {
		t.Fatal("estimated data advertised as reported")
	}
}
