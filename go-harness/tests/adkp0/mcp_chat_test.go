package adkp0

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Record the wire format independently from the ADK session and callbacks.
// A permissive mock returning "done" is no evidence of a valid tool transcript.
type chatRequest struct {
	Stream   bool
	Tools    []struct{ Function struct{ Name string } }
	Messages []struct {
		Role    string
		Content json.RawMessage
		Call    string                `json:"tool_call_id"`
		Calls   []struct{ ID string } `json:"tool_calls"`
	}
}

type mcpChat struct {
	mu       sync.Mutex
	requests []chatRequest
}

func (p *mcpChat) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func (p *mcpChat) serve(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Stream || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected model request: %v stream=%t path=%s", err, req.Stream, r.URL.Path)
			http.Error(w, "invalid request", 400)
			return
		}
		p.mu.Lock()
		p.requests = append(p.requests, req)
		n := len(p.requests)
		p.mu.Unlock()
		if n > 2 {
			http.Error(w, "unexpected replay", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta string, finish string) {
			fmt.Fprintf(w, `data: {"id":"resp%d","object":"chat.completion.chunk","model":"local","created":1234,"choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", n, delta, finish)
			w.(http.Flusher).Flush()
		}
		if n == 1 {
			send(`{"role":"assistant"}`, "null")
			for i, name := range []string{"a", "b", "c"} {
				send(fmt.Sprintf(`{"tool_calls":[{"index":%d,"id":"call_%s","type":"function","function":{"name":"fixture_%s","arguments":"{}"}}]}`, i, name, name), "null")
			}
			send("{}", `"tool_calls"`)
		} else {
			send(`{"role":"assistant","content":"done"}`, "null")
			send("{}", `"stop"`)
		}
		fmt.Fprintf(w, `data: {"id":"resp%d","object":"chat.completion.chunk","model":"local","created":1234,"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`+"\n\ndata: [DONE]\n\n", n)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

func (p *mcpChat) check(t *testing.T, allow bool) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) != 2 {
		t.Fatalf("model calls=%d want 2", len(p.requests))
	}
	expected := []string{"call_a", "call_b", "call_c"}
	for i, req := range p.requests {
		var tools, calls, results []string
		prompts := 0
		for _, tool := range req.Tools {
			tools = append(tools, tool.Function.Name)
		}
		slices.Sort(tools)
		if !slices.Equal(tools, []string{"fixture_a", "fixture_b", "fixture_c"}) {
			t.Errorf("tool inventory request %d: %v", i, tools)
		}
		for _, msg := range req.Messages {
			if msg.Role == "user" && strings.Contains(string(msg.Content), "run ABC") {
				prompts++
			}
			for _, call := range msg.Calls {
				calls = append(calls, call.ID)
			}
			if msg.Role != "tool" {
				continue
			}
			results = append(results, msg.Call)
			receipt := "receipt-" + strings.TrimPrefix(msg.Call, "call_")
			wantReceipt := allow || msg.Call != "call_b"
			if strings.Contains(string(msg.Content), receipt) != wantReceipt || (!wantReceipt && !strings.Contains(strings.ToLower(string(msg.Content)), "reject")) {
				t.Errorf("GAP: unexpected tool result %s: %s", msg.Call, msg.Content)
			}
		}
		if prompts != 1 {
			t.Errorf("user prompt count=%d", prompts)
		}
		if i == 0 && (len(calls)+len(results) > 0) {
			t.Error("unexpected preexisting history")
		}
		if i == 1 {
			t.Logf("second model request: calls=%v results=%v user_prompts=%d", calls, results, prompts)
			if !slices.Equal(calls, expected) || !slices.Equal(results, expected) {
				t.Errorf("GAP: want exactly one ordered call/result pair per invocation, got %v / %v", calls, results)
			}
		}
	}
}
