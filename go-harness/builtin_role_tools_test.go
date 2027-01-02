package deerflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestBuiltinEngineRoleResources(t *testing.T) {
	for _, kind := range []string{"task", "background_agent"} {
		for _, allow := range []bool{true, false} {
			name := "allowed"
			if !allow {
				name = "hidden"
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				workspace, cfg := skillFixture(t)
				cfg.Instruction = "GLOBAL_ROLE_REQUIREMENT"
				cfg.NewSessionEngine = EngineADK
				cfg.Skills.Install = []harness.SkillInstall{{SourceID: "project", Directory: "research", Enabled: true}}
				cfg.DisableSubagents = false
				cfg.PermissionMode = harness.PermissionModeFullAccess
				var parent, child atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						Model    string
						Stream   bool
						Tools    []struct{ Function struct{ Name string } }
						Messages []struct{ Role, Content string }
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						http.Error(w, "fixture", 400)
						return
					}
					if req.Model == "parent" {
						if parent.Add(1) == 1 {
							args := `{"subagent_type":"scoped","prompt":"Read the source","description":"Scoped read"}`
							if kind == "background_agent" {
								args = `{"role":"scoped","instruction":"Read the source"}`
							}
							skillToolResponse(w, req.Stream, kind, args, "", "delegate")
						} else {
							skillToolResponse(w, req.Stream, "", "", "Submitted.")
						}
						return
					}
					var content strings.Builder
					for _, m := range req.Messages {
						content.WriteString(m.Content)
					}
					s := content.String()
					if req.Model != "child" || !strings.Contains(s, cfg.Instruction) || !strings.Contains(s, "LOCAL_ROLE_REQUIREMENT") {
						t.Error("missing role or host instructions")
					}
					tools := map[string]bool{}
					for _, tool := range req.Tools {
						tools[tool.Function.Name] = true
					}
					if tools["skill"] != allow || tools["read_skill_file"] != allow || !tools["view_image"] || tools["write_file"] || tools["load_skill"] {
						t.Errorf("wrong role tools: %v", tools)
					}
					n := child.Add(1)
					if !allow {
						if strings.Contains(s, "Research a source") || strings.Contains(s, "BODY_ONLY_AFTER_LOAD") {
							t.Error("private skill leaked")
						}
						skillToolResponse(w, req.Stream, "", "", "No access.")
						return
					}
					switch n {
					case 1:
						if strings.Contains(s, "BODY_ONLY_AFTER_LOAD") {
							t.Error("premature skill body")
						}
						skillToolResponse(w, req.Stream, "skill", `{"skill":"research"}`, "", "load-research")
					case 2:
						if !strings.Contains(s, "BODY_ONLY_AFTER_LOAD") {
							t.Error("missing skill body")
						}
						skillToolResponse(w, req.Stream, "read_skill_file", `{"skill":"research","path":"guide.txt"}`, "", "read-guide")
					case 3:
						if !strings.Contains(s, "PINNED_REFERENCE") {
							t.Error("missing skill file")
						}
						skillToolResponse(w, req.Stream, "", "", "Read complete.")
					default:
						t.Errorf("extra child request %d", n)
						http.Error(w, "fixture", 400)
					}
				}))
				defer server.Close()
				cfg.Model, cfg.Provider, cfg.APIKey, cfg.BaseURL = "parent", "openai", "fixture", server.URL+"/v1"
				cfg.Media.VisionModels = []string{"child"}
				cfg.ModelRoutes = map[string]harness.ModelRoute{"child": {Provider: "openai", Model: "child", BaseURL: cfg.BaseURL, APIKey: "fixture"}}
				selected := []string{}
				if allow {
					selected = []string{"research"}
				}
				cfg.Subagents = &harness.SubagentsConfig{CustomAgents: map[string]harness.AgentConfig{"scoped": {Description: "Scoped read", SystemPrompt: "LOCAL_ROLE_REQUIREMENT", Model: "child", Skills: selected, Tools: []string{"skill", "read_skill_file", "view_image"}}}}
				c := openEngineTest(t, cfg)
				defer c.Close()
				sess, err := c.NewSession(ctx, workspace)
				if err != nil {
					t.Fatal(err)
				}
				res, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "Delegate the read"}}, nil, nil)
				if err != nil || res.Execution == nil || res.Execution.Status != harness.ExecutionCompleted {
					t.Fatalf("foreground=%+v err=%v", res.Execution, err)
				}
				if kind == "background_agent" {
					list, err := c.BackgroundTasks(ctx, sess.ID, "", 5)
					if err != nil || len(list) != 1 {
						t.Fatalf("tasks=%d err=%v", len(list), err)
					}
					task := list[0]
					for task.Status == "pending" || task.Status == "running" {
						task, err = c.WaitBackgroundTask(ctx, sess.ID, task.ID, task.Version)
						if err != nil {
							t.Fatal(err)
						}
					}
					if task.Status != "completed" {
						t.Fatalf("background %s: %s", task.Status, task.Error)
					}
				}
				want := int32(1)
				if allow {
					want = 3
				}
				if parent.Load() != 2 || child.Load() != want {
					t.Fatalf("parent=%d child=%d", parent.Load(), child.Load())
				}
			})
		}
	}
}

func TestBuiltinForegroundGeneralPurposeAutoBash(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	workspace, cfg := skillFixture(t)
	cfg.NewSessionEngine = EngineADK
	cfg.DisableSubagents = false
	cfg.PermissionMode = harness.PermissionModeAuto
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Sandbox = harness.SandboxConfig{Enabled: true, Provider: harness.SandboxLocal, AllowedExecutables: []string{exe}}
	cfg.BuiltinTools = []harness.BuiltinToolConfig{{Name: "web_search"}}
	var parent, child atomic.Int32
	var seenBash, seenExecute, seenWebSearch atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model  string
			Stream bool
			Tools  []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "fixture", 400)
			return
		}
		if parent.Add(1) == 1 {
			skillToolResponse(w, req.Stream, "task", `{"subagent_type":"general-purpose","prompt":"Check tools","description":"Check"}`, "", "call-gp")
			return
		}
		if child.Add(1) == 1 {
			for _, item := range req.Tools {
				switch item.Function.Name {
				case "bash":
					seenBash.Store(true)
				case "execute":
					seenExecute.Store(true)
				case "web_search":
					seenWebSearch.Store(true)
				}
			}
			skillToolResponse(w, req.Stream, "", "", "General-purpose finished.")
			return
		}
		skillToolResponse(w, req.Stream, "", "", "Parent finished.")
	}))
	defer server.Close()
	cfg.Model, cfg.Provider, cfg.APIKey, cfg.BaseURL = "main", "openai", "fixture", server.URL+"/v1"
	c := openEngineTest(t, cfg)
	defer c.Close()
	sess, err := c.NewSession(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "Run general-purpose"}}, nil, func(_ context.Context, _ harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.AllowOnce, nil
	})
	if err != nil || res.Execution == nil || res.Execution.Status != harness.ExecutionCompleted {
		t.Fatalf("run=%+v err=%v", res.Execution, err)
	}
	if !seenExecute.Load() || !seenWebSearch.Load() {
		t.Fatalf("general-purpose foreground subagent under Auto missing tools (execute=%v bash=%v web_search=%v)", seenExecute.Load(), seenBash.Load(), seenWebSearch.Load())
	}
}
