package hosttools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/genai"
)

func (e *entry) durableWait(name string) bool {
	t, ok := e.base.(interface{ DurableTaskWait() bool })
	return e.trusted && name == "task_wait" && ok && t.DurableTaskWait()
}

// Use the host's task fields as the native response object. Wrapping that
// JSON in a result string hides the opaque task ID and version from the
// next model step and changes the task_wait protocol.
func taskResult(text string) map[string]any {
	var fields map[string]any
	if json.Unmarshal([]byte(text), &fields) == nil && fields != nil {
		return fields
	}
	return map[string]any{"status": "ready", "result": text}
}

func (s *Set) validWait(w interaction.TaskWait) bool {
	req := s.cfg.Request
	return w.SessionID == req.Session.ID && w.RunID == req.RunID && w.RootBudgetID != "" && w.RootBudgetID == req.RootBudgetID && w.TaskID != "" && w.AfterVersion > 0 && w.CallID != ""
}

func (s *Set) waitResult(ctx agent.Context, p harness.PermissionRequest, result string, err error) (map[string]any, error) {
	if err == nil {
		return s.textResult(ctx, p, result)
	}
	var pending *interaction.PendingTaskWait
	if !errors.As(err, &pending) {
		return nil, maskedError(err)
	}
	w := pending.Wait
	if !s.validWait(w) || w.CallID != ctx.FunctionCallID() {
		return nil, harness.ErrTaskOriginConflict
	}
	if err := s.guard.KeepTaskWait(w); err != nil {
		return nil, err
	}
	ctx.Actions().SkipSummarization = true
	return map[string]any{"status": "pending"}, nil
}

// ResumeWaits accepts only the runtime's trusted task manifest and readiness
// map. Re-read terminal results through the original host tool. Do not issue
// another tool admission, external task start, grant or budget reservation.
func (s *Set) ResumeWaits(ctx context.Context, saved []interaction.TaskWaitBinding, hooks *interaction.ExecutionHooks, allowDefer ...bool) ([]*genai.Part, error) {
	if len(saved) == 0 {
		if hooks != nil && len(hooks.WaitTargets) > 0 {
			return nil, harness.ErrExecutionConflict
		}
		return nil, nil
	}
	e := s.local["task_wait"]
	if s.guard == nil || hooks == nil || !hooks.TaskWaitsEnabled || hooks.Broker == nil || e == nil || !e.durableWait("task_wait") || !s.allows("task_wait", true, "", "") {
		return nil, harness.ErrPermissionDenied
	}
	waitTool, ok := e.base.(hosttool.TextTool)
	if !ok {
		return nil, harness.ErrResourcesIncompatible
	}
	seen := make(map[string]bool, len(saved))
	for _, b := range saved {
		id, w := b.NativeInterruptID, b.Wait
		_, collision := hooks.Targets[id]
		if !s.validWait(w) || id != w.CallID || seen[id] || collision {
			return nil, harness.ErrTaskOriginConflict
		}
		seen[id] = true
		if target, ready := hooks.WaitTargets[id]; ready && target != w {
			return nil, harness.ErrTaskOriginConflict
		}
	}
	for id := range hooks.WaitTargets {
		if !seen[id] {
			return nil, harness.ErrExecutionConflict
		}
	}
	// ADK's continuation contract closes all LROs together. During a mixed
	// resume approvals or nested delegation wakeups/cancellations may run
	// first while parent dependencies remain unfinished.
	deferAllowed := len(hooks.Targets) > 0 || len(hooks.Cancellations) > 0 || (len(allowDefer) > 0 && allowDefer[0])
	if len(hooks.WaitTargets) != len(saved) {
		if !deferAllowed {
			return nil, harness.ErrExecutionWaitingInput
		}
		for _, b := range saved {
			if err := s.guard.KeepTaskWait(b.Wait); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	parts := make([]*genai.Part, 0, len(saved))
	for _, b := range saved {
		w := b.Wait
		raw, err := json.Marshal(map[string]any{"taskId": w.TaskID, "afterVersion": w.AfterVersion})
		if err != nil {
			return nil, err
		}
		hostCtx := interaction.WithToolCallID(ctx, w.CallID)
		output, err := waitTool.Run(hostCtx, string(raw))
		if err != nil {
			return nil, maskedError(err)
		}
		clean := secrets.MaskOutput(strings.ToValidUTF8(output, "\ufffd"))
		preview, err := s.preview(ctx, harness.PermissionRequest{SessionID: w.SessionID, ToolCallID: w.CallID, ToolName: "task_wait", TrustedBuiltin: true}, clean)
		if err != nil {
			return nil, err
		}
		parts = append(parts, &genai.Part{FunctionResponse: &genai.FunctionResponse{ID: w.CallID, Name: "task_wait", Response: taskResult(preview)}})
	}
	return parts, nil
}
