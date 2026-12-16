package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	acp "github.com/coder/acp-go-sdk"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

const (
	getExecutionMethod       = "_deerflow/executions/get"
	resumeExecutionMethod    = "_deerflow/executions/resume"
	cancelExecutionMethod    = "_deerflow/executions/cancel"
	updatedExecutionMethod   = "_deerflow/executions/updated"
	executionWaitingCode     = -32012
	executionConflictCode    = -32013
	executionUnresumableCode = -32014
	subagentLeaseLostCode    = -32034
	executionCleanupCode     = -32035
)

func executionCapabilities() map[string]any {
	return map[string]any{"version": 1, "getMethod": getExecutionMethod, "resumeMethod": resumeExecutionMethod, "cancelMethod": cancelExecutionMethod, "updatedNotification": updatedExecutionMethod, "automaticTaskWaits": true, "lifecycleNotifications": true}
}

func executionRecoveryError(code int) error {
	kind, message := "execution_waiting_input", "The previous execution still owns this session. Read its current state to see the available actions."
	if code == executionConflictCode {
		kind, message = "execution_conflict", "Execution state changed. Read the current state and use its version for the next request."
	} else if code == executionUnresumableCode {
		kind, message = "execution_unresumable", "The previous execution cannot resume safely with its current checkpoint, resources, or tool evidence. Its execution records were preserved and no tool was replayed."
	}
	return &protocol.Error{Code: code, Message: message, Data: map[string]any{"kind": kind, "getMethod": getExecutionMethod, "resumeMethod": resumeExecutionMethod, "cancelMethod": cancelExecutionMethod, "automaticReplay": false}}
}

type executionRequest struct {
	SessionID       string `json:"sessionId"`
	RunID           string `json:"runId"`
	ExpectedVersion int64  `json:"expectedVersion"`
}

func decodeExecutionRequest(method string, raw json.RawMessage) (executionRequest, error) {
	var req executionRequest
	invalid := rpcError(protocol.InvalidParams, "Invalid execution request parameters")
	if len(raw) > 4096 || rejectDuplicateKeys(raw) != nil {
		return req, invalid
	}
	keys := []string{"sessionId", "runId"}
	if method != getExecutionMethod {
		keys = append(keys, "expectedVersion")
	}
	fields, err := strictObject(raw, keys...)
	if err != nil || json.Unmarshal(raw, &req) != nil || !validID(req.SessionID, 256) {
		return req, invalid
	}
	_, hasRunID := fields["runId"]
	if (hasRunID || method != getExecutionMethod) && !validID(req.RunID, 256) {
		return req, invalid
	}
	if method != getExecutionMethod && req.ExpectedVersion < 1 {
		return req, invalid
	}
	return req, nil
}

func (a *Agent) executionRequest(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	req, err := decodeExecutionRequest(method, raw)
	if err != nil {
		return nil, err
	}
	if !a.service.DurableExecutionsEnabled() {
		return nil, rpcError(protocol.MethodNotFound, "Durable execution is not available for this engine")
	}
	switch method {
	case getExecutionMethod:
		state, err := a.service.Execution(ctx, a.owner, req.SessionID, req.RunID)
		if req.RunID == "" && errors.Is(err, harness.ErrNotFound) {
			return nil, &protocol.Error{Code: protocol.InvalidParams, Message: "No execution in this session", Data: map[string]any{"kind": "no_execution"}}
		}
		return state, err
	case cancelExecutionMethod:
		result, err := a.service.CancelExecution(ctx, a.owner, req.SessionID, harness.CancelExecutionRequest{RunID: req.RunID, ExpectedVersion: req.ExpectedVersion})
		if err == nil {
			a.notifySteeringStates(ctx, req.SessionID, req.RunID)
		}
		return result, err
	case resumeExecutionMethod:
		return a.runResponse(func(emit harness.EventHandler) (harness.RunResult, error) {
			return a.service.ResumeExecution(hr.WithTransportCancellation(ctx), a.owner, req.SessionID, harness.ResumeExecutionRequest{RunID: req.RunID, ExpectedVersion: req.ExpectedVersion}, emit, a.permission)
		})
	default:
		return nil, rpcError(protocol.MethodNotFound, "Method not found")
	}
}

