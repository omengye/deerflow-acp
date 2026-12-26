package runtime

import (
	"context"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

func TestSteeringFenceAtReceiptTransition(t *testing.T) {
	f := newExecutionFixture(t)
	f.pending(t)
	ctx := context.WithValue(t.Context(), executionAttemptKey{}, &executionAttempt{lease: f.lease})
	ctx = interaction.WithSteeringFence(ctx)
	if _, err := f.s.db.ExecContext(ctx, `INSERT INTO harness_steering(session_id,run_id,request_id,expected_version,text,status,reason,created_at,updated_at) VALUES(?,?,?,1,?,'accepted','',?,?)`, f.req.Session.ID, f.req.RunID, "late", "stop before writing", timestamp(), timestamp()); err != nil {
		t.Fatal(err)
	}
	e := harness.RunEvent{SessionID: f.req.Session.ID, RunID: f.req.RunID, ToolCallID: "write", ToolName: "write_file", Status: "in_progress", Kind: "tool_execute"}
	if _, err := f.s.Append(ctx, e); err != interaction.ErrSteered {
		t.Fatalf("fence %v", err)
	}
	if r, err := readReceipt(ctx, f.s.db, e.SessionID, e.RunID, e.ToolCallID); err != nil || r.State != harness.ReceiptPending {
		t.Fatalf("incorrectly advanced %v %+v", err, r)
	}
	for _, kind := range []string{"subagent_start", "background_wait_start"} {
		e.Kind = kind
		e.PermissionTrace = &harness.PermissionTrace{Route: "builtin_safe"}
		if _, err := f.s.Append(ctx, e); err != interaction.ErrSteered {
			t.Fatalf("unfenced %s %v", kind, err)
		}
	}
}
