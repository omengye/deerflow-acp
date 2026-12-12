package acp

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"
)

func TestTurnTracksToolCallsAndIgnoresContentChunkNoise(t *testing.T) {
	turn := newTurn()

	// Start tool call with rawInput summary.
	turn.apply(json.RawMessage(`{
		"sessionUpdate": "tool_call",
		"toolCallId": "tc-1",
		"title": "read_file",
		"status": "pending",
		"rawInput": {"path": "docs/arch.md"}
	}`))
	calls, rev1 := turn.ToolCalls()
	if !turn.ToolsUsed() || len(calls) != 1 || rev1 != 1 {
		t.Fatalf("after tool_call: tools=%v len=%d rev=%d", turn.ToolsUsed(), len(calls), rev1)
	}
	if calls[0].Name != "read_file" || calls[0].Status != "pending" || calls[0].Summary != "docs/arch.md" || calls[0].StartedAt == nil {
		t.Fatalf("unexpected tool call: %+v", calls[0])
	}

	// Content chunk must not bump revision.
	turn.apply(json.RawMessage(`{
		"sessionUpdate": "tool_call_content_chunk",
		"toolCallId": "tc-1",
		"content": {"type": "content", "content": {"type": "text", "text": "chunk 1"}}
	}`))
	_, revChunk := turn.ToolCalls()
	if revChunk != rev1 {
		t.Fatalf("tool_call_content_chunk bumped rev from %d to %d", rev1, revChunk)
	}

	// Update status to completed without repeating title/rawInput.
	turn.apply(json.RawMessage(`{
		"sessionUpdate": "tool_call_update",
		"toolCallId": "tc-1",
		"status": "completed"
	}`))
	calls, rev2 := turn.ToolCalls()
	if rev2 != rev1+1 || calls[0].Name != "read_file" || calls[0].Summary != "docs/arch.md" || calls[0].Status != "completed" || calls[0].CompletedAt == nil {
		t.Fatalf("after completed update: rev=%d call=%+v", rev2, calls[0])
	}

	// Failed tool call with Bridge v2 qualified _meta receipt and content error.
	turn.apply(json.RawMessage(`{
		"sessionUpdate": "tool_call",
		"toolCallId": "tc-2",
		"title": "bash",
		"status": "in_progress",
		"rawInput": {"command": "go test ./..."}
	}`))
	turn.apply(json.RawMessage(`{
		"sessionUpdate": "tool_call_update",
		"toolCallId": "tc-2",
		"status": "failed",
		"content": [{"type": "content", "content": {"type": "text", "text": "permission denied\nfor bash"}}],
		"_meta": {"io.github.omengye.deerflow/extensions": {"receipt": {"state": "not_executed"}}}
	}`))
	calls, _ = turn.ToolCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 tool calls, got %d", len(calls))
	}
	if calls[1].Name != "bash" || calls[1].Status != "failed" || calls[1].ReceiptState != "not_executed" || calls[1].Error != "permission denied for bash" {
		t.Fatalf("unexpected failed call: %+v", calls[1])
	}
}

func TestRunSummaryReconstructsToolCallsFromHistory(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer c2sR.Close()
	defer c2sW.Close()
	defer s2cR.Close()
	defer s2cW.Close()

	started := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	finished := started.Add(1500 * time.Millisecond)

	go func() {
		dec := json.NewDecoder(c2sR)
		enc := json.NewEncoder(s2cW)
		for {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if dec.Decode(&req) != nil {
				return
			}
			switch req.Method {
			case "initialize":
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": 2,
						"capabilities":    map[string]any{"session": map[string]any{"mcp": map[string]any{"stdio": map[string]any{}}}},
						"_meta":           map[string]any{ExtensionsMetaKey: map[string]any{"historyMethod": HistoryListMethod}},
					},
				})
			case HistoryListMethod:
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"events": []map[string]any{
							{"sequence": 1, "runId": "r1", "kind": "text_delta", "text": "Checking files."},
							{"sequence": 2, "runId": "r1", "kind": "tool_start", "toolCallId": "c1", "toolName": "read_file", "status": "pending", "arguments": map[string]string{"path": "main.go"}},
							{"sequence": 3, "runId": "r1", "kind": "tool_execute", "toolCallId": "c1", "toolName": "read_file", "status": "in_progress"},
							{"sequence": 4, "runId": "r1", "kind": "tool_end", "toolCallId": "c1", "toolName": "read_file", "status": "completed", "receipt": map[string]any{"state": "completed", "createdAt": started, "updatedAt": finished}},
							{"sequence": 5, "runId": "r1", "kind": "tool_start", "toolCallId": "c2", "toolName": "write_file", "status": "pending", "arguments": map[string]string{"path": "out.txt"}},
							{"sequence": 6, "runId": "r1", "kind": "tool_end", "toolCallId": "c2", "toolName": "write_file", "status": "failed", "content": []map[string]string{{"type": "text", "text": "denied"}}, "receipt": map[string]any{"state": "not_executed", "error": "write rejected"}},
							{"sequence": 7, "runId": "r1", "kind": "text_delta", "text": "Done checking."},
						},
					},
				})
			}
		}
	}()

	client, err := Connect(context.Background(), s2cR, c2sW)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	answer, used, calls, err := client.RunSummary(context.Background(), "s1", "r1")
	if err != nil {
		t.Fatal(err)
	}
	if answer != "Done checking." || !used || len(calls) != 2 {
		t.Fatalf("RunSummary = (%q, %v, %+v)", answer, used, calls)
	}
	if calls[0].CallID != "c1" || calls[0].Name != "read_file" || calls[0].Status != "completed" || calls[0].Summary != "main.go" || calls[0].StartedAt == nil || calls[0].CompletedAt == nil {
		t.Fatalf("calls[0] = %+v", calls[0])
	}
	if calls[1].CallID != "c2" || calls[1].Status != "failed" || calls[1].ReceiptState != "not_executed" || calls[1].Error != "write rejected" {
		t.Fatalf("calls[1] = %+v", calls[1])
	}
}
