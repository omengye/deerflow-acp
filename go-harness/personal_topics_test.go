package deerflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Inspect the model wire request after a real read, compaction, and binding
// change. Both conversations use the same workspace and memory scope.
func TestPersonalHomeTopicModelIsolation(t *testing.T) {
	const preference = "User prefers concise Chinese answers"
	var calls, summaries, fresh atomic.Int32
	var sawRead atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream   bool
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Error("bad request", err)
			http.Error(w, "fixture", 400)
			return
		}
		body, _ := json.Marshal(req.Messages)
		wire := string(body)
		first := string(req.Messages[0].Content)
		switch {
		case req.Messages[0].Role == "system" && strings.Contains(first, "Write a compact factual handoff for continuing this conversation"):
			summaries.Add(1)
			skillToolResponse(w, req.Stream, "", "", "summary-marker-7291")
		case strings.Contains(wire, "fresh-topic-4812"):
			fresh.Add(1)
			for _, v := range []string{"temporary-7291", "private-tool-7291", "summary-marker-7291", "old-response-7291"} {
				if strings.Contains(wire, v) {
					t.Errorf("topic leaked %q", v)
				}
			}
			if !strings.Contains(wire, preference) {
				t.Error("workspace preference was lost")
			}
			skillToolResponse(w, req.Stream, "", "", "new reply")
		case calls.Add(1) == 1:
			skillToolResponse(w, req.Stream, "read_file", `{"path":"notes.txt"}`, "", "read-topic")
		default:
			if strings.Contains(wire, "private-tool-7291") {
				sawRead.Store(true)
			}
			skillToolResponse(w, req.Stream, "", "", "old-response-7291")
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	c, err := Open(ctx, Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: server.URL + "/v1",
		MemoryScope: harness.MemoryWorkspace, PermissionMode: harness.PermissionModeAuto,
		Compaction: harness.CompactionConfig{Enabled: true, ContextMessages: 6, ContextTokens: 32000, KeepRecentMessages: 2}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("private-tool-7291"), 0600); err != nil {
		t.Fatal(err)
	}
	start := func(rev int64) string {
		t.Helper()
		s := newAttachedBotTopic(t, ctx, c, dir, rev)
		return s.ID
	}
	send := func(id, text string) {
		t.Helper()
		res, err := c.Run(ctx, id, []harness.Content{{Type: "text", Text: text}}, nil, nil)
		if err != nil || res.StopReason != "end_turn" {
			t.Fatalf("send: %v %s", err, res.StopReason)
		}
	}
	a := start(0)
	if _, err = c.CreateMemoryFact(ctx, a, harness.MemoryWorkspace, harness.MemoryCandidate{Content: preference, Category: "preference", Confidence: .95}); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		send(a, "For this chat only use temporary-7291. Check my notes.")
	}
	if !sawRead.Load() || summaries.Load() == 0 {
		t.Fatalf("missing test precondition: tool=%t summaries=%d", sawRead.Load(), summaries.Load())
	}
	b := start(1)
	send(b, "fresh-topic-4812 Please use my answer style.")
	if fresh.Load() != 1 {
		t.Fatalf("fresh requests %d", fresh.Load())
	}
}

func newAttachedBotTopic(t *testing.T, ctx context.Context, c *Client, dir string, rev int64) harness.Session {
	t.Helper()
	h, err := c.service.NewPersonalTopic(ctx, dir, c.service.PermissionMode.DefaultApproval(), rev)
	if err != nil || h.Unused == nil || !*h.Unused {
		t.Fatalf("new topic %+v %v", h, err)
	}
	x, err := c.LoadSession(ctx, h.MainSessionID, dir, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	return x
}
