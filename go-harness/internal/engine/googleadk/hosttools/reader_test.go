package hosttools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/tools"
)

type chunkReader struct {
	harness.AttachmentReader
	harness.ToolOutputStore
	calls int
}

func (r *chunkReader) ReadAttachment(_ context.Context, session harness.Session, id string, offset int64, size int) (harness.ToolOutputChunk, error) {
	if id != "opaque" || session.ID != "session" || offset != 0 || size != 0 {
		return harness.ToolOutputChunk{}, harness.ErrInvalidInput
	}
	r.calls++
	return harness.ToolOutputChunk{Text: "first page"}, nil
}

func (r *chunkReader) ReadToolOutput(ctx context.Context, session harness.Session, id string, offset int64, size int) (harness.ToolOutputChunk, error) {
	return r.ReadAttachment(ctx, session, id, offset, size)
}

// ADK validates the generated schema before invoking the host decoder.
// Both readers document an ID-only initial request and bounded defaults.
func TestChunkReadersAcceptIDOnly(t *testing.T) {
	for _, name := range []string{"read_attachment", "read_tool_output"} {
		t.Run(name, func(t *testing.T) {
			r := new(chunkReader)
			req := harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session", CWD: t.TempDir()}}
			items, err := tools.AttachmentTools(r, req.Session)
			if err != nil {
				t.Fatal(err)
			}
			s, err := New(t.Context(), Config{Request: req, Tools: items, ToolOutputStore: r, PermissionMode: harness.PermissionModeAuto, Permission: func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				return harness.AllowOnce, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			events, result := runWithGuard(t, s, name, map[string]any{"id": "opaque"})
			var got harness.ToolOutputChunk
			raw, _ := result["result"].(string)
			if r.calls != 1 || json.Unmarshal([]byte(raw), &got) != nil || got.Text != "first page" {
				t.Fatalf("calls=%d events=%v result=%v", r.calls, events, result)
			}
		})
	}
}
