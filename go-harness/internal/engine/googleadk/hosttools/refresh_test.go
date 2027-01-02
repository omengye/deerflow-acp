package hosttools

import (
	"context"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/agent"
)

type refreshToolContext struct {
	agent.ContextMock
	id string
}

func (c *refreshToolContext) FunctionCallID() string { return c.id }
func (c *refreshToolContext) Value(any) any          { return nil }

func TestRefreshAuthorizationBoundaries(t *testing.T) {
	base := harness.PermissionRequest{ID: "run/call", ToolCallID: "call", RunID: "run", SessionID: "s", ToolName: "execute", TrustedBuiltin: true, Arguments: []byte(`{"script":"fixture","secrets":{"AUTH":"TOKEN"},"secret_out":true}`)}
	for _, mode := range []string{"ask", "auto", "bash", "disallowed", "full", "none", "plan", "team", "delegated", "read_only", "empty", "no_output", "requires_human", "once_only", "untrusted", "extension", "credential", "extra_field"} {
		t.Run(mode, func(t *testing.T) {
			var ctx context.Context = t.Context()
			x := harness.Session{ID: "s", ApprovalMode: harness.ApprovalAsk}
			p := base
			switch mode {
			case "auto":
				x.ApprovalMode = harness.ApprovalAuto
			case "bash":
				p.ToolName = "bash"
				p.Arguments = []byte(`{"command":"fixture","secrets":{"AUTH":"TOKEN"},"secret_out":true}`)
			case "disallowed":
				ctx = secrets.Disallow(ctx)
			case "full":
				x.ApprovalMode = harness.ApprovalFullAccess
			case "none":
				x.ApprovalMode = ""
			case "plan":
				x.Mode = "plan"
			case "team":
				x.Team = &harness.TeamBinding{}
			case "read_only":
				x.ReadOnly = true
			case "empty":
				p.Arguments = []byte(`{"script":"fixture","secrets":{},"secret_out":true}`)
			case "no_output":
				p.Arguments = []byte(`{"script":"fixture","secrets":{"AUTH":"TOKEN"}}`)
			case "requires_human":
				p.RequiresHuman = true
			case "once_only":
				p.OnceOnly = true
			case "untrusted":
				p.TrustedBuiltin = false
			case "extension":
				p.MCPServer = "other"
			case "credential":
				p.CredentialScope = &harness.ServiceCredentialScope{}
			case "extra_field":
				p.Arguments = []byte(`{"script":"fixture","secret_out":true,"secrets":{"AUTH":"TOKEN"},"unknown":true}`)
			}
			s := Set{cfg: Config{Request: harness.RunRequest{Session: x}, Delegated: mode == "delegated"}}
			choice, err := s.authorizeRefresh(ctx, p)
			if mode == "ask" || mode == "auto" || mode == "bash" {
				if err != nil || choice != harness.AllowOnce {
					t.Errorf("preflight rejected: %s %v", choice, err)
				}
			} else if !errors.Is(err, harness.ErrPermissionDenied) || choice != "" {
				t.Errorf("unexpected grant: %s %v", choice, err)
			}
		})
	}
	s := Set{cfg: Config{Request: harness.RunRequest{Session: harness.Session{ApprovalMode: harness.ApprovalAuto}}}}
	first, other := &refreshToolContext{id: "call"}, &refreshToolContext{id: "call"}
	if _, err := s.authorizeRefresh(first, base); err != nil {
		t.Fatal(err)
	}
	ordinary, err := s.refreshContext(other, base)
	if err != nil || secrets.WriteBackFilter(ordinary) != nil {
		t.Errorf("unrelated tool inherited filter: %v", err)
	}
	authorized, err := s.refreshContext(first, base)
	if err != nil {
		t.Fatal(err)
	}
	allowed := secrets.WriteBackFilter(authorized)
	if allowed == nil || !allowed("TOKEN") || allowed("AUTH") || allowed("OTHER") || secrets.WriteBackFilter(first) != nil {
		t.Error("wrong write-back authority")
	}
	if _, exists := s.refresh.Load(first); exists {
		t.Fatal("refresh grant survived claim")
	}
	if _, err := s.authorizeRefresh(first, base); err != nil {
		t.Fatal(err)
	}
	changed := base
	changed.Arguments = []byte(`{"script":"fixture","secrets":{"AUTH":"OTHER"},"secret_out":true}`)
	if _, err := s.refreshContext(first, changed); !errors.Is(err, harness.ErrPermissionDenied) {
		t.Error("changed arguments authorized")
	}
}

func TestRefreshAuthorizationWrappedContextAndFailClosed(t *testing.T) {
	base := harness.PermissionRequest{
		ID: "run/call", ToolCallID: "call", RunID: "run", SessionID: "s",
		ToolName: "execute", TrustedBuiltin: true,
		Arguments: []byte(`{"script":"fixture","secrets":{"AUTH":"TOKEN"},"secret_out":true}`),
	}
	s := Set{cfg: Config{Request: harness.RunRequest{Session: harness.Session{ApprovalMode: harness.ApprovalAuto}}}}

	// Wrapped context carrying exact tool context must bind write-back filter.
	callCtx := &refreshToolContext{id: "call"}
	wrapped := context.WithValue(WithRefreshDispatchContext(t.Context(), callCtx), struct{}{}, "review-wrapper")
	choice, err := s.authorizeRefresh(wrapped, base)
	if err != nil || choice != harness.AllowOnce {
		t.Fatalf("wrapped refresh rejected: choice=%q err=%v", choice, err)
	}
	authorized, err := s.refreshContext(callCtx, base)
	if err != nil {
		t.Fatalf("refreshContext failed: %v", err)
	}
	if filter := secrets.WriteBackFilter(authorized); filter == nil || !filter("TOKEN") || filter("OTHER") {
		t.Fatalf("wrapped refresh failed to bind write-back filter")
	}

	// Nil tool context inside WithRefreshDispatchContext must fail closed.
	nilWrapped := WithRefreshDispatchContext(t.Context(), nil)
	if choice, err := s.authorizeRefresh(nilWrapped, base); !errors.Is(err, harness.ErrPermissionDenied) || choice != "" {
		t.Fatalf("nil dispatch context did not fail closed: choice=%q err=%v", choice, err)
	}

	// Mismatched tool call ID must fail closed.
	wrongCtx := &refreshToolContext{id: "other-call"}
	wrongWrapped := WithRefreshDispatchContext(t.Context(), wrongCtx)
	if choice, err := s.authorizeRefresh(wrongWrapped, base); !errors.Is(err, harness.ErrPermissionDenied) || choice != "" {
		t.Fatalf("mismatched tool call ID did not fail closed: choice=%q err=%v", choice, err)
	}
}
