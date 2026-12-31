package adkp0

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// The worker and the parent each reopen the real DeerFlow ledger in the
// temporary ADK session database. No counters are passed across processes.
func mcpLedger(t *testing.T, path string) *budget.Ledger {
	t.Helper()
	db, err := sql.Open(sqlite.DriverName, path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	l, err := budget.New(db, budget.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func checkMCPBudget(t *testing.T, path string, models int) {
	t.Helper()
	s, err := mcpLedger(t, path).Snapshot(t.Context(), "run")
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

type mcpBudget struct {
	ledger *budget.Ledger
	scope  budget.Scope
	model  budget.Reservation
	tools  sync.Map // concurrent tool callbacks, keyed by original function call ID
}

func newMCPBudget(t *testing.T, path string, initial bool) (*mcpBudget, *plugin.Plugin) {
	t.Helper()
	b := &mcpBudget{ledger: mcpLedger(t, path), scope: budget.Scope{
		RootBudgetID: "run", MemberID: "run", SessionID: "session", AttemptID: rand.Text(), Fence: 2,
	}}
	if initial {
		b.scope.Fence = 1
		err := b.ledger.CreateRoot(t.Context(), budget.RootSpec{
			RootBudgetID: b.scope.RootBudgetID, RootRunID: b.scope.MemberID, SessionID: b.scope.SessionID,
			Limits: harness.BudgetLimits{MaxModelCalls: 2, MaxToolCalls: 3, MaxTokens: 100000},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	p, err := plugin.New(plugin.Config{
		Name: "deerflow-budget",
		// The binding guard runs before this hook. A rejected resource
		// change must not open an attempt or consume the paused grant.
		BeforeRunCallback: func(ctx agent.InvocationContext) (*genai.Content, error) {
			return nil, b.ledger.BeginAttempt(ctx, b.scope)
		},
		BeforeModelCallback: b.reserveModel, AfterModelCallback: b.settleModel,
		BeforeToolCallback: b.reserveTool, AfterToolCallback: b.settleTool,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b, p
}

func (b *mcpBudget) finish(t *testing.T, waiting bool) {
	t.Helper()
	outcome := budget.OutcomeCompleted
	if waiting {
		outcome = budget.OutcomeWaitingInput
	}
	if err := b.ledger.EndAttempt(t.Context(), b.scope, outcome); err != nil {
		t.Fatal(err)
	}
}

func (b *mcpBudget) dispatch(ctx context.Context, grant budget.Reservation) error {
	first, err := b.ledger.MarkDispatched(ctx, grant)
	if err == nil && !first {
		return budget.ErrConflict
	}
	return err
}

func (b *mcpBudget) reserveModel(ctx agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	// Bound this small text fixture by its encoded size for admission.
	// Settlement uses only the usage frame received from the provider.
	b.model, err = b.ledger.ReserveModel(ctx, b.scope, budget.ModelRequest{
		OperationID: rand.Text(), Digest: fmt.Sprintf("%x", sha256.Sum256(data)),
		InputTokens: int64(len(data)), MaxOutputTokens: 256,
	})
	if err != nil {
		return nil, err
	}
	req.Config.MaxOutputTokens = int32(b.model.MaxOutputTokens)
	return nil, b.dispatch(ctx, b.model)
}

func (b *mcpBudget) settleModel(ctx agent.Context, resp *model.LLMResponse, err error) (*model.LLMResponse, error) {
	if err != nil || resp.Partial {
		return nil, err
	}
	u := resp.UsageMetadata
	if u == nil {
		return nil, errors.New("missing final model usage")
	}
	_, err = b.ledger.Settle(ctx, b.model, budget.Settlement{Complete: true, Usage: harness.Usage{
		InputTokens: int64(u.PromptTokenCount), OutputTokens: int64(u.CandidatesTokenCount), TotalTokens: int64(u.TotalTokenCount),
	}})
	return nil, err
}

func (b *mcpBudget) reserveTool(ctx agent.Context, item tool.Tool, args map[string]any) (map[string]any, error) {
	data, err := json.Marshal([]any{item.Name(), args})
	if err != nil {
		return nil, err
	}
	id, approval := ctx.FunctionCallID(), ctx.ToolConfirmation()
	request := budget.ToolRequest{OperationID: rand.Text(), Digest: fmt.Sprintf("%x", sha256.Sum256(data))}
	var grant budget.Reservation
	if approval == nil {
		grant, err = b.ledger.ReserveTool(ctx, b.scope, request)
	} else {
		previous, e := ctx.State().Get("paused/" + id)
		if e != nil {
			return nil, e
		}
		old, _ := previous.(string)
		grant, err = b.ledger.ResumeTool(ctx, b.scope, request, old)
	}
	if err != nil {
		return nil, err
	}
	b.tools.Store(id, grant)
	// The fixture's MCP policy asks for B only. ADK must still run its
	// confirmation logic for B, but there is no external I/O until approved.
	if item.Name() == "fixture_b" && (approval == nil || !approval.Confirmed) {
		return nil, nil
	}
	return nil, b.dispatch(ctx, grant)
}

func (b *mcpBudget) settleTool(ctx agent.Context, _ tool.Tool, _, _ map[string]any, callErr error) (map[string]any, error) {
	id := ctx.FunctionCallID()
	value, found := b.tools.LoadAndDelete(id)
	if !found {
		return nil, budget.ErrScope
	}
	grant := value.(budget.Reservation)
	if errors.Is(callErr, tool.ErrConfirmationRequired) {
		if err := b.ledger.PauseTool(ctx, grant); err != nil {
			return nil, err
		}
		return nil, ctx.State().Set("paused/"+id, grant.OperationID)
	}
	_, err := b.ledger.Settle(ctx, grant, budget.Settlement{Complete: true})
	return nil, err
}
