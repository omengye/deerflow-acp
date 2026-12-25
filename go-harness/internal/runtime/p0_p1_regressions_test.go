package runtime

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

func TestStoppedToolRecoveryIncludesBudgetExhaustedRuns(t *testing.T) {
	for _, stopReason := range []string{"max_turn_requests", "max_tokens"} {
		t.Run(stopReason, func(t *testing.T) {
			ctx := context.Background()
			s, req := receiptFixture(t)
			if err := s.Store.Finish(ctx, req.RunID, stopReason, nil); err != nil {
				t.Fatal(err)
			}
			marked, err := stoppedToolRecoveryContext(ctx, s.Store.db, req.Session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !interaction.HasStoppedToolRecovery(marked) {
				t.Fatalf("expected stoppedToolRecoveryContext enabled for %s", stopReason)
			}
		})
	}
}

func TestPermissionAuditFindsBackgroundIntentCommand(t *testing.T) {
	ctx := context.Background()
	s, req := receiptFixture(t)
	if err := s.Store.Finish(ctx, req.RunID, "end_turn", nil); err != nil {
		t.Fatal(err)
	}
	taskID := req.RunID
	callID := "bg-call-1"
	perm := harness.PermissionRequest{
		ID:             taskID + "/" + callID,
		SessionID:      req.Session.ID,
		RunID:          taskID,
		ToolCallID:     callID,
		ToolName:       "bash",
		TrustedBuiltin: true,
		Arguments:      json.RawMessage(`{"command":"git status"}`),
	}
	encoded, err := encodeExecutionPermission(perm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS harness_background_permission_intents (id TEXT PRIMARY KEY, task_id TEXT NOT NULL, tool_call_id TEXT NOT NULL, version INTEGER NOT NULL, state TEXT NOT NULL, request BLOB NOT NULL, descriptor BLOB NOT NULL)`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.db.ExecContext(ctx,
		`INSERT INTO harness_background_permission_intents(id,task_id,tool_call_id,version,state,request,descriptor) VALUES(?,?,?,1,'decided',?,?)`,
		perm.ID, taskID, callID, encoded, []byte(`{}`),
	); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().UnixMilli()
	res, err := s.Store.db.ExecContext(ctx,
		`INSERT INTO harness_permission_audit_logs(run_id,call_id,source,channel,at_ms,tool,mode,route,rule_id,decision,grant_kind,grant_state,outcome,failure,review,scripts,verified,indirect)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		taskID, callID, "background", "", now, "bash", "auto", "ai_review", "", "allow", "once", "consumed", "succeeded", "", nil, 0, 0, 0,
	)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.Store.PermissionAuditCommand(ctx, seq, harness.PermissionAuditPolicy{Days: 7, MaxRecords: 1000})
	if err != nil {
		t.Fatalf("PermissionAuditCommand: %v", err)
	}
	if view.Status != "available" || view.Text != "git status" {
		t.Fatalf("unexpected background command view: %+v", view)
	}
}
