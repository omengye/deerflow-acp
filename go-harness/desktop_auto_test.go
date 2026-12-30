package deerflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	pr "github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

// Exercise the native tool, receipt store and policy broker together. The
// fixture executable never interprets a script or contacts a remote provider.
func TestDesktopAutoProjectScript(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"complete", "edited", "edit_unread", "edit_changed", "edit_partial", "changed", "unread", "bridge", "unverified", "masked", "new_run"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			if scenario != "unverified" {
				ctx = hr.WithWorkspaceApprovals(ctx)
			}
			if scenario == "bridge" {
				ctx = hr.WithApprovalCeiling(ctx, "auto")
			}
			dir := t.TempDir()
			const name = "setup.ps1"
			const script = "Write-Output 'fixture'\n"
			editing := scenario == "edited" || scenario == "edit_unread" || scenario == "edit_changed" || scenario == "edit_partial"
			read := scenario != "unread" && scenario != "edit_unread"
			expected := script
			if editing {
				expected = "Write-Output 'updated'\n"
			}
			// Verified desktop Auto reviews the exact file as it exists at
			// review time, including edits made before the command was requested.
			canReview := scenario != "bridge" && scenario != "unverified" && scenario != "masked"
			body := script
			if scenario == "edit_partial" {
				body += "Write-Output 'second line'\n"
			}
			wantEvidence := expected + body[len(script):]
			if scenario == "changed" || scenario == "edit_changed" {
				wantEvidence = "changed"
			}
			if scenario == "masked" {
				body = "$password='fixture-only'\n"
			}
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			var calls, reviews, human atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Stream   bool
					Messages []struct{ Role, Content string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if len(req.Messages) == 2 && req.Messages[0].Content == pr.Instruction {
					reviews.Add(1)
					var e pr.Evidence
					if !canReview || json.Unmarshal([]byte(req.Messages[1].Content), &e) != nil || len(e.Operations) != 1 || e.Operations[0].Scripts[name] != wantEvidence {
						t.Error("unexpected script evidence or origin")
					}
					skillToolResponse(w, req.Stream, "", "", `[{"id":"1","decision":"ALLOW","reason":"in_scope"}]`)
					return
				}
				n := calls.Add(1)
				if read {
					if n == 1 {
						args := `{"path":"setup.ps1"}`
						if scenario == "edit_partial" {
							args = `{"path":"setup.ps1","offset":1,"limit":1}`
						}
						skillToolResponse(w, req.Stream, "read_file", args, "", "read")
						return
					}
					n--
				}
				if editing {
					if n == 1 {
						args, _ := json.Marshal(map[string]string{"path": name, "old_text": "fixture", "new_text": "updated", "expected_version": pr.Digest(body)})
						skillToolResponse(w, req.Stream, "edit_file", string(args), "", "edit")
						return
					}
					n--
				}
				if scenario == "new_run" {
					n--
				}
				switch n {
				case 1:
					if scenario == "changed" || scenario == "edit_changed" {
						if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
							t.Error(err)
						}
					}
					raw, _ := json.Marshal(map[string]any{"executable": exe, "args": []string{"-test.run=^TestSDKCommandProcessFixture$", "--", "ok", "./setup.ps1"}})
					skillToolResponse(w, req.Stream, "execute", string(raw), "", "build")
				default:
					skillToolResponse(w, req.Stream, "", "", "done")
				}
			}))
			defer provider.Close()
			c, err := Open(ctx, Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", DisableSubagents: true, PermissionMode: harness.PermissionModeAuto,
				Sandbox: harness.SandboxConfig{Enabled: true, Provider: harness.SandboxLocal, AllowedExecutables: []string{exe}, Environment: map[string]string{"DEERFLOW_SDK_COMMAND_FIXTURE": "1"}, Limits: harness.CommandLimits{Timeout: 15 * time.Second}}})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			x, err := c.NewSession(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			run := func() {
				t.Helper()
				_, err = c.Run(ctx, x.ID, []harness.Content{{Type: "text", Text: "Build this project"}}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
					human.Add(1)
					return harness.RejectOnce, nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			run()
			if scenario == "new_run" {
				run()
			}
			page, err := c.service.Store.PermissionAuditPage(ctx, hr.AuditFilter{}, c.audit.Policy())
			if err != nil || len(page.Tasks) == 0 {
				t.Fatal(page, err)
			}
			var build hr.AuditEntry
			for _, task := range page.Tasks {
				for _, entry := range task.Entries {
					if entry.Tool == "execute" {
						build = entry
					}
				}
			}
			_, effect := os.Stat(filepath.Join(dir, "command-effect"))
			if editing && scenario != "edit_changed" {
				b, err := os.ReadFile(path)
				if err != nil || string(b) != expected+body[len(script):] {
					t.Fatalf("native edit failed: %q, %v", b, err)
				}
			}
			if canReview {
				if human.Load() != 0 || reviews.Load() != 1 || effect != nil || build.Route != "ai_review" || build.Scripts != 1 || !build.Verified || build.Outcome != "completed" {
					t.Fatalf("reviews=%d manual=%d effect=%v audit=%+v", reviews.Load(), human.Load(), effect, build)
				}
			} else if human.Load() != 1 || reviews.Load() != 0 || !os.IsNotExist(effect) || page.Stats.Batches != 0 || build.Route != "human_review" || build.Review == nil || build.Review.Reason != "local_missing_evidence" {
				t.Fatalf("reviews=%d manual=%d effect=%v audit=%+v review=%+v", reviews.Load(), human.Load(), effect, build, build.Review)
			}
		})
	}
}

