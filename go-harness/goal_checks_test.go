package deerflow

import (
	"context"
	"encoding/json"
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

// Use real host tools, receipts, model serialization and the run commit. The
// file appears between two model-directed reads. The host never replays one.
func TestSDKGoalRecoveryAndChecklist(t *testing.T) {
	runGoalRecoveryAndChecklist(t, EngineEino)
}

func TestBuiltinEngineGoalRecoveryAndChecklist(t *testing.T) {
	runGoalRecoveryAndChecklist(t, EngineADK)
}

func runGoalRecoveryAndChecklist(t *testing.T, engine string) {
	workspace := t.TempDir()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Stream   bool
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "fixture", 400)
			return
		}
		switch calls.Add(1) {
		case 1:
			skillToolResponse(w, request.Stream, "read_file", `{"path":"result.txt"}`, "", "initial")
		case 2:
			if err := os.WriteFile(filepath.Join(workspace, "result.txt"), []byte("verified fixture"), 0600); err != nil {
				t.Error(err)
			}
			skillToolResponse(w, request.Stream, "read_file", `{"path":"result.txt"}`, "", "verified")
		case 3:
			skillToolResponse(w, request.Stream, "", "", "Read the file successfully.")
		case 4:
			last := request.Messages[len(request.Messages)-1].Content
			for _, item := range []string{"tool:initial", "tool:verified", "verified fixture", `"id":"c1"`} {
				if !strings.Contains(last, item) {
					t.Errorf("missing %s in evaluator", item)
				}
			}
			skillToolResponse(w, request.Stream, "", "", `{"status":"achieved","reason":"file verified","evidence":["tool:verified"],"checks":[{"id":"c1","passed":true,"evidence":["tool:verified"]}]}`)
		default:
			t.Error("unexpected request")
			http.Error(w, "unexpected", 400)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	c, err := Open(ctx, Config{NewSessionEngine: engine, DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: server.URL + "/v1", GoalAutoContinue: true, PermissionMode: harness.PermissionModeFullAccess})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	x, err := c.NewSession(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	run := func(text string) {
		if _, err := c.Run(ctx, x.ID, []harness.Content{{Type: "text", Text: text}}, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	run("/goal Review\n- Read result.txt")
	if calls.Load() != 0 {
		t.Fatal("setting a goal used the model")
	}
	run("Read the result")
	var raw []byte
	if err = c.store.DB().QueryRowContext(ctx, `SELECT evaluation FROM harness_goal_runs WHERE session_id=?`, x.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var v harness.GoalEvaluation
	if json.Unmarshal(raw, &v) != nil || v.Status != "achieved" || len(v.Checks) != 1 || calls.Load() != 4 {
		t.Fatalf("evaluation=%s calls=%d", raw, calls.Load())
	}
	rs, err := c.ListToolReceipts(ctx, x.ID)
	if err != nil || len(rs) != 2 {
		t.Fatalf("receipt count=%d err=%v", len(rs), err)
	}
	for _, r := range rs {
		if r.ToolCallID == "initial" && (!r.AgentRecoverable || r.State == harness.ReceiptCompleted) || r.ToolCallID == "verified" && !r.CanVerifyGoal() {
			t.Fatalf("unexpected receipt %s %s", r.ToolCallID, r.State)
		}
	}
}

// A continuation can stop on a real permission request in its second
// iteration. Reopening the client must not replay the initial answer,
// charge the evaluator twice or use the evaluation as a tool grant.
func TestBuiltinEngineGoalContinuationApproval(t *testing.T) {
	for _, engine := range []string{EngineEino, EngineADK} {
		t.Run(engine, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			workspace := t.TempDir()
			file := filepath.Join(workspace, "result.txt")
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Stream   bool
					Messages []struct{ Role, Content string }
					Tools    []json.RawMessage
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) == 0 {
					t.Errorf("request: %v", err)
					http.Error(w, "bad fixture", 400)
					return
				}
				var content strings.Builder
				for _, m := range request.Messages {
					content.WriteString(m.Content)
				}
				text := content.String()
				switch n := calls.Add(1); n {
				case 1:
					skillToolResponse(w, request.Stream, "", "", "I will create the file.")
				case 2:
					if len(request.Tools) != 0 {
						t.Error("evaluator has tool authority")
					}
					skillToolResponse(w, request.Stream, "", "", `{"status":"goal_not_met_yet","reason":"No saved file","evidence":["answer"],"next":"Create result.txt only once."}`)
				case 3:
					if !strings.Contains(text, "Create result.txt only once.") || strings.Count(text, "I will create the file.") != 1 {
						t.Error("incorrect continuation context")
					}
					skillToolResponse(w, request.Stream, "write_file", `{"path":"result.txt","content":"one"}`, "", "goal-write")
				case 4:
					if data, err := os.ReadFile(file); err != nil || string(data) != "one" {
						t.Errorf("write not committed before model: %v", err)
					}
					skillToolResponse(w, request.Stream, "", "", "The file is saved.")
				case 5:
					if len(request.Tools) != 0 || !strings.Contains(text, "tool:goal-write") {
						t.Error("missing receipt or exposed tools in evaluator")
					}
					skillToolResponse(w, request.Stream, "", "", `{"status":"achieved","reason":"Write verified","evidence":["tool:goal-write"]}`)
				default:
					t.Errorf("unexpected request %d", n)
					http.Error(w, "unexpected", 400)
				}
			}))
			defer server.Close()
			cfg := Config{NewSessionEngine: engine, DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: server.URL + "/v1", GoalAutoContinue: true, PermissionMode: harness.PermissionModeAsk}
			c := openEngineTest(t, cfg)
			defer func() { c.Close() }()
			x, err := c.NewSession(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.Run(ctx, x.ID, []harness.Content{{Type: "text", Text: "/goal Create result.txt"}}, nil, nil); err != nil {
				t.Fatal(err)
			}
			pause, err := c.Run(ctx, x.ID, []harness.Content{{Type: "text", Text: "Proceed"}}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				return harness.PermissionCancelled, nil
			})
			if err != nil || pause.Execution == nil || pause.Execution.Status != harness.ExecutionWaitingInput || calls.Load() != 3 {
				t.Fatalf("pause=%+v err=%v calls=%d", pause.Execution, err, calls.Load())
			}
			if _, err = os.Stat(file); !os.IsNotExist(err) {
				t.Fatalf("premature write: %v", err)
			}
			if err = c.Close(); err != nil {
				t.Fatal(err)
			}
			cfg.NewSessionEngine = EngineEino
			c = openEngineTest(t, cfg)
			if _, err = c.LoadSession(ctx, x.ID, workspace, false, nil); err != nil {
				t.Fatal(err)
			}
			state, err := c.Execution(ctx, x.ID, "")
			if err != nil || !state.Resumable {
				t.Fatalf("precheck=%+v err=%v", state, err)
			}
			var approvals atomic.Int32
			res, err := c.ResumeExecution(ctx, x.ID, harness.ResumeExecutionRequest{RunID: state.RunID, ExpectedVersion: state.Version}, nil, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
				if p.ToolName != "write_file" || approvals.Add(1) != 1 {
					t.Error("unexpected permission")
				}
				return harness.AllowOnce, nil
			})
			if err != nil || res.Execution == nil || res.Execution.Status != harness.ExecutionCompleted || calls.Load() != 5 || approvals.Load() != 1 {
				t.Fatalf("result=%+v err=%v model=%d approvals=%d", res.Execution, err, calls.Load(), approvals.Load())
			}
			var tries int
			var status string
			if err = c.store.DB().QueryRowContext(ctx, `SELECT continuations,json_extract(CAST(evaluation AS TEXT),'$.status') FROM harness_goal_runs WHERE run_id=?`, state.RunID).Scan(&tries, &status); err != nil || tries != 1 || status != "achieved" {
				t.Fatalf("continuations=%d status=%s err=%v", tries, status, err)
			}
			bill, err := c.budgets.Snapshot(ctx, state.RunID)
			if err != nil || bill.ModelCalls != 5 || bill.ToolCalls != 1 || bill.HeldTokens != 0 || bill.SpentTokens != 600 {
				t.Fatalf("billing=%+v err=%v", bill, err)
			}
		})
	}
}
