package hosttools

import (
	"encoding/json"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool/functiontool"
)

type todoList struct {
	Todos []struct {
		Content    string `json:"content"`
		ActiveForm string `json:"activeForm,omitempty"`
		Status     string `json:"status" jsonschema:"pending, in_progress, or completed"`
	} `json:"todos"`
}

// AddTodos exposes a plan only to the lead. Children cannot overwrite the
// operator's plan. A proposed call, including a pending confirmation, emits
// no plan event until the guard grants the exact call at dispatch.
func (s *Set) AddTodos(emit harness.EventHandler) error {
	const name = "write_todos"
	if s.cfg.Delegated || !s.allows(name, true, "", "") {
		return nil
	}
	if s.local[name] != nil || emit == nil {
		return harness.ErrInvalidInput
	}
	item, err := functiontool.New(functiontool.Config{Name: name, Description: "Replace the current work plan with the complete list of tasks and their statuses. Send an empty list to clear it."},
		func(ctx agent.Context, _ todoList) (map[string]any, error) {
			req, err := s.guard.Claim(ctx, name)
			if err != nil {
				return nil, err
			}
			if req.ID == "" || !req.TrustedBuiltin || req.MCPServer != "" || req.MCPTool != "" {
				return nil, harness.ErrPermissionDenied
			}
			var input todoList
			if json.Unmarshal(req.Arguments, &input) != nil || input.Todos == nil {
				return nil, harness.MarkToolNotExecuted(harness.ErrInvalidInput)
			}
			plan := make([]harness.PlanEntry, 0, len(input.Todos))
			for _, t := range input.Todos {
				if strings.TrimSpace(t.Content) == "" || (t.Status != "pending" && t.Status != "in_progress" && t.Status != "completed") {
					return nil, harness.MarkToolNotExecuted(harness.ErrInvalidInput)
				}
				plan = append(plan, harness.PlanEntry{Content: secrets.MaskOutput(t.Content), Status: t.Status, Priority: "medium"})
			}
			raw, err := json.Marshal(plan)
			if err != nil {
				return nil, err
			}
			result, err := s.textResult(ctx, req, string(raw))
			if err != nil {
				return nil, err
			}
			if err := emit(ctx, harness.RunEvent{SessionID: req.SessionID, RunID: req.RunID, Kind: "plan_update", Plan: plan}); err != nil {
				return nil, err
			}
			return result, nil
		})
	if err != nil {
		return err
	}
	s.local[name] = &entry{trusted: true, item: item}
	s.Tools = append(s.Tools, item)
	return nil
}
