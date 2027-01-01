package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
)

// Each level issues an independent real provider request with a distinct
// model and private instruction. A single root slot must suffice even while
// two parents are synchronously waiting for a grandchild. Full Access never
// widens a nested role's read-only scope. Ask must obtain a fresh decision
// for the next edge even after the first delegation was approved.
func TestSDKADKNestedReadOnlyRoles(t *testing.T) {
	for _, mode := range []string{"chain", "forged_role", "write", "depth", "task_quota", "ask", "parent_denied", "model_quota"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("private-file-evidence"), 0600); err != nil {
				t.Fatal(err)
			}
			limit, depth, tasks := 1, 3, 3
			budget := harness.BudgetLimits{MaxModelCalls: 8, MaxToolCalls: 4, MaxTokens: 100000}
			permission := harness.PermissionModeFullAccess
			if mode == "depth" {
				depth = 2
			}
			if mode == "task_quota" {
				tasks = 2
			}
			if mode == "model_quota" {
				budget.MaxModelCalls = 3
			}
			if mode == "ask" {
				permission = harness.PermissionModeAsk
			}
			var mu sync.Mutex
			calls := map[string]int{}
			var approvals atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var q struct {
					Model  string
					Stream bool
					Tools  []struct {
						Function struct{ Name, Description string }
					}
					Messages []struct {
						Role    string
						Content json.RawMessage
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Error(err)
					http.Error(w, "invalid", 400)
					return
				}
				mu.Lock()
				calls[q.Model]++
				n := calls[q.Model]
				mu.Unlock()
				if n > 2 {
					t.Errorf("replayed %s turn %d", q.Model, n)
					http.Error(w, "replay", 400)
					return
				}
				var content strings.Builder
				for _, msg := range q.Messages {
					content.Write(msg.Content)
				}
				text := content.String()
				offered := map[string]string{}
				for _, item := range q.Tools {
					offered[item.Function.Name] = item.Function.Description
				}
				if q.Model != "leadmodel" {
					for name := range offered {
						if mode == "ask" && (name == "write_file" || name == "execute") {
							// Explicitly declared below and still subject to approval.
							continue
						}
						if name != "task" && name != "read_file" && !(q.Model == "scout" && name == "task_cancel") {
							t.Errorf("%s received tool %q", q.Model, name)
						}
					}
					if !strings.Contains(text, "private-instruction-"+q.Model) || strings.Contains(text, "lead-private-input") {
						t.Errorf("prompt isolation failed for %q", q.Model)
					}
					for _, other := range []string{"scout", "reviewer", "reader"} {
						if other != q.Model && strings.Contains(text, "private-instruction-"+other) {
							t.Errorf("cross-role prompt from %s to %s", other, q.Model)
						}
					}
					taskAllowed := q.Model == "scout" || (q.Model == "reviewer" && mode != "depth" && mode != "parent_denied")
					if (offered["task"] != "") != taskAllowed {
						t.Errorf("unexpected task policy for %s: %+v", q.Model, offered)
					}
					if mode == "parent_denied" && offered["read_file"] != "" {
						t.Error("role regained parent's denied read")
					}
					if q.Model == "scout" && (!strings.Contains(offered["task"], "reviewer") || strings.Contains(offered["task"], "reader")) {
						t.Error("delegation skipped a required edge")
					}
				}
				if n == 2 {
					if q.Model == "reader" && !strings.Contains(text, "private-file-evidence") {
						t.Error("missing approved read result")
					}
					if q.Model != "reader" && strings.Contains(text, "private-file-evidence") {
						t.Error("private tool history reached parent")
					}
					if mode == "chain" {
						expected := map[string]string{"leadmodel": "scout", "scout": "reviewer", "reviewer": "reader"}
						if next := expected[q.Model]; next != "" && !strings.Contains(text, "complete-"+next) {
							t.Errorf("lost return value from %s", next)
						}
					}
					skillToolResponse(w, q.Stream, "", "", "complete-"+q.Model)
					return
				}
				delegate := func(role string) {
					args := fmt.Sprintf(`{"subagent_type":"%s","prompt":"inspect one scoped item"}`, role)
					skillToolResponse(w, q.Stream, "task", args, "", "delegate-"+q.Model)
				}
				switch q.Model {
				case "leadmodel":
					delegate("scout")
				case "scout":
					if mode == "forged_role" {
						delegate("reader")
					} else {
						delegate("reviewer")
					}
				case "reviewer":
					switch mode {
					case "write":
						skillToolResponse(w, q.Stream, "write_file", `{"path":"forbidden.txt","content":"invalid"}`, "", "forged-write")
					case "parent_denied":
						skillToolResponse(w, q.Stream, "read_file", `{"path":"note.txt"}`, "", "forged-read")
					default:
						delegate("reader")
					}
				case "reader":
					if mode != "chain" {
						t.Errorf("unexpected reader activation in %s", mode)
					}
					skillToolResponse(w, q.Stream, "read_file", `{"path":"note.txt"}`, "", "leaf-read")
				default:
					t.Errorf("unexpected model %q", q.Model)
					http.Error(w, "unknown", 400)
				}
			}))
			defer server.Close()
			cfg := Config{NewSessionEngine: EngineADK, DataDir: t.TempDir(), Provider: "openai", Model: "leadmodel", BaseURL: server.URL + "/v1", APIKey: "fixture", PermissionMode: permission, Budget: &budget,
				ModelOutputLimits: fixtureModelOutputLimits(128, "leadmodel", "scout", "reviewer", "reader"), ModelRoutes: map[string]harness.ModelRoute{},
				Subagents: &harness.SubagentsConfig{MaxConcurrent: &limit, MaxTasksPerRoot: &tasks, MaxDepth: &depth, CustomAgents: map[string]harness.AgentConfig{}},
			}
			for _, name := range []string{"scout", "reviewer", "reader"} {
				role := harness.AgentConfig{Model: name, Description: "scoped role", SystemPrompt: "private-instruction-" + name, Tools: []string{"task", "read_file", "write_file", "execute", "task_cancel", "background_agent", "secret_read"}}
				if name == "scout" {
					role.DelegateTo = []string{"reviewer"}
					if mode == "parent_denied" {
						role.Tools = []string{"task"}
					}
				}
				if name == "reviewer" {
					role.DelegateTo = []string{"reader"}
					if mode == "parent_denied" {
						role.DisallowedTools = []string{"task"}
					}
				}
				cfg.Subagents.CustomAgents[name] = role
				cfg.ModelRoutes[name] = harness.ModelRoute{Provider: "openai", Model: name, APIKey: "fixture", BaseURL: cfg.BaseURL}
			}
			c, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			x, err := c.NewSession(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			result, err := c.Run(ctx, x.ID, []harness.Content{{Type: "text", Text: "lead-private-input"}}, nil, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
				step := approvals.Add(1)
				if mode == "ask" && p.ToolName == "task" {
					if step == 1 && p.ToolCallID == "delegate-leadmodel" {
						return harness.AllowOnce, nil
					}
					if step == 2 && p.ToolCallID == "delegate-scout" {
						return harness.RejectOnce, nil
					}
				}
				t.Errorf("unexpected approval %d for %s/%s", step, p.ToolName, p.ToolCallID)
				return "", harness.ErrPermissionDenied
			})
			mu.Lock()
			defer mu.Unlock()
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			if _, stat := os.Stat(filepath.Join(workspace, "forbidden.txt")); !errors.Is(stat, os.ErrNotExist) {
				t.Errorf("unauthorized write: %v", stat)
			}
			if mode == "ask" {
				if err != nil || approvals.Load() != 2 || calls["reviewer"] != 0 || calls["scout"] != 2 || calls["leadmodel"] != 2 {
					t.Errorf("explicit delegation denial: approvals=%d calls=%v err=%v", approvals.Load(), calls, err)
				}
			} else if approvals.Load() != 0 {
				t.Error("child requested approval")
			}
			if calls["scout"] == 0 || (mode != "forged_role" && mode != "ask" && calls["reviewer"] == 0) {
				t.Fatalf("did not reach boundary: %v %v", calls, err)
			}
			if mode != "chain" {
				if calls["reader"] != 0 {
					t.Fatalf("exceeded boundary: %v", calls)
				}
				if mode == "model_quota" && (calls["reviewer"] != 1 || calls["scout"] != 1 || calls["leadmodel"] != 1) {
					t.Errorf("root budget exceeded: %v", calls)
				}
				return
			}
			if err != nil || calls["reader"] != 2 || calls["scout"] != 2 || calls["reviewer"] != 2 || calls["leadmodel"] != 2 {
				t.Fatalf("nested run: %v calls %v", err, calls)
			}
			root := result.Execution.RunID
			tree, err := c.TaskTree(ctx, x.ID, harness.TaskTreeQuery{RootID: root, Limit: 10})
			if err != nil || len(tree.Nodes) != 4 {
				t.Fatalf("tree size=%d error=%v", len(tree.Nodes), err)
			}
			byDepth := map[int]harness.TaskTreeNode{}
			for _, node := range tree.Nodes {
				byDepth[node.Depth] = node
			}
			for i, role := range []string{"scout", "reviewer", "reader"} {
				n := byDepth[i+1]
				if n.ParentID != byDepth[i].ID || n.Role != role || n.RootID != root || n.Mode != "foreground" || n.Status != "completed" || n.Result == nil || n.Result.Text != "complete-"+role {
					t.Fatalf("unexpected task tree at %d: %+v", i+1, n)
				}
			}
			snap, err := c.budgets.Snapshot(ctx, root)
			if err != nil || snap.ModelCalls != 8 || snap.ToolCalls != 4 || snap.SpentTokens != 960 || snap.HeldTokens != 0 {
				t.Fatalf("budget=%+v err=%v", snap, err)
			}
			rows, err := c.store.DB().QueryContext(ctx, `SELECT id,parent_id,depth,spec_json FROM harness_agent_invocations WHERE root_id=? ORDER BY depth`, root)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			parent, count := "", 0
			for rows.Next() {
				var id, p string
				var d int
				var raw []byte
				var spec agents.Spec
				if err := rows.Scan(&id, &p, &d, &raw); err != nil {
					t.Fatal(err)
				}
				count++
				if json.Unmarshal(raw, &spec) != nil || spec.Validate() != nil || p != parent || d != count || d > 3 || spec.Name != []string{"scout", "reviewer", "reader"}[d-1] {
					t.Fatalf("invalid invocation at depth %d", d)
				}
				parent = id
			}
			if count != 3 || rows.Err() != nil {
				t.Fatalf("registrations=%d rows=%v", count, rows.Err())
			}
		})
	}
}
