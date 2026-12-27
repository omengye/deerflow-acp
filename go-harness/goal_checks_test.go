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
	c, err := Open(ctx, Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: server.URL + "/v1", GoalAutoContinue: true, PermissionMode: harness.PermissionModeFullAccess})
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
