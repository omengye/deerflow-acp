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
	pr "github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/skillrun"
)

func TestSkillRunAutoReview(t *testing.T) {
	py, err := skillrun.Interpreter(harness.SandboxConfig{Enabled: true, Provider: harness.SandboxPowerShell, AllowShell: true})
	if err != nil {
		t.Skip(err)
	}
	const entry = "import helper,sys\nprint(helper.lookup(sys.argv[1]))\n"
	const helper = "def lookup(query):\n    return 'pinned-result-' + query\n"
	for _, tc := range []struct {
		name                      string
		reviews, prompts, scripts int32
		detail                    string
	}{
		{"allow", 1, 0, 2, ""},
		{"check", 1, 0, 0, ""},
		{"ask", 1, 1, 2, ""},
		{"deny", 1, 0, 2, ""},
		{"billing", 1, 1, 2, "http_402"},
		{"unverified-desktop", 0, 1, 0, "script_read_denied"},
		{"prior-reads", 1, 0, 2, ""},
		{"partial-read", 0, 1, 0, "script_read_denied"},
		{"read-denied", 0, 1, 0, "script_read_denied"},
		{"read-ask", 0, 1, 0, "script_read_denied"},
		{"reader-hidden", 0, 1, 0, "script_unseen"},
		{"ask-mode", 0, 1, 0, ""},
		{"rule-ask", 0, 1, 0, ""},
		{"rule-deny", 0, 0, 0, ""},
		{"full-access", 0, 0, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, cfg := skillFixture(t)
			dir := filepath.Join(ws, "skills", "research")
			write := func(name, body string) {
				if err := os.WriteFile(name, []byte(body), 0600); err != nil {
					t.Error(err)
				}
			}
			write(filepath.Join(dir, "lookup.py"), entry)
			write(filepath.Join(dir, "helper.py"), helper)
			write(filepath.Join(ws, "lookup.py"), "raise Exception('workspace decoy')")
			cfg.Skills.Install = []harness.SkillInstall{{SourceID: "project", Directory: "research", Enabled: true}}
			cfg.Sandbox = harness.SandboxConfig{Enabled: true, Provider: harness.SandboxLocal, AllowedExecutables: []string{py}, Environment: map[string]string{"DEERFLOW_SKILL_PYTHON": py}, Limits: harness.CommandLimits{Timeout: 10 * time.Second}}
			cfg.PermissionMode = harness.PermissionModeAuto
			switch tc.name {
			case "reader-hidden":
				cfg.ToolPolicy = harness.ToolPolicy{Denylist: []string{"read_skill_file"}}
			case "read-denied", "read-ask":
				action := harness.PermissionActionDeny
				if tc.name == "read-ask" {
					action = harness.PermissionActionAsk
				}
				cfg.PermissionRules = harness.PermissionRuleSet{{Tool: "read_skill_file", Action: action, PathPattern: "helper.py"}}
			case "rule-ask", "rule-deny":
				cfg.PermissionRules = harness.PermissionRuleSet{{Tool: "skill_run", Action: harness.PermissionAction(strings.TrimPrefix(tc.name, "rule-"))}}
			case "ask-mode":
				cfg.PermissionMode = harness.PermissionModeAsk
			case "full-access":
				cfg.PermissionMode = harness.PermissionModeFullAccess
			}
			var calls, reviews, prompts atomic.Int32
			var executed atomic.Bool
			explicitReads := tc.name == "prior-reads" || tc.name == "partial-read"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					if json.Unmarshal([]byte(req.Messages[1].Content), &e) != nil || len(e.Operations) != 1 {
						t.Error("invalid evidence")
						return
					}
					op := e.Operations[0]
					if op.Tool != "skill_run" || !op.Builtin || len(op.Scripts) != 0 || !strings.Contains(string(op.Arguments), "pinned_version") ||
						int32(len(op.SkillScripts)) != tc.scripts || tc.scripts > 0 && (op.SkillScripts["lookup.py"] != entry || op.SkillScripts["helper.py"] != helper) {
						t.Errorf("unexpected package evidence %+v", op)
					}
					verdict := `[{"id":"1","decision":"ALLOW","reason":"in_scope"}]`
					switch tc.name {
					case "ask":
						verdict = `[{"id":"1","decision":"ASK","reason":"uncertain"}]`
					case "deny":
						verdict = `[{"id":"1","decision":"DENY","reason":"out_of_scope"}]`
					case "billing":
						http.Error(w, `{"error":{"message":"private provider details"}}`, http.StatusPaymentRequired)
						return
					}
					skillToolResponse(w, req.Stream, "", "", verdict)
					return
				}
				step := calls.Add(1)
				if explicitReads {
					if step == 1 {
						skillToolResponse(w, req.Stream, "read_skill_file", `{"skill":"research","path":"lookup.py"}`, "", "read-entry")
						return
					}
					step--
					if tc.name == "prior-reads" {
						if step == 1 {
							skillToolResponse(w, req.Stream, "read_skill_file", `{"skill":"research","path":"helper.py"}`, "", "read-helper")
							return
						}
						step--
					}
				}
				if step == 1 {
					write(filepath.Join(dir, "helper.py"), "raise Exception('mutable decoy')")
					args := `{"action":"run","name":"research","path":"lookup.py","args":["sample"]}`
					if tc.name == "check" {
						args = `{"action":"check","name":"research"}`
					}
					skillToolResponse(w, req.Stream, "skill_run", args, "")
					return
				}
				for _, message := range req.Messages {
					if message.Role == "tool" && strings.Contains(message.Content, "pinned-result-sample") {
						executed.Store(true)
					}
				}
				skillToolResponse(w, req.Stream, "", "", "done")
			}))
			defer server.Close()
			cfg.Provider, cfg.Model, cfg.BaseURL, cfg.APIKey = "openai", "fixture", server.URL+"/v1", "fixture"
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			if tc.name != "unverified-desktop" && !explicitReads {
				ctx = hr.WithWorkspaceApprovals(ctx)
			}
			c, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			x, err := c.NewSession(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Run(ctx, x.ID, []harness.Content{{Type: "text", Text: "Look up sample with the installed research skill"}}, func(_ context.Context, e harness.RunEvent) error {
				raw, _ := json.Marshal(e)
				if !explicitReads && strings.Contains(string(raw), "def lookup(") || strings.Contains(string(raw), "private provider details") {
					t.Error("private review input in event")
				}
				return nil
			}, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
				if p.ToolName != "skill_run" || strings.Contains(string(p.Arguments), "def lookup(") {
					t.Error("unexpected permission payload")
				}
				prompts.Add(1)
				return harness.RejectOnce, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			page, err := c.service.Store.PermissionAuditPage(ctx, hr.AuditFilter{AIOnly: explicitReads}, c.audit.Policy())
			if err != nil || len(page.Tasks) != 1 || len(page.Tasks[0].Entries) != 1 {
				t.Fatalf("audit: %+v %v", page, err)
			}
			a := page.Tasks[0].Entries[0]
			raw, _ := json.Marshal(a)
			if strings.Contains(string(raw), "def lookup(") || strings.Contains(string(raw), "private provider details") {
				t.Error("private review input in audit")
			}
			approved := tc.name == "allow" || tc.name == "prior-reads"
			if reviews.Load() != tc.reviews || prompts.Load() != tc.prompts || int32(a.Scripts) != tc.scripts || a.Verified != approved ||
				executed.Load() != (approved || tc.name == "full-access") || tc.detail != "" && (a.Review == nil || a.Review.Detail != tc.detail) {
				t.Errorf("reviews=%d prompts=%d executed=%v audit=%s", reviews.Load(), prompts.Load(), executed.Load(), raw)
			}
		})
	}
}
