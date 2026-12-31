package adkp0

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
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

const (
	crashExit = 73
	crashID   = "effect-1"
	crashTool = "append_marker"
)

// Each delivery starts a fresh process. The effect log is independent of ADK's
// SQLite transaction, just as a remote service can commit before we see a reply.
func TestCrashConfirmation(t *testing.T) {
	if phase := os.Getenv("ADKP0_CRASH_PHASE"); phase != "" {
		crashRun(t, os.Getenv("ADKP0_CRASH_DIR"), phase, os.Getenv("ADKP0_CRASH_GUARD") == "true")
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	nativeOnly := os.Getenv("ADK_P0_NATIVE_ONLY") == "1"
	for _, tc := range []struct {
		name  string
		crash bool
		guard bool
	}{
		{"native_success", false, false},
		{"native_missing_receipt", true, false},
		{"host_success", false, true},
		{"host_missing_receipt", true, true},
	} {
		if nativeOnly && tc.guard {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			effects := filepath.Join(dir, "effects")
			if err := os.WriteFile(effects, nil, 0600); err != nil {
				t.Fatal(err)
			}
			deliver := func(phase string, want int) {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCrashConfirmation$", "-test.v")
				cmd.Env = append(os.Environ(), "ADKP0_CRASH_DIR="+dir, "ADKP0_CRASH_PHASE="+phase,
					fmt.Sprintf("ADKP0_CRASH_GUARD=%t", tc.guard))
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if phase == "crash" && (!errors.As(err, &exit) || exit.ExitCode() != crashExit) {
					t.Fatalf("%s: %v\n%s", phase, err, out)
				}
				if phase != "crash" && err != nil {
					t.Errorf("%s: %v", phase, err)
				}
				data, err := os.ReadFile(effects)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("%s: effects=%d\n%s", phase, len(data), out)
				// The default suite permits only the measured native deviation.
				// Both guarded cases and the native-only gate require no replay.
				if !nativeOnly && phase == "retry_crash" && !tc.guard && len(data) == 2 {
					t.Log("Native ADK repeated the effect when the original result was missing. The host receipt is required.")
					return
				}
				if len(data) != want {
					t.Errorf("GAP: %s: observed %d external effects, want %d", phase, len(data), want)
				}
			}
			deliver("prompt", 0)
			if tc.crash {
				deliver("crash", 1)
				deliver("retry_crash", 1)
			} else {
				deliver("approve", 1)
				deliver("retry_success", 1)
			}
		})
	}
}

// Only the initial prompt can generate a tool call. An extra effect must
// therefore come from ADK re-dispatching the original confirmation.
type crashModel struct {
	prompt bool
	calls  int
}

func (*crashModel) Name() string                     { return "script" }
func (*crashModel) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m *crashModel) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		m.calls++
		c := genai.NewContentFromText("done", genai.RoleModel)
		if m.prompt && m.calls == 1 {
			c = genai.NewContentFromFunctionCall(crashTool, map[string]any{}, genai.RoleModel)
			c.Parts[0].FunctionCall.ID = crashID
		}
		yield(&model.LLMResponse{Content: c}, nil)
	}
}

var (
	crashDuplicate = errors.New("approval already completed")
	crashUncertain = errors.New("started without an outcome: reconciliation required")
)

