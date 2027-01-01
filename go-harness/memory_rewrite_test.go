package deerflow

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"google.golang.org/genai"
)

type rewriteStub struct {
	calls   atomic.Int32
	wait    bool
	stopped chan bool
}

func (m *rewriteStub) Generate(ctx context.Context, req provider.TextRequest) (provider.TextResult, error) {
	if req.MaxOutputTokens != 64 || req.System == "" || req.User == "" || req.JSONSchema != nil {
		panic("unexpected memory rewrite request")
	}
	m.calls.Add(1)
	if m.wait {
		<-ctx.Done()
		m.stopped <- true
		return provider.TextResult{}, ctx.Err()
	}
	return provider.TextResult{Text: "deployment tooling", Finish: genai.FinishReasonStop}, nil
}
func TestRewriteSlowSuccessPausesAndRecovers(t *testing.T) {
	key := t.Name()
	ctx := t.Context()
	t.Cleanup(func() { observeRewrite(key, time.Now(), false) })
	for range 2 {
		work, cancel := context.WithTimeout(ctx, time.Second)
		reply := make(chan rewriteReply, 1)
		reply <- rewriteReply{text: "query", slow: true}
		a := &rewriteAttempt{work, cancel, reply, key}
		if a.wait(ctx) != "query" {
			t.Fatal("a usable slow response should still be used")
		}
	}
	if allowRewrite(key, time.Now()) || !allowRewrite(key, time.Now().Add(time.Minute)) {
		t.Fatal("missing temporary pause for slow calls")
	}
	observeRewrite(key, time.Now().Add(time.Minute), false)
	if !allowRewrite(key, time.Now()) {
		t.Fatal("successful retry did not reset speed gate")
	}
}
func TestRewriteTimeoutScopeAndMerge(t *testing.T) {
	ctx := t.Context()
	m := &rewriteStub{wait: true, stopped: make(chan bool, 2)}
	const query = "之前上线的环境是如何配置的"
	key := t.Name()
	observeRewrite(key, time.Now(), false)
	t.Cleanup(func() { observeRewrite(key, time.Now(), false) })
	for _, q := range []string{"", "x", "config/prod.yaml", "TASK-2333", "token=private", "精确查找历史", "mem-0123456789abcdef0123456789abcdef"} {
		if rewriteEligible(q) {
			t.Fatalf("exact lookup rewritten %q", q)
		}
	}
	for range 2 {
		start := time.Now()
		a := startRewrite(ctx, m, key, query, 20*time.Millisecond)
		if got := a.wait(ctx); got != "" || time.Since(start) > time.Second {
			t.Fatal(got)
		}
		select {
		case <-m.stopped:
		case <-time.After(time.Second):
			t.Fatal("timed out rewrite leaked")
		}
	}
	if startRewrite(ctx, m, key, query, time.Second) != nil || m.calls.Load() != 2 || !allowRewrite(key, time.Now().Add(time.Minute)) {
		t.Fatal("permanent or missing timeout backoff")
	}
	successful := startRewrite(ctx, &rewriteStub{}, key+"other", query, time.Second)
	if got := successful.wait(ctx); got != "deployment tooling" {
		t.Fatal(got)
	}
	original := []memorySnapshot{{Scope: harness.MemoryWorkspace, Revision: 3, Facts: []memorySnippet{{ID: "A"}}}, {Scope: harness.MemoryGlobal, Revision: 2}}
	alt := []memorySnapshot{{Scope: harness.MemoryWorkspace, Revision: 3, Facts: []memorySnippet{{ID: "A"}, {ID: "B"}}}, {Scope: harness.MemoryGlobal, Revision: 1, Facts: []memorySnippet{{ID: "forgotten"}}}}
	got := mergeRecall(original, alt, true)
	if len(got[0].Facts) != 2 || got[0].Facts[1].ID != "B" || len(got[1].Facts) != 0 {
		t.Fatal(got)
	}
}
