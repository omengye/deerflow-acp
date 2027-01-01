package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func engineTestConfig(t *testing.T, f func(int, string) (string, string)) (Config, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || !json.Valid(b) || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("request path=%s err=%v", r.URL.Path, err)
			http.Error(w, "bad request", 400)
			return
		}
		n := int(calls.Add(1))
		delta, finish := f(n, string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := func(d, end string) {
			fmt.Fprintf(w, `data: {"id":"r%d","object":"chat.completion.chunk","created":1234,"model":"fixture","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", n, d, end)
		}
		chunk(delta, "null")
		chunk("{}", fmt.Sprintf("%q", finish))
		fmt.Fprintf(w, `data: {"id":"r%d","object":"chat.completion.chunk","created":1234,"model":"fixture","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`+"\n\ndata: [DONE]\n\n", n)
	}))
	t.Cleanup(srv.Close)
	return Config{DataDir: t.TempDir(), Provider: "openai", APIKey: "fixture-only", Model: "fixture", BaseURL: srv.URL + "/v1", NewSessionEngine: EngineADK, DisableSubagents: true, PermissionMode: harness.PermissionModeAsk}, &calls
}

func openEngineTest(t *testing.T, cfg Config) *Client {
	t.Helper()
	c, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestBuiltinEngineReopen(t *testing.T) {
	for _, engine := range []string{EngineADK, EngineEino} {
		t.Run(engine, func(t *testing.T) {
			ctx := t.Context()
			cfg, calls := engineTestConfig(t, func(n int, body string) (string, string) {
				if n == 2 && (strings.Count(body, "FIRST_PROMPT") != 1 || strings.Count(body, "FIRST_ANSWER") != 1 || strings.Count(body, "NEXT_PROMPT") != 1) {
					t.Error("history omitted or duplicated after reopening")
				}
				return `{"role":"assistant","content":"FIRST_ANSWER"}`, "stop"
			})
			cfg.NewSessionEngine = engine
			cwd := t.TempDir()
			c := openEngineTest(t, cfg)
			sess, err := c.NewSession(ctx, cwd)
			if err != nil {
				c.Close()
				t.Fatal(err)
			}
			run := func(prompt string) {
				t.Helper()
				result, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: prompt}}, nil, nil)
				if err != nil || result.StopReason != "end_turn" || result.Execution == nil || result.Execution.Status != harness.ExecutionCompleted {
					t.Fatalf("run=%+v err=%v", result, err)
				}
			}
			defer func() { c.Close() }()
			run("FIRST_PROMPT")
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			cfg.NewSessionEngine = EngineEino
			if engine == EngineEino {
				cfg.NewSessionEngine = EngineADK
			}
			c = openEngineTest(t, cfg)
			if _, err = c.LoadSession(ctx, sess.ID, cwd, false, nil); err != nil {
				t.Fatal(err)
			}
			run("NEXT_PROMPT")
			if calls.Load() != 2 {
				t.Fatalf("calls=%d", calls.Load())
			}
			var count int
			if err = c.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_run_engines r JOIN harness_session_engines b USING(session_id,generation) WHERE session_id=? AND b.engine=?`, sess.ID, engine).Scan(&count); err != nil || count != 2 {
				t.Fatalf("owner count=%d err=%v", count, err)
			}
		})
	}
}

func TestBuiltinEngineResumeRejectsDrift(t *testing.T) {
	for _, change := range []string{"state", "instruction", "permission"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			cfg, calls := engineTestConfig(t, func(n int, body string) (string, string) {
				if n != 1 {
					t.Error("provider called after recovery contract changed")
				}
				return `{"role":"assistant","tool_calls":[{"index":0,"id":"sensitive","type":"function","function":{"name":"write_file","arguments":"{\"path\":\".env.test\",\"content\":\"blocked\"}"}}]}`, "tool_calls"
			})
			cwd := t.TempDir()
			c := openEngineTest(t, cfg)
			defer func() { c.Close() }()
			sess, err := c.NewSession(ctx, cwd)
			if err != nil {
				t.Fatal(err)
			}
			r, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "ask before writing"}}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				return harness.PermissionCancelled, nil
			})
			if err != nil || r.Execution == nil || r.Execution.Status != harness.ExecutionWaitingInput || calls.Load() != 1 {
				t.Fatalf("pause=%+v err=%v", r.Execution, err)
			}
			switch change {
			case "state":
				b, err := c.service.Store.RunEngine(ctx, r.Execution.RunID)
				if err != nil {
					t.Fatal(err)
				}
				res, err := c.store.DB().ExecContext(ctx, `UPDATE sessions SET state=json_set(CAST(state AS TEXT),'$.unexpected','changed') WHERE app_name=? AND user_id=? AND id=?`, b.AppName, b.UserID, b.NativeSessionID)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := res.RowsAffected(); err != nil || n != 1 {
					t.Fatal(n, err)
				}
			case "instruction":
				cfg.Instruction = "a different instruction"
			case "permission":
				cfg.PermissionRules = harness.PermissionRuleSet{{Tool: "write_file", Action: harness.PermissionActionDeny}}
			}
			if err = c.Close(); err != nil {
				t.Fatal(err)
			}
			c = openEngineTest(t, cfg)
			if _, err = c.LoadSession(ctx, sess.ID, cwd, false, nil); err != nil {
				t.Fatal(err)
			}
			state, err := c.Execution(ctx, sess.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			result, err := c.ResumeExecution(ctx, sess.ID, harness.ResumeExecutionRequest{RunID: state.RunID, ExpectedVersion: state.Version}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				return harness.AllowOnce, nil
			})
			if err == nil && (result.Execution == nil || result.Execution.Status == harness.ExecutionCompleted) {
				t.Fatalf("accepted changed %s", change)
			}
			if _, stat := os.Stat(filepath.Join(cwd, ".env.test")); !os.IsNotExist(stat) || calls.Load() != 1 {
				t.Fatalf("executed stale grant: %v calls=%d", stat, calls.Load())
			}
		})
	}
}

func TestBuiltinEngineApprovalReopen(t *testing.T) {
	for _, engine := range []string{EngineADK, EngineEino} {
		for _, choice := range []harness.PermissionDecision{harness.AllowOnce, harness.RejectOnce} {
			t.Run(engine+"/"+string(choice), func(t *testing.T) {
				ctx := t.Context()
				cfg, calls := engineTestConfig(t, func(n int, body string) (string, string) {
					if n == 1 {
						return `{"role":"assistant","tool_calls":[{"index":0,"id":"write_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\".env.test\",\"content\":\"approved\"}"}}]}`, "tool_calls"
					}
					if n != 2 || strings.Count(body, "FIRST_PROMPT") != 1 || strings.Count(body, `"tool_call_id":"write_1"`) != 1 || strings.Contains(body, "adk_request_confirmation") {
						t.Error("invalid resumed tool history")
					}
					return `{"role":"assistant","content":"done"}`, "stop"
				})
				cfg.NewSessionEngine = engine
				cwd := t.TempDir()
				path := filepath.Join(cwd, ".env.test")
				c := openEngineTest(t, cfg)
				defer func() { c.Close() }()
				sess, err := c.NewSession(ctx, cwd)
				if err != nil {
					t.Fatal(err)
				}
				result, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "FIRST_PROMPT"}}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
					return harness.PermissionCancelled, nil
				})
				if err != nil || result.Execution == nil || result.Execution.Status != harness.ExecutionWaitingInput || !result.Execution.Resumable {
					t.Fatalf("pause=%+v err=%v", result.Execution, err)
				}
				if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) || calls.Load() != 1 {
					t.Fatalf("effect before approval: %v calls=%d", err, calls.Load())
				}
				if err = c.Close(); err != nil {
					t.Fatal(err)
				}
				cfg.NewSessionEngine = EngineEino
				c = openEngineTest(t, cfg)
				if _, err = c.LoadSession(ctx, sess.ID, cwd, false, nil); err != nil {
					t.Fatal(err)
				}
				state, err := c.Execution(ctx, sess.ID, "")
				if err != nil || !state.Resumable {
					t.Fatalf("precheck=%+v err=%v", state, err)
				}
				key := "harness/turn/v1/" + state.RunID
				checkpoint, ok, err := c.store.Get(ctx, key)
				if err != nil || !ok || len(checkpoint) == 0 {
					t.Fatalf("missing checkpoint: %v", err)
				}
				resume := harness.ResumeExecutionRequest{RunID: state.RunID, ExpectedVersion: state.Version}
				var approvals atomic.Int32
				answer := func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
					if approvals.Add(1) != 1 || p.ToolName != "write_file" {
						t.Errorf("unexpected approval %q", p.ToolName)
					}
					return choice, nil
				}
				start := time.Now()
				var first atomic.Int64
				final, err := c.ResumeExecution(ctx, sess.ID, resume, func(_ context.Context, e harness.RunEvent) error {
					if e.Kind == "text_delta" && e.Text != "" {
						first.CompareAndSwap(0, time.Since(start).Nanoseconds())
					}
					return nil
				}, answer)
				elapsed := time.Since(start)
				if err != nil || final.Execution == nil || final.Execution.Status != harness.ExecutionCompleted {
					t.Fatalf("final=%+v err=%v", final.Execution, err)
				}
				if _, err = c.ResumeExecution(ctx, sess.ID, resume, nil, answer); err == nil {
					t.Fatal("stale grant accepted")
				}
				bill, err := c.budgets.Snapshot(ctx, state.RunID)
				if err != nil || bill.ModelCalls != 2 || bill.ToolCalls != 1 || bill.SpentTokens != 24 || bill.HeldTokens != 0 {
					t.Fatalf("billing %+v err=%v", bill, err)
				}
				var size, count int
				if err = c.store.DB().QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(length(CAST(event AS BLOB))),0) FROM harness_events WHERE run_id=?`, state.RunID).Scan(&count, &size); err != nil {
					t.Fatal(err)
				}
				if _, exists, err := c.store.Get(ctx, key); err != nil || exists || size == 0 || first.Load() <= 0 {
					t.Fatalf("terminal checkpoint=%t size=%d first=%d err=%v", exists, size, first.Load(), err)
				}
				t.Logf("engine=%s decision=%s first_us=%d resume_us=%d checkpoint_bytes=%d events=%d event_bytes=%d model_calls=%d tool_calls=%d tokens=%d", engine, choice, time.Duration(first.Load()).Microseconds(), elapsed.Microseconds(), len(checkpoint), count, size, bill.ModelCalls, bill.ToolCalls, bill.SpentTokens)
				b, err := os.ReadFile(path)
				if (choice == harness.AllowOnce && (err != nil || string(b) != "approved")) || (choice == harness.RejectOnce && !errors.Is(err, os.ErrNotExist)) || calls.Load() != 2 || approvals.Load() != 1 {
					t.Fatalf("effect=%q error=%v calls=%d approvals=%d", b, err, calls.Load(), approvals.Load())
				}
			})
		}
	}
}

