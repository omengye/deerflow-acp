package hosttools

import (
	"context"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
)

func TestAddReadOnlySubtaskBoundary(t *testing.T) {
	registry, err := agents.New(harness.SubagentsConfig{CustomAgents: map[string]harness.AgentConfig{
		"scout":    {Description: "read", SystemPrompt: "read", Tools: []string{"task"}, DelegateTo: []string{"reviewer"}},
		"reviewer": {Description: "review", SystemPrompt: "review"},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := registry.Resolve("scout", agents.Parent{Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	run := func(context.Context, string, string, string) (string, error) {
		t.Fatal("unauthorized dispatch")
		return "", nil
	}
	for _, kind := range []string{"valid", "nondelegated", "wrong_root", "missing_scope", "forged_parent", "forged_child", "depth", "denied", "team", "no_rejection_handler", "generic"} {
		t.Run(kind, func(t *testing.T) {
			in := agents.Invocation{RootID: "root", ID: "role", Depth: 1, Spec: spec}
			names := []string{"reviewer"}
			cfg := Config{Request: harness.RunRequest{RootBudgetID: "root", RoleTools: &spec.Tools}, Delegated: true, Policy: spec.Tools, Permission: func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				return harness.RejectOnce, nil
			}}
			switch kind {
			case "nondelegated":
				cfg.Delegated = false
			case "wrong_root":
				in.RootID = "different"
			case "missing_scope":
				cfg.Request.RoleTools = nil
			case "forged_parent":
				in.Spec.Name = "another"
			case "forged_child":
				names = append(names, "unrelated")
			case "depth":
				in.Depth = 3
			case "denied":
				cfg.Policy = harness.ToolPolicy{Allowlist: []string{}}
			case "team":
				cfg.Request.Session.Team = &harness.TeamBinding{}
			case "no_rejection_handler":
				cfg.Permission = nil
			}
			s, err := New(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "generic" {
				err = s.AddTask(names, run)
			} else {
				err = s.AddReadOnlySubtask(in, names, run)
			}
			if kind == "valid" {
				if err != nil || len(s.Tools) != 1 || s.Tools[0].Name() != "task" {
					t.Fatalf("valid edge missing: %v", err)
				}
				return
			}
			if !errors.Is(err, harness.ErrPermissionDenied) || len(s.Tools) != 0 {
				t.Errorf("unsafe task admission: %v", err)
			}
		})
	}
}