func TestDesktopAutoPresentationBoundary(t *testing.T) {
	for _, tc := range []struct {
		scenario, route string
		reviews, human  int32
	}{
		{"local", "policy_allow", 0, 0},
		{"bridge", "human_review", 1, 1},
		{"unverified", "human_review", 1, 1},
		{"ask", "human_review", 0, 1},
		{"full_access", "full_access", 0, 0},
		{"rule_ask", "human_review", 0, 1},
		{"path_deny", "policy_deny", 0, 0},
		{"missing", "human_review", 1, 1},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			ctx := t.Context()
			if tc.scenario != "unverified" {
				ctx = hr.WithWorkspaceApprovals(ctx)
			}
			if tc.scenario == "bridge" {
				ctx = hr.WithApprovalCeiling(ctx, "auto")
			}
			dir := t.TempDir()
			output := filepath.Join(dir, ".deerflow", "outputs")
			if err := os.MkdirAll(output, 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"one.txt", "two.txt"} {
				if tc.scenario == "missing" && name == "two.txt" {
					continue
				}
				if err := os.WriteFile(filepath.Join(output, name), []byte("result"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var calls, reviews, human atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Stream   bool
					Messages []struct{ Role, Content string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if len(req.Messages) == 2 && req.Messages[0].Content == pr.Instruction {
					reviews.Add(1)
					skillToolResponse(w, req.Stream, "", "", `[{"id":"1","decision":"ASK","reason":"missing_evidence"}]`)
				} else if calls.Add(1) == 1 {
					skillToolResponse(w, req.Stream, "present_files", `{"paths":[".deerflow/outputs/one.txt","/mnt/user-data/outputs/two.txt"]}`, "", "present-"+strconv.Itoa(int(calls.Load())))
				} else {
					skillToolResponse(w, req.Stream, "", "", "done")
				}
			}))
			defer provider.Close()
			cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", DisableSubagents: true, PermissionMode: harness.PermissionModeAuto}
			switch tc.scenario {
			case "ask", "full_access":
				cfg.PermissionMode = harness.PermissionMode(tc.scenario)
			case "rule_ask":
				cfg.PermissionRules = harness.PermissionRuleSet{{Tool: "present_files", Action: harness.PermissionActionAsk}}
			case "path_deny":
				cfg.PermissionRules = harness.PermissionRuleSet{{Tool: "present_files", PathPattern: ".deerflow/outputs/two.txt", Action: harness.PermissionActionDeny}}
			}
			c, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			x, err := c.NewSession(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			var delivered atomic.Int32
			_, err = c.Run(ctx, x.ID, []harness.Content{{Type: "text", Text: "Show my reports"}}, func(_ context.Context, e harness.RunEvent) error {
				if e.Kind == "tool_end" && e.ToolName == "present_files" && e.Status == "completed" {
					delivered.Store(int32(len(e.Content)))
				}
				return nil
			}, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				human.Add(1)
				return harness.RejectOnce, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			page, err := c.service.Store.PermissionAuditPage(ctx, hr.AuditFilter{}, c.audit.Policy())
			if err != nil || len(page.Tasks) != 1 || len(page.Tasks[0].Entries) != 1 {
				t.Fatal(page, err)
			}
			entry := page.Tasks[0].Entries[0]
			wantFiles := int32(0)
			if tc.route == "policy_allow" || tc.route == "full_access" {
				wantFiles = 2
			}
			if reviews.Load() != tc.reviews || human.Load() != tc.human || entry.Route != tc.route || delivered.Load() != wantFiles || page.Stats.Asked != int(tc.reviews) || page.Stats.Batches != int(tc.reviews) {
				t.Fatalf("reviews=%d manual=%d files=%d entry=%+v totals=%+v", reviews.Load(), human.Load(), delivered.Load(), entry, page.Stats)
			}
		})
	}
}