func TestBuiltinEngineImport(t *testing.T) {
	ctx := t.Context()
	cfg, calls := engineTestConfig(t, func(n int, body string) (string, string) {
		if n == 2 && (strings.Count(body, "OLD_TURN") != 1 || strings.Count(body, "OLD_ANSWER") != 1 || strings.Count(body, "ADK_TURN") != 1) {
			t.Error("legacy history omitted or duplicated")
		}
		return `{"role":"assistant","content":"OLD_ANSWER"}`, "stop"
	})
	cfg.NewSessionEngine = EngineEino
	c := openEngineTest(t, cfg)
	defer func() { c.Close() }()
	cwd := t.TempDir()
	s, err := c.NewSession(ctx, cwd)
	if err != nil {
		t.Fatal(err)
	}
	run := func(prompt string) {
		t.Helper()
		res, err := c.Run(ctx, s.ID, []harness.Content{{Type: "text", Text: prompt}}, nil, nil)
		if err != nil || res.StopReason != "end_turn" {
			t.Fatalf("run=%+v err=%v", res, err)
		}
	}
	run("OLD_TURN")
	before, err := c.InspectEngineMigration(ctx)
	if err != nil || before.EinoSessions != 1 || before.ADKSessions != 0 || before.CanRetireEino || !before.CanUseEinoOnly {
		t.Fatalf("before=%+v err=%v", before, err)
	}
	head, err := c.ConversationHead(ctx, s.ID)
	if err != nil || head == "" {
		t.Fatalf("head=%q err=%v", head, err)
	}
	if err = c.MigrateConversationToADK(ctx, s.ID, head); !errors.Is(err, harness.ErrPermissionDenied) {
		t.Fatalf("closed gate %v", err)
	}
	reopen := func(engine string) {
		t.Helper()
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		cfg.NewSessionEngine = engine
		c = openEngineTest(t, cfg)
		if _, err := c.LoadSession(ctx, s.ID, cwd, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	reopen(EngineADK)
	if err = c.MigrateConversationToADK(ctx, s.ID, "stale"); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatalf("stale head %v", err)
	}
	for range 2 {
		if err = c.MigrateConversationToADK(ctx, s.ID, head); err != nil {
			t.Fatal(err)
		}
	}
	reopen(EngineEino)
	after, err := c.InspectEngineMigration(ctx)
	if err != nil || after.EinoSessions != 0 || after.ADKSessions != 1 || after.ImportedSessions != 1 || after.CanUseEinoOnly || after.RollbackCandidates != 1 {
		t.Fatalf("import=%+v err=%v", after, err)
	}
	run("ADK_TURN")
	after, err = c.InspectEngineMigration(ctx)
	if err != nil || after.InvalidBindings != 0 || after.RollbackCandidates != 0 || after.CanUseEinoOnly {
		t.Fatalf("advanced=%+v err=%v", after, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("unexpected replay count %d", calls.Load())
	}
}
