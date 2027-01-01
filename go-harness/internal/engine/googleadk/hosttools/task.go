package hosttools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool/functiontool"
)

// Google JSON Schema and the older generator use different description tags.
// The Go conversion below keeps the wire fields and host validation identical.
type handoff struct {
	Goal               string   `json:"goal" jsonschema:"Specific child goal within the approved task"`
	Constraints        []string `json:"constraints,omitempty"`
	AcceptanceCriteria []string `json:"acceptanceCriteria,omitempty"`
	ArtifactRefs       []string `json:"artifactRefs,omitempty"`
}

type taskInput struct {
	Role        string   `json:"subagent_type"`
	Prompt      string   `json:"prompt"`
	Description string   `json:"description,omitempty"`
	Handoff     *handoff `json:"handoff,omitempty"`
}

// AddTask keeps the SDK's single task name and its pre-dispatch approval
// identity. The model never selects a model endpoint or supplies a tool policy.
func (s *Set) AddTask(names []string, run func(context.Context, string, string, string) (string, error)) error {
	if len(names) == 0 || !s.allows("task", true, "", "") {
		return nil
	}
	if s.cfg.Delegated {
		return harness.ErrPermissionDenied
	}
	return s.addTask(names, run)
}

// AddReadOnlySubtask is restricted to a foreground role's explicit outgoing
// edges. Policy, tool identity and grant checks still run at dispatch.
func (s *Set) AddReadOnlySubtask(parent agents.Invocation, names []string, run func(context.Context, string, string, string) (string, error)) error {
	c := s.cfg
	if !c.Delegated || c.Request.Session.TeamControlled() || c.Secrets != nil || c.Permission == nil || c.Request.RoleTools == nil ||
		parent.ID == "" || parent.Depth < 1 || parent.Depth >= 3 || parent.RootID == "" || parent.RootID != c.Request.RootBudgetID ||
		parent.Spec.Validate() != nil || !parent.Spec.Tools.Allows("task") || !s.allows("task", true, "", "") || len(names) == 0 {
		return harness.ErrPermissionDenied
	}
	for _, name := range names {
		if !slices.Contains(parent.Spec.DelegateTo, name) {
			return harness.ErrPermissionDenied
		}
	}
	return s.addTask(names, run)
}

func (s *Set) addTask(names []string, run func(context.Context, string, string, string) (string, error)) error {
	if s.local["task"] != nil || run == nil {
		return harness.ErrInvalidInput
	}
	names = slices.Clone(names)
	slices.Sort(names)
	item, err := functiontool.New(functiontool.Config{Name: "task", Description: "Delegate an isolated read-only foreground request to one of: " + strings.Join(names, ", ") + ". Delegated roles cannot request new approvals."},
		func(ctx agent.Context, _ taskInput) (map[string]any, error) {
			p, err := s.guard.Claim(ctx, "task")
			if err != nil {
				return nil, err
			}
			var v taskInput
			if p.ID == "" || !p.TrustedBuiltin || (s.cfg.Delegated && !secrets.Disallowed(ctx)) || json.Unmarshal(p.Arguments, &v) != nil || !slices.Contains(names, v.Role) || strings.TrimSpace(v.Prompt) == "" {
				return nil, harness.ErrPermissionDenied
			}
			if v.Handoff != nil {
				v.Prompt, err = (*harness.Delegation)(v.Handoff).Instruction(v.Prompt)
				if err != nil {
					return nil, err
				}
			}
			text, err := run(ctx, p.ToolCallID, v.Role, v.Prompt)
			if err != nil {
				return nil, maskedError(err)
			}
			if v.Handoff != nil {
				text = harness.FormatDelegationReport(text)
			}
			return s.textResult(ctx, p, text)
		})
	if err != nil {
		return err
	}
	s.local["task"] = &entry{trusted: true, item: item}
	s.Tools = append(s.Tools, item)
	return nil
}
