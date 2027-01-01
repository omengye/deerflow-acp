package hosttools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	legacy "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	hostsession "github.com/omengye/deerflow-acp/go-harness/internal/session"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

// The test never starts a shell. Any blocked command reaching this adapter
// is a failed authorization boundary, even if its target does not exist.
type documentCommand struct {
	toolidentity.Native
	executed []string
}

func (*documentCommand) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "execute", Desc: "fixture"}, nil
}
func (d *documentCommand) InvokableRun(_ context.Context, raw string, _ ...legacy.Option) (string, error) {
	var args struct{ Script string }
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return "", err
	}
	d.executed = append(d.executed, args.Script)
	return "ok", nil
}

func TestApprovedShellDocumentDenialContinues(t *testing.T) {
	ctx := hostsession.WithLocalDocuments(t.Context())
	for _, failWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("receipt_error=%t", failWrite), func(t *testing.T) {
			req := harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session", CWD: t.TempDir(), ApprovalMode: harness.ApprovalAsk}}
			commands := []string{"Get-Content -LiteralPath '../outside.txt'", "Write-Output 'HTTP/2 200' | Select-String 'HTTP/|location:|content-type'", "Write-Output 'Stream #0: fixture' | Select-String 'Duration|Stream #0:|frame=|Error'"}
			shell := &documentCommand{Native: toolidentity.Builtin("execute")}
			m := &script{}
			for i, command := range commands {
				m.rounds = append(m.rounds, []*genai.Part{callPart(fmt.Sprint(i), "execute", map[string]any{"script": command})})
			}
			svc := session.InMemoryService()
			if _, err := svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "session"}); err != nil {
				t.Fatal(err)
			}
			var pending receipts
			var confirmation string
			var denied bool
			var approvals, dispatched []string
			var grant string
			// Build a fresh guard and Runner for each single-use approval.
			for attempt := range 4 {
				s, err := New(ctx, Config{Request: req, Tools: []legacy.BaseTool{shell}, PermissionMode: harness.PermissionModeAsk,
					Permission: func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
						if p.ToolCallID != grant {
							approvals = append(approvals, p.ToolCallID)
							return "", tool.ErrConfirmationRequired
						}
						return harness.AllowOnce, nil
					}})
				if err != nil {
					t.Fatal(err)
				}
				g, err := guard.New(guard.Config{AppName: "app", UserID: "user", RunID: "run", SessionID: "session", Sessions: svc, Receipts: pending, Prepare: s.Prepare, Source: s.Source, Authorize: s.Authorize,
					Emit: func(_ context.Context, e harness.RunEvent) error {
						switch e.Kind {
						case "tool_start":
							pending = receipts{{SessionID: e.SessionID, RunID: e.RunID, ToolCallID: e.ToolCallID, ToolName: e.ToolName, ArgumentsDigest: fmt.Sprintf("%x", sha256.Sum256(e.Arguments)), State: harness.ReceiptPending}}
						case "tool_execute":
							dispatched = append(dispatched, e.ToolCallID)
						case "tool_end":
							if e.ToolCallID == "0" {
								if e.Status != "failed" || e.Receipt == nil || e.Receipt.State != harness.ReceiptNotExecuted || e.Receipt.FailureCode != "permission" {
									return harness.ErrReceiptConflict
								}
								if failWrite {
									return harness.ErrPermissionDenied
								}
							}
						}
						return nil
					}})
				if err != nil {
					t.Fatal(err)
				}
				s.Bind(g)
				a, err := llmagent.New(llmagent.Config{Name: "worker", Model: m, Tools: s.Tools})
				if err != nil {
					t.Fatal(err)
				}
				rc := runner.Config{AppName: "app", Agent: a, SessionService: svc}
				rc.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
				r, err := runner.New(rc)
				if err != nil {
					t.Fatal(err)
				}
				msg := genai.NewContentFromText("start", genai.RoleUser)
				if attempt > 0 {
					if confirmation == "" || len(pending) != 1 {
						t.Fatalf("no pending grant at %d", attempt)
					}
					grant = pending[0].ToolCallID
					msg.Parts = []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: toolconfirmation.FunctionCallName, ID: confirmation, Response: map[string]any{"confirmed": true}}}}
					confirmation = ""
				}
				for event, runErr := range r.Run(ctx, "user", "session", msg, agent.RunConfig{}) {
					if runErr != nil {
						err = runErr
						break
					}
					for call := range event.FunctionCalls() {
						if call.Name == toolconfirmation.FunctionCallName {
							confirmation = call.ID
						}
					}
					for resp := range event.FunctionResponses() {
						if resp.ID == "0" && resp.Response["error"] == "permission denied" {
							denied = true
						}
					}
				}
				if err = errors.Join(err, g.Err()); err != nil {
					if failWrite && attempt == 1 && errors.Is(err, harness.ErrPermissionDenied) && len(dispatched) == 0 && len(shell.executed) == 0 && m.calls == 1 {
						return
					}
					t.Fatal(err)
				}
			}
			if failWrite || !denied || !slices.Equal(approvals, []string{"0", "1", "2"}) || !slices.Equal(dispatched, []string{"1", "2"}) || !slices.Equal(shell.executed, commands[1:]) || m.calls != 4 {
				t.Fatalf("denied=%v approvals=%v dispatch=%v effects=%v modelCalls=%d", denied, approvals, dispatched, shell.executed, m.calls)
			}
		})
	}
}
