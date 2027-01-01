package adkp0

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// ADK and the host own separate tables in this temporary file. The host
// creates both sessions atomically. Workers reopen the original run binding.
func hostConfig(t *testing.T, db *sql.DB, initial bool, protected string, decision harness.PermissionDecision) guard.Config {
	t.Helper()
	store, err := hr.NewStore(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if initial {
		if err = store.SetDefaultEngine(hr.EngineADK); err != nil {
			t.Fatal(err)
		}
		x, err := store.CreateSession(t.Context(), t.TempDir(), "local")
		if err != nil {
			t.Fatal(err)
		}
		err = store.BeginRun(t.Context(), harness.RunRequest{Session: x, RunID: "run", InputID: "input"})
		if err != nil {
			t.Fatal(err)
		}
	}
	b, err := store.RunEngine(t.Context(), "run")
	if err != nil || b.Engine != hr.EngineADK || b.Generation != 1 {
		t.Fatalf("invalid ADK run binding %+v: %v", b, err)
	}
	x, err := store.Session(t.Context(), b.NativeSessionID)
	if err != nil {
		t.Fatal(err)
	}
	return guard.Config{AppName: b.AppName, UserID: b.UserID, NativeSessionID: b.NativeSessionID, SessionID: x.ID, RunID: "run", ConfigVersion: x.ConfigVersion, Receipts: store,
		Emit: func(ctx context.Context, e harness.RunEvent) error {
			_, err := store.Append(ctx, e)
			return err
		},
		// The parent process controls the decision independently of the ADK
		// confirmation payload. The callback never authorizes unknown tools.
		Authorize: func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
			switch p.ToolName {
			case protected:
				if initial {
					return "", tool.ErrConfirmationRequired
				}
				return decision, nil
			case "fixture_a", "fixture_c":
				if protected == "fixture_b" {
					return harness.AllowOnce, nil
				}
			}
			return "", harness.ErrPermissionDenied
		},
	}
}

func mcpLedger(t *testing.T, db *sql.DB) *budget.Ledger {
	t.Helper()
	l, err := budget.New(db, budget.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func checkMCPBudget(t *testing.T, path string, models int) {
	t.Helper()
	s, err := mcpLedger(t, openPool(t, path)).Snapshot(t.Context(), "run")
	if err != nil {
		t.Fatal(err)
	}
	// Admissions count logical calls. Rejection does not refund B, and
	// resuming B must not count it twice. The wire mock reports 12 per turn.
	t.Logf("ledger: models=%d tools=%d spent=%d held=%d", s.ModelCalls, s.ToolCalls, s.SpentTokens, s.HeldTokens)
	if s.ModelCalls != models || s.ToolCalls != 3 || s.SpentTokens != 12*int64(models) || s.HeldTokens != 0 || s.BlockedReason != "" {
		t.Errorf("GAP: unexpected budget snapshot: %+v", s)
	}
}

func mcpAccounting(t *testing.T, db *sql.DB, c *guard.Config, initial bool) (*plugin.Plugin, func()) {
	t.Helper()
	c.Ledger = mcpLedger(t, db)
	c.Scope = budget.Scope{RootBudgetID: c.RunID, MemberID: c.RunID, SessionID: c.SessionID, AttemptID: rand.Text(), Fence: 2}
	outcome := budget.OutcomeCompleted
	if initial {
		c.Scope.Fence = 1
		outcome = budget.OutcomeWaitingInput
		if err := c.Ledger.CreateRoot(t.Context(), budget.RootSpec{RootBudgetID: c.RunID, RootRunID: c.RunID, SessionID: c.SessionID, Limits: harness.BudgetLimits{MaxModelCalls: 2, MaxToolCalls: 3, MaxTokens: 100000}}); err != nil {
			t.Fatal(err)
		}
	}
	c.Estimate = func(req *model.LLMRequest) (int64, int, error) {
		raw, err := json.Marshal(req)
		return int64(len(raw)), 256, err
	}
	// In production the runtime, not the plugin, owns attempt admission.
	// This probe enters only after ADK's ingress hooks accept the reply.
	p, err := plugin.New(plugin.Config{Name: "fixture-attempt", BeforeRunCallback: func(ctx agent.InvocationContext) (*genai.Content, error) {
		return nil, c.Ledger.BeginAttempt(ctx, c.Scope)
	}})
	if err != nil {
		t.Fatal(err)
	}
	return p, func() {
		if err := c.Ledger.EndAttempt(t.Context(), c.Scope, outcome); err != nil {
			t.Fatal(err)
		}
	}
}