// Prompt and explicit execution resume have identical ACP output and usage
// semantics. Standard session/resume remains attachment-only.
func (a *Agent) runResponse(run func(harness.EventHandler) (harness.RunResult, error)) (*acp.PromptResponse, error) {
	var mu sync.Mutex
	var usage harness.Usage
	hasUsage := false
	emit := func(ctx context.Context, e harness.RunEvent) error {
		if e.Kind == "usage" && e.Usage != nil {
			mu.Lock()
			hasUsage = true
			usage.InputTokens += e.Usage.InputTokens
			usage.OutputTokens += e.Usage.OutputTokens
			usage.TotalTokens += e.Usage.TotalTokens
			usage.Estimated = usage.Estimated || e.Usage.Estimated
			mu.Unlock()
		}
		return a.emit(ctx, e)
	}
	result, err := run(emit)
	if err != nil {
		if result.Execution != nil {
			return nil, &executionResultError{cause: err, state: result.Execution}
		}
		return nil, err
	}
	response := acp.PromptResponse{StopReason: acp.StopReason(result.StopReason)}
	metadata := make(map[string]any)
	if result.Limit != "" {
		metadata["limit"] = result.Limit
	}
	if result.Execution != nil {
		metadata["execution"] = result.Execution
	}
	if result.Background != nil {
		metadata["backgroundTask"] = result.Background
	}
	mu.Lock()
	if hasUsage {
		metadata["usage"] = usage
	}
	mu.Unlock()
	if len(metadata) > 0 {
		response.Meta = map[string]any{"deerflow": metadata}
	}
	return &response, nil
}

// Keep the original error chain until the final ACP mapping; continuation
// handlers still need its budget and background error classifications.
type executionResultError struct {
	cause error
	state *harness.ExecutionState
}

func (e *executionResultError) Error() string { return e.cause.Error() }
func (e *executionResultError) Unwrap() error { return e.cause }

func executionErrorMetadata(original, mapped error) error {
	var result *executionResultError
	if !errors.As(original, &result) || result.state == nil {
		return mapped
	}
	state := result.state
	if !validID(state.SessionID, 256) || !validID(state.RunID, 256) {
		return mapped
	}
	switch state.Status {
	case harness.ExecutionRunning, harness.ExecutionSuspending, harness.ExecutionWaitingInput, harness.ExecutionResuming,
		harness.ExecutionCompleted, harness.ExecutionCancelled, harness.ExecutionFailed, harness.ExecutionNeedsReconciliation:
	default:
		return mapped
	}
	var rpc *protocol.Error
	if !errors.As(mapped, &rpc) {
		rpc = &protocol.Error{Code: protocol.InternalError, Message: "Internal error"}
	}
	details := make(map[string]any)
	if rpc.Data != nil {
		existing, ok := rpc.Data.(map[string]any)
		if !ok {
			return mapped
		}
		for key, value := range existing {
			details[key] = value
		}
	}
	// Do not expose BlockedReason, waiting arguments, native targets or config.
	details["execution"] = map[string]any{
		"sessionId": state.SessionID, "runId": state.RunID, "status": state.Status,
		"version": state.Version, "resumable": state.Status == harness.ExecutionWaitingInput && state.Resumable,
	}
	details["getMethod"] = getExecutionMethod
	details["automaticReplay"] = false
	copyError := *rpc
	if details["kind"] == "pinned_search_config_invalid" && state.Status == harness.ExecutionFailed {
		copyError.Message = "本轮保存的搜索配置未通过完整性校验，本轮已停止。已完成的工具结果已保留，可在此对话发送新消息继续。"
	}
	copyError.Data = details
	return &copyError
}
