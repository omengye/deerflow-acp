package eino

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/tidwall/gjson"
)

func TestADKQueryRewrite(t *testing.T) {
	t.Setenv("DEERFLOW_MEMORY_QUERY_REWRITE", "1")
	t.Setenv("DEERFLOW_TOOL_MODEL", "")
	t.Setenv("DEERFLOW_MEMORY_MODEL", "")
	_, ledger, req, scope := durableFixture(t, "rewrite", harness.BudgetLimits{MaxModelCalls: 2, MaxTokens: 30000})
	ctx := durablebudget.WithScope(t.Context(), scope)
	var calls atomic.Int32
	url := adkTextFixture(t, func(raw string) string {
		calls.Add(1)
		if gjson.Get(raw, "model").String() != "private" || gjson.Get(raw, "max_completion_tokens").Int() != 64 || !strings.Contains(raw, "search only") {
			t.Errorf("wrong rewrite request: %s", raw)
		}
		return "rewritten search"
	})
	e := &Engine{config: Config{Model: "main", BaseURL: url, BudgetLedger: ledger, AuxiliaryModel: "rewrite", ModelRoutes: map[string]harness.ModelRoute{
		"rewrite": {Model: "private", BaseURL: url}, "alias": {Model: "main", BaseURL: url}, "bad": {Model: "invalid", BaseURL: "invalid"},
	}}}
	a, err := e.Admit(&req)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"disabled", "pinned", "background", "role", "delegated", "empty", "same", "alias", "stale", "bad", "injected"} {
		t.Run(mode, func(t *testing.T) {
			local, admission, request := ctx, a, req
			var pinned json.RawMessage
			switch mode {
			case "disabled":
				t.Setenv("DEERFLOW_MEMORY_QUERY_REWRITE", "off")
			case "pinned":
				pinned = json.RawMessage("{}")
			case "background":
				local = interaction.WithExecutionHooks(ctx, interaction.ExecutionHooks{InputSource: &interaction.ExecutionInputSource{}})
			case "role":
				request.Session.Role = "reviewer"
			case "delegated":
				local = context.WithValue(ctx, roleInvocationKey{}, "child")
			case "empty":
				admission.catalog.AuxiliaryModel = ""
			case "same":
				admission.catalog.AuxiliaryModel = "main"
			case "injected":
				admission.catalog.ChatModelInjected = true
			default:
				admission.catalog.AuxiliaryModel = mode
			}
			invoked := false
			_, err := e.ADKExtensions(local, request, admission, pinned, nil, func(ctx context.Context, _ harness.RunRequest, got json.RawMessage) (RunExtensions, error) {
				invoked = true
				if tm, key := MemoryQueryModel(ctx); tm != nil || key != "" || string(got) != string(pinned) {
					t.Error("unexpected rewrite capability or changed checkpoint")
				}
				return RunExtensions{}, nil
			})
			if err != nil || !invoked || calls.Load() != 0 {
				t.Fatalf("invoked=%t calls=%d err=%v", invoked, calls.Load(), err)
			}
		})
	}
	var usage, timing int
	emit := func(_ context.Context, u harness.RunEvent) error {
		if u.SessionID != req.Session.ID || u.RunID != req.RunID {
			t.Error("wrong owner")
		}
		switch u.Kind {
		case "usage":
			if u.Usage == nil || u.Usage.TotalTokens != 12 || u.Usage.Estimated {
				t.Errorf("usage %+v", u.Usage)
			}
			usage++
		case "model_timing":
			if u.Timing == nil || u.Timing.Purpose != "query_rewrite" || u.Timing.RootBudgetID != scope.RootBudgetID || u.Timing.AttemptID != scope.AttemptID {
				t.Errorf("timing %+v", u.Timing)
			}
			timing++
		}
		return nil
	}
	input := []*schema.Message{schema.SystemMessage("query only"), schema.UserMessage("search only")}
	var capability model.BaseChatModel
	factory := func(local context.Context, _ harness.RunRequest, _ json.RawMessage) (RunExtensions, error) {
		tm, key := MemoryQueryModel(local)
		if capability != nil {
			if tm != nil || key != "" {
				t.Error("rewrite would consume the last admitted main call")
			}
			return RunExtensions{}, nil
		}
		if tm == nil || key == "" {
			t.Fatal("missing auxiliary rewrite")
		}
		capability = tm
		reply, err := tm.Generate(local, input, model.WithMaxTokens(64))
		if err != nil || reply.Content != "rewritten search" {
			t.Fatalf("reply=%+v err=%v", reply, err)
		}
		return RunExtensions{}, nil
	}
	for range 2 {
		if _, err := e.ADKExtensions(ctx, req, a, nil, emit, factory); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := capability.Generate(ctx, input, model.WithMaxTokens(64)); !errors.Is(err, context.Canceled) {
		t.Fatalf("surviving capability: %v", err)
	}
	snap, err := ledger.Snapshot(ctx, scope.RootBudgetID)
	if err != nil || usage != 1 || timing != 1 || calls.Load() != 1 || snap.ModelCalls != 1 || snap.SpentTokens != 12 || snap.HeldTokens != 0 {
		t.Fatalf("calls=%d usage=%d timing=%d snap=%+v err=%v", calls.Load(), usage, timing, snap, err)
	}
}
