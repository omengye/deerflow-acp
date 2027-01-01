package hosttools

import (
	"context"
	"slices"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestTodosPublishOnlyAuthorizedLeadPlan(t *testing.T) {
	req := harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session", CWD: t.TempDir()}}
	for _, decision := range []harness.PermissionDecision{harness.AllowOnce, harness.RejectOnce} {
		t.Run(string(decision), func(t *testing.T) {
			var plans []harness.RunEvent
			asked := 0
			s, err := New(t.Context(), Config{Request: req, PermissionMode: harness.PermissionModeAsk, Permission: func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
				if p.ToolName != "write_todos" || !p.TrustedBuiltin || p.ToolCallID != "call" || len(plans) != 0 {
					t.Errorf("unexpected approval: %+v", p)
				}
				asked++
				return decision, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err = s.AddTodos(func(_ context.Context, e harness.RunEvent) error {
				plans = append(plans, e)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			args := map[string]any{"todos": []any{map[string]any{"content": "Inspect", "activeForm": "Inspecting", "status": "in_progress"}, map[string]any{"content": "Report", "status": "pending"}}}
			events, _ := runWithGuard(t, s, "write_todos", args)
			if asked != 1 {
				t.Fatalf("approvals=%d", asked)
			}
			if decision == harness.RejectOnce {
				if len(plans) != 0 || slices.Contains(events, "tool_execute:in_progress") || !slices.Contains(events, "tool_end:failed") {
					t.Fatalf("denied plan=%+v events=%+v", plans, events)
				}
				return
			}
			want := []harness.PlanEntry{{Content: "Inspect", Status: "in_progress", Priority: "medium"}, {Content: "Report", Status: "pending", Priority: "medium"}}
			if len(plans) != 1 || plans[0].SessionID != req.Session.ID || plans[0].RunID != req.RunID || plans[0].Kind != "plan_update" || !slices.Equal(plans[0].Plan, want) || !slices.Contains(events, "tool_end:completed") {
				t.Fatalf("plan=%+v events=%+v", plans, events)
			}
		})
	}
	for _, cfg := range []Config{{Request: req, Delegated: true}, {Request: req, Policy: harness.ToolPolicy{Denylist: []string{"write_todos"}}}} {
		s, err := New(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.AddTodos(nil); err != nil || s.local["write_todos"] != nil {
			t.Fatalf("unexpected plan exposure %v", err)
		}
	}
}
