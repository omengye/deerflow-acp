package guard

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/model"
)

func TestForegroundRoleReservesBeforeRequest(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger, err := budget.New(db.DB(), budget.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = ledger.CreateRoot(t.Context(), budget.RootSpec{RootBudgetID: "root", RootRunID: "run", SessionID: "session", Limits: harness.DefaultBudgetLimits()}); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.Ledger = ledger
	cfg.Scope = budget.Scope{RootBudgetID: "root", MemberID: "run", SessionID: "session", AttemptID: "attempt", Fence: 1}
	cfg.Estimate = func(*model.LLMRequest) (int64, int, error) { return 1, 1, nil }
	cfg.ForegroundRole, cfg.RoleID = true, "worker-id"
	if err = ledger.BeginAttempt(t.Context(), cfg.Scope); err != nil {
		t.Fatal(err)
	}
	var seen bool
	cfg.Authorize = func(ctx context.Context, _ harness.PermissionRequest) (harness.PermissionDecision, error) {
		p, ok := interaction.PermissionProvenanceFromContext(ctx)
		if !ok || p.OperationID == "" || p.RoleID != "worker-id" || p.RootID != "root" {
			return "", budget.ErrScope
		}
		var state string
		if err := db.DB().QueryRowContext(ctx, "SELECT state FROM budget_reservations WHERE id=? AND root_id=? AND attempt_id=? AND kind='tool'", p.OperationID, p.RootID, cfg.Scope.AttemptID).Scan(&state); err != nil || state != "reserved" {
			return "", budget.ErrConflict
		}
		seen = true
		return "", harness.ErrPermissionDenied
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	fn := testTool(t)
	def, err := Definition(fn)
	if err != nil {
		t.Fatal(err)
	}
	g.definitions.Store(fn.Name(), offer{definition: def, source: sourceKey(Source{})})
	if _, err = g.beforeTool(&toolContext{}, fn, nil); !errors.Is(err, harness.ErrPermissionDenied) || !seen {
		t.Fatalf("seen=%v err=%v", seen, err)
	}
	if err = ledger.EndAttempt(t.Context(), cfg.Scope, budget.OutcomeFailed); err != nil {
		t.Fatal(err)
	}
	snap, err := ledger.Snapshot(t.Context(), "root")
	if err != nil || snap.ToolCalls != 1 || snap.HeldTokens != 0 {
		t.Fatalf("wrong budget %+v %v", snap, err)
	}
}