// This fixture has one immutable run and one argument-free call. BeforeTool
// records a durable dispatch claim, and OnUserMessage rejects stale deliveries
// before ADK appends another message or requests another model turn.
func crashGuard(t *testing.T, path, id string) *plugin.Plugin {
	db, err := sql.Open(sqlite.DriverName, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS probe_receipts(run_id TEXT, call_id TEXT, state TEXT, PRIMARY KEY(run_id,call_id))"); err != nil {
		t.Fatal(err)
	}
	p, err := plugin.New(plugin.Config{
		Name: "receipt",
		OnUserMessageCallback: func(ctx agent.InvocationContext, msg *genai.Content) (*genai.Content, error) {
			if id == "" { // original prompt
				return nil, nil
			}
			if len(msg.Parts) != 1 || msg.Parts[0].FunctionResponse == nil || msg.Parts[0].FunctionResponse.ID != id {
				return nil, errors.New("wrong confirmation")
			}
			var state string
			err := db.QueryRowContext(ctx, "SELECT state FROM probe_receipts WHERE run_id='run' AND call_id=?", crashID).Scan(&state)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return nil, nil
			case err != nil:
				return nil, err
			case state == "completed":
				return nil, crashDuplicate
			default:
				return nil, crashUncertain
			}
		},
		BeforeToolCallback: func(ctx agent.Context, _ tool.Tool, _ map[string]any) (map[string]any, error) {
			if c := ctx.ToolConfirmation(); c == nil || !c.Confirmed {
				return nil, nil
			}
			_, err := db.ExecContext(ctx, "INSERT INTO probe_receipts VALUES ('run',?,'started')", ctx.FunctionCallID())
			return nil, err
		},
		AfterToolCallback: func(ctx agent.Context, _ tool.Tool, _, result map[string]any, callErr error) (map[string]any, error) {
			if callErr != nil || result["status"] != "committed" {
				return nil, nil
			}
			_, err := db.ExecContext(ctx, "UPDATE probe_receipts SET state='completed' WHERE run_id='run' AND call_id=?", ctx.FunctionCallID())
			return nil, err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func crashRun(t *testing.T, dir, phase string, guard bool) {
	path := filepath.Join(dir, "adk.sqlite")
	s := openSessionDB(t, path)
	input := genai.NewContentFromText("append once", genai.RoleUser)
	var id string
	var retryErr error
	wantAnswers, wantResults := 0, 0
	switch phase {
	case "retry_success":
		retryErr, wantAnswers, wantResults = crashDuplicate, 1, 1
	case "retry_crash":
		retryErr, wantAnswers = crashUncertain, 1
	}
	get := func() session.Session {
		saved, err := s.Get(t.Context(), &session.GetRequest{AppName: "deerflow", UserID: "user", SessionID: "session"})
		if err != nil {
			t.Fatal(err)
		}
		return saved.Session
	}
	priorEvents := 0
	if phase == "prompt" {
		createSession(t, s)
	} else {
		// Read the original confirmation ID from the durable session, even
		// after the abrupt exit. No in-memory state is passed to the worker.
		answers, results := 0, 0
		for event := range get().Events().All() {
			priorEvents++
			if event.Content == nil {
				continue
			}
			for _, p := range event.Content.Parts {
				if call := p.FunctionCall; call != nil && call.Name == toolconfirmation.FunctionCallName {
					id = call.ID
				}
				if r := p.FunctionResponse; r != nil {
					if r.Name == toolconfirmation.FunctionCallName && r.ID == id && r.Response["confirmed"] == true {
						answers++
					}
					if r.ID == crashID && r.Response["status"] == "committed" {
						results++
					}
				}
			}
		}
		if id == "" || answers != wantAnswers || results != wantResults {
			t.Fatalf("invalid confirmation history: id=%q answers=%d results=%d", id, answers, results)
		}
		t.Logf("before %s: persisted approvals=%d committed responses=%d", phase, answers, results)
		input = genai.NewContentFromFunctionResponse(toolconfirmation.FunctionCallName, map[string]any{"confirmed": true}, genai.RoleUser)
		input.Parts[0].FunctionResponse.ID = id
	}

	fn, err := functiontool.New(functiontool.Config{Name: crashTool, RequireConfirmation: true},
		func(ctx agent.Context, _ struct{}) (map[string]any, error) {
			if ctx.FunctionCallID() != crashID || ctx.ToolConfirmation() == nil || !ctx.ToolConfirmation().Confirmed {
				return nil, errors.New("unexpected or unapproved call")
			}
			f, err := os.OpenFile(filepath.Join(dir, "effects"), os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				return nil, err
			}
			_, err = f.WriteString("x")
			if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
				return nil, err
			}
			if phase == "crash" {
				os.Exit(crashExit)
			}
			return map[string]any{"status": "committed"}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	m := &crashModel{prompt: phase == "prompt"}
	cfg := llmagent.Config{Name: "assistant", Model: m, Tools: []tool.Tool{fn}}
	a, err := llmagent.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rc := runner.Config{AppName: "deerflow", Agent: a, SessionService: s}
	if guard {
		rc.PluginConfig.Plugins = []*plugin.Plugin{crashGuard(t, path, id)}
	}
	r, err := runner.New(rc)
	if err != nil {
		t.Fatal(err)
	}
	var status any
	var runErr error
	for event, err := range r.Run(t.Context(), "user", "session", input, agent.RunConfig{}) {
		if err != nil {
			runErr = err
			break
		}
		if event.Content == nil {
			continue
		}
		for _, p := range event.Content.Parts {
			if fr := p.FunctionResponse; fr != nil && fr.ID == crashID {
				status = fr.Response["status"]
			}
		}
	}
	t.Logf("%s: model calls=%d tool status=%v err=%v", phase, m.calls, status, runErr)
	if guard && retryErr != nil {
		if !errors.Is(runErr, retryErr) || m.calls != 0 || get().Events().Len() != priorEvents {
			t.Errorf("GAP: duplicate must return %v without model calls or new session events", retryErr)
		}
		return
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
	if retryErr != nil && m.calls > 0 {
		if os.Getenv("ADK_P0_NATIVE_ONLY") == "1" || m.calls > 1 {
			t.Errorf("GAP: %s: model calls after duplicate confirmation = %d, want 0", phase, m.calls)
		} else {
			t.Log("Native ADK accepted a duplicate confirmation as another model turn. OnUserMessageCallback can reject it before persistence.")
		}
	}
	if phase == "approve" && (status != "committed" || m.calls != 1) {
		t.Errorf("GAP: normal cross-process confirmation did not complete")
	}
}
