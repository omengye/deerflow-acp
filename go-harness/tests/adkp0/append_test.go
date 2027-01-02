package adkp0

import (
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

var appendFailure = errors.New("injected AppendEvent failure")

// Reject one specific kind of non-partial event at the session service
// boundary. All other reads and writes use the official SQLite service.
type appendProbe struct {
	session.Service
	host    guard.Config
	reject  string
	calls   atomic.Int32
	effects atomic.Int32
	failed  atomic.Int32
}

func appendKind(e *session.Event) string {
	if e.Content == nil || e.Partial {
		return ""
	}
	for _, part := range e.Content.Parts {
		if fc := part.FunctionCall; e.Author == "assistant" && fc != nil && fc.Name == "write" {
			return "call"
		}
		if fr := part.FunctionResponse; fr != nil {
			if e.Author == "user" && fr.Name == toolconfirmation.FunctionCallName && fr.Response["confirmed"] == true {
				return "approval"
			}
			if fr.Name == "write" && fr.Response["status"] == "committed" {
				return "result"
			}
		}
	}
	return ""
}

func (p *appendProbe) AppendEvent(ctx context.Context, s session.Session, e *session.Event) error {
	if p.reject != "" && appendKind(e) == p.reject {
		p.failed.Add(1)
		return appendFailure
	}
	return p.Service.AppendEvent(ctx, s, e)
}

func (*appendProbe) Name() string                     { return "append-probe" }
func (*appendProbe) Capabilities() model.Capabilities { return model.Capabilities{} }
func (p *appendProbe) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		c := genai.NewContentFromText("done", genai.RoleModel)
		if p.calls.Add(1) == 1 {
			c = genai.NewContentFromFunctionCall("write", map[string]any{}, genai.RoleModel)
			c.Parts[0].FunctionCall.ID = "write-1"
		}
		yield(&model.LLMResponse{Content: c}, nil)
	}
}

func (p *appendProbe) run(t *testing.T, msg *genai.Content, requireApproval bool) (string, error) {
	t.Helper()
	fn, err := functiontool.New(functiontool.Config{Name: "write", RequireConfirmation: requireApproval},
		func(agent.Context, struct{}) (map[string]string, error) {
			p.effects.Add(1)
			return map[string]string{"status": "committed"}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	a, err := llmagent.New(llmagent.Config{Name: "assistant", Model: p, Tools: []tool.Tool{fn}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := runner.Config{AppName: p.host.AppName, Agent: a, SessionService: p}
	var gates *guard.Guard
	if p.host.Receipts != nil {
		gates, err = guard.New(p.host)
		if err != nil {
			t.Fatal(err)
		}
		cfg.PluginConfig.Plugins = []*plugin.Plugin{gates.Plugin()}
	}
	r, err := runner.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var confirmationID string
	for e, err := range r.Run(t.Context(), p.host.UserID, p.host.NativeSessionID, msg, agent.RunConfig{}) {
		if err != nil {
			return "", err
		}
		if e.Content == nil {
			continue
		}
		for _, part := range e.Content.Parts {
			if fc := part.FunctionCall; fc != nil && fc.Name == toolconfirmation.FunctionCallName {
				confirmationID = fc.ID
			}
		}
	}
	if gates != nil {
		return confirmationID, gates.Err()
	}
	return confirmationID, nil
}

// A failed append cancels the ADK node as it releases the event producer.
// Only the native diagnostic bypasses the host's pre-dispatch checks.
func TestAppendEventFailure(t *testing.T) {
	for _, tc := range []struct {
		name, reject          string
		calls, effects, fails int32
	}{
		{"control", "", 2, 1, 0},
		{"assistant_call", "call", 1, 0, 1},
		{"approval_reply", "approval", 1, 0, 1},
		{"tool_result", "result", 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "adk.sqlite")
			approval := tc.reject == "approval"
			p := &appendProbe{Service: openSessionDB(t, path), reject: tc.reject}
			if os.Getenv("ADK_P0_NATIVE_ONLY") == "1" {
				p.host = guard.Config{AppName: "deerflow", UserID: "user", NativeSessionID: "session"}
				createSession(t, p)
			} else {
				p.host = hostConfig(t, openPool(t, path), true, "write", harness.AllowOnce)
				if !approval {
					p.host.Authorize = allowProbeWrite
				}
			}
			id, err := p.run(t, genai.NewContentFromText("write once", genai.RoleUser), approval)
			var reply *genai.Content
			if approval {
				if err != nil || id == "" || p.effects.Load() != 0 || p.calls.Load() != 1 {
					t.Fatalf("expected an unexecuted call awaiting approval, id=%q err=%v", id, err)
				}
				reply = genai.NewContentFromFunctionResponse(toolconfirmation.FunctionCallName, map[string]any{"confirmed": true}, genai.RoleUser)
				reply.Parts[0].FunctionResponse.ID = id
				p.host.Authorize = allowProbeWrite
				_, err = p.run(t, reply, true)
			}
			t.Logf("rejected=%d model calls=%d effects=%d err=%v", p.failed.Load(), p.calls.Load(), p.effects.Load(), err)
			if p.failed.Load() != tc.fails || (tc.reject != "" && !errors.Is(err, appendFailure)) || (tc.reject == "" && err != nil) {
				t.Fatalf("unexpected append outcome: failures=%d err=%v", p.failed.Load(), err)
			}
			if p.calls.Load() != tc.calls || p.effects.Load() != tc.effects {
				t.Errorf("GAP: got model calls=%d effects=%d, want %d and %d", p.calls.Load(), p.effects.Load(), tc.calls, tc.effects)
			}
			p.Service = openSessionDB(t, path)
			saved, err := p.Get(t.Context(), &session.GetRequest{AppName: p.host.AppName, UserID: p.host.UserID, SessionID: p.host.NativeSessionID})
			if err != nil {
				t.Fatal(err)
			}
			for e := range saved.Session.Events().All() {
				if tc.reject != "" && appendKind(e) == tc.reject {
					t.Fatalf("failed %s was persisted", tc.reject)
				}
			}
			if approval {
				// Once persistence recovers the original approval must still work.
				p.reject = ""
				if _, err := p.run(t, reply, true); err != nil || p.effects.Load() != 1 || p.calls.Load() != 2 {
					t.Errorf("GAP: approval retry: model calls=%d effects=%d err=%v", p.calls.Load(), p.effects.Load(), err)
				}
			}
		})
	}
}

func allowProbeWrite(_ context.Context, req harness.PermissionRequest) (harness.PermissionDecision, error) {
	if req.ToolName != "write" || req.ToolCallID != "write-1" {
		return "", harness.ErrPermissionDenied
	}
	return harness.AllowOnce, nil
}
