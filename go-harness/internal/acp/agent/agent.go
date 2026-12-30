// Package agent maps ACP stable v1 to the transport-independent runtime.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
	"github.com/omengye/deerflow-acp/go-harness/internal/telemetry"
)

type Agent struct {
	service        *hr.Service
	owner          string
	peer           *protocol.Peer
	mu             sync.Mutex
	initialized    bool
	used           bool
	capabilities   acp.ClientCapabilities
	v2Bridge       atomic.Bool
	localACP       bool
	workspaceRoots session.WorkspaceRoots
	resourceHashes map[string][32]byte
	userInputSlot  chan struct{}
	subagents      map[subagentKey]bool
	contentIDs     map[contentKey]contentState
	updatesCtx     context.Context
	updates        map[string]*sessionUpdatePump
	updatesWG      sync.WaitGroup
	statusUpdates  bool
}

type subagentKey struct{ sessionID, runID, callID string }
type contentKey struct{ sessionID, role string }
type contentState struct{ runID, messageID string }

func New(service *hr.Service, in io.ReadCloser, out io.WriteCloser) *Agent {
	a := &Agent{service: service, owner: hr.NewID(), subagents: make(map[subagentKey]bool), contentIDs: make(map[contentKey]contentState)}
	a.peer = protocol.NewPeer(in, out, a.Handle, protocol.Options{Admit: a.admit})
	return a
}

func (a *Agent) Serve(ctx context.Context) error {
	a.localACP = localhost.AuthenticatedACP(ctx)
	updatesCtx, stopUpdates := context.WithCancel(ctx)
	a.mu.Lock()
	a.updatesCtx = updatesCtx
	a.mu.Unlock()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-a.peer.Done():
		case <-updatesCtx.Done():
		}
		stopUpdates()
	}()
	err := a.peer.Serve(ctx)
	a.workspaceRoots.Clear()
	stopUpdates()
	<-watchDone
	// Peer.Serve has joined request handlers, so no new pump can be added.
	a.updatesWG.Wait()
	cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return errors.Join(err, a.service.Disconnect(cleanup, a.owner))
}
func (a *Agent) Close() error { return a.peer.Close() }

func (a *Agent) acceptRequest() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.initialized {
		a.used = true
	}
	return a.initialized
}
func (a *Agent) admit(ctx context.Context, method string, raw json.RawMessage) (context.Context, func(), error) {
	if method != "session/prompt" && method != resumeExecutionMethod && method != processBackgroundNotificationMethod {
		return ctx, nil, nil
	}
	ctx = hr.WithTransportCancellation(ctx)
	if !a.acceptRequest() {
		return nil, nil, rpcError(protocol.InvalidRequest, "initialize must complete first")
	}
	if method == resumeExecutionMethod {
		if _, err := decodeExecutionRequest(method, raw); err != nil {
			return nil, nil, err
		}
	}
	if method == processBackgroundNotificationMethod {
		if _, err := a.notificationProcessor(); err != nil {
			return nil, nil, err
		}
		if _, err := decodeBackgroundRequest(method, raw); err != nil {
			return nil, nil, err
		}
	}
	var req struct {
		SessionID string `json:"sessionId"`
	}
	if err := decode(raw, &req); err != nil {
		return nil, nil, err
	}
	admittedCtx, release, err := a.service.Admit(ctx, a.owner, req.SessionID)
	if errors.Is(err, harness.ErrNotAttached) && req.SessionID != "" {
		if isBot, botErr := a.service.Store.IsPersonalHomeMain(ctx, req.SessionID); botErr == nil && isBot {
			if x, sessErr := a.service.Store.Session(ctx, req.SessionID); sessErr == nil && x.CWD != "" {
				if _, loadErr := a.service.Load(ctx, a.owner, req.SessionID, x.CWD, false, nil); loadErr == nil {
					a.startSessionUpdates(req.SessionID)
					admittedCtx, release, err = a.service.Admit(ctx, a.owner, req.SessionID)
				} else if errors.Is(loadErr, harness.ErrAttachedElsewhere) || errors.Is(loadErr, harness.ErrBusy) {
					err = harness.ErrBusy
				}
			}
		}
	}
	return admittedCtx, release, a.mapAgentError(err)
}

func rpcError(code int, message string) error { return &protocol.Error{Code: code, Message: message} }
func decode(raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(raw) == "null" || raw[0] != '{' {
		return rpcError(protocol.InvalidParams, "params must be an object")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return rpcError(protocol.InvalidParams, "invalid parameters")
	}
	return nil
}
func mapError(err error) (mapped error) {
	if err == nil {
		return nil
	}
	defer func() { mapped = executionErrorMetadata(err, mapped) }()
	var p *protocol.Error
	var skillConflict *harness.SkillNameConflictError
	var compaction *harness.CompactionError
	var imageFailure *harness.ImageGenerationError
	var mcpSetup *harness.MCPSetupError
	var circuitOpen *harness.ProviderCircuitOpenError
	if errors.As(err, &p) {
		return err
	}
	switch {
	case errors.Is(err, harness.ErrExecutionCleanupPending):
		return &protocol.Error{Code: executionCleanupCode, Message: "The runtime is still finalizing this execution. Read its current status before submitting more work.", Data: map[string]any{"kind": "execution_cleanup_pending", "getMethod": getExecutionMethod, "automaticReplay": false}}
	case errors.As(err, &mcpSetup):
		return rpcError(protocol.InvalidParams, mcpSetup.Error())
	case errors.Is(err, harness.ErrNoProgress):
		return &protocol.Error{Code: -32023, Message: "Agent stopped as incomplete after repeated identical tool observations. Inspect the results and change strategy before continuing.", Data: map[string]any{"kind": "no_progress", "automaticReplay": false}}
	case errors.Is(err, harness.ErrExecutionWaitingInput):
		return executionRecoveryError(executionWaitingCode)
	case errors.Is(err, harness.ErrExecutionConflict):
		return executionRecoveryError(executionConflictCode)
	case errors.Is(err, harness.ErrPinnedSearchConfigInvalid):
		return &protocol.Error{Code: executionUnresumableCode, Message: "本轮保存的搜索配置未通过完整性校验。已完成的工具结果已保留。", Data: map[string]any{"kind": "pinned_search_config_invalid", "getMethod": getExecutionMethod, "automaticReplay": false}}
	case errors.Is(err, harness.ErrExecutionUnresumable):
		return executionRecoveryError(executionUnresumableCode)
	case errors.Is(err, budget.ErrUnknown):
		return executionRecoveryError(executionUnresumableCode)
	case errors.Is(err, harness.ErrReconciliationRequired):
		return receiptRecoveryError(false)
	case errors.Is(err, harness.ErrReceiptConflict):
		return receiptRecoveryError(true)
	case errors.Is(err, harness.ErrSubagentLeaseLost):
		return &protocol.Error{Code: subagentLeaseLostCode, Message: "A subagent lost its execution lease. Check the run status and existing tool results before continuing.", Data: map[string]any{"kind": "subagent_lease_lost", "getMethod": getExecutionMethod, "automaticReplay": false}}
	case errors.Is(err, harness.ErrContextLimit):
		return &protocol.Error{Code: -32024, Message: "模型输入超过上下文上限。请减少本次输入或图片，或在新会话中仅带入必要摘要后重试。若已有工具执行完成，请先检查其结果，避免重复操作。", Data: map[string]any{"kind": "context_limit", "automaticReplay": false}}
	case errors.As(err, &compaction):
		return compactionError(compaction)
	case errors.Is(err, harness.ErrTaskTreeStopped):
		return &protocol.Error{Code: executionConflictCode, Message: "This execution has been stopped. Read its current state before continuing.", Data: map[string]any{"kind": "execution_stopped", "getMethod": getExecutionMethod, "automaticReplay": false}}
	case errors.Is(err, harness.ErrBusy):
		return &protocol.Error{Code: protocol.ServerBusy, Message: "Session is busy", Data: map[string]any{"kind": "session_busy", "getMethod": getExecutionMethod}}
	case errors.Is(err, harness.ErrQueueTimeout):
		return rpcError(protocol.ServerBusy, "Run queue timeout")
	case errors.Is(err, harness.ErrAttachedElsewhere):
		return rpcError(protocol.ServerBusy, "Session is attached to another connection")
	case errors.Is(err, harness.ErrResourcesIncompatible):
		return &protocol.Error{Code: protocol.InvalidParams, Message: "MCP resources changed; reconnect with compatible server configuration and tool schemas", Data: map[string]any{"kind": "resources_incompatible", "getMethod": getExecutionMethod, "automaticReplay": false}}
	case errors.Is(err, harness.ErrResourcesWaiting):
		return &protocol.Error{Code: protocol.ServerBusy, Message: "MCP resources are unavailable or require explicit authorization", Data: map[string]any{"kind": "resources_waiting", "getMethod": getExecutionMethod, "automaticReplay": false}}
	case errors.Is(err, harness.ErrMCPLaunchDenied):
		return &protocol.Error{Code: protocol.InvalidParams, Message: "MCP 启动请求与已授权的服务器定义不匹配", Data: map[string]any{"kind": "mcp_launch_denied"}}
	case errors.Is(err, harness.ErrPermissionDenied):
		return rpcError(protocol.InvalidParams, "Permission denied")
	case errors.Is(err, harness.ErrNotAttached):
		return rpcError(protocol.InvalidParams, "Session is not attached to this connection")
	case errors.Is(err, harness.ErrNotFound):
		return rpcError(protocol.InvalidParams, "Requested session or tool receipt was not found")
	case errors.As(err, &skillConflict):
		return &protocol.Error{Code: protocol.InvalidParams, Message: "存在重复启用的同名技能，暂时无法继续。请打开技能中心，对照技能名称和来源，仅保留需要的一份启用，再重新发送消息。无需删除聊天记录。", Data: map[string]any{"kind": "skill_name_conflict", "skillName": skillConflict.Name, "sources": []string{skillConflict.FirstSource, skillConflict.SecondSource}, "automaticReplay": false}}
	case errors.Is(err, harness.ErrModelAudioUnavailable):
		return &protocol.Error{Code: protocol.InvalidParams, Message: "当前模型未启用音频输入。请选择支持音频输入的模型。", Data: map[string]any{"kind": "model_audio_unavailable"}}
	case errors.Is(err, harness.ErrModelVisionUnavailable):
		return &protocol.Error{Code: protocol.InvalidParams, Message: "当前输入或会话历史中包含图片，但所选模型未配置图片理解能力。请切换到支持图片的模型，或确认该模型支持图片后在模型设置中启用视觉能力；也可新建纯文本会话继续。", Data: map[string]any{"kind": "model_vision_unavailable", "automaticReplay": false}}
	case errors.Is(err, harness.ErrCheckpointTooLarge), errors.Is(err, harness.ErrCheckpointInvalid), errors.Is(err, harness.ErrCheckpointCommit):
		return checkpointError(err)
	case errors.Is(err, harness.ErrInvalidInput):
		return rpcError(protocol.InvalidParams, "Invalid request parameters")
	case errors.Is(err, harness.StopToolInputLoop), errors.Is(err, harness.StopReasoningLoop),
		errors.Is(err, harness.StopFirstTokenTimeout), errors.Is(err, harness.StopProgressTimeout), errors.Is(err, harness.StopHeartbeatTimeout):
		var persistence interface{ PersistenceFailure() bool }
		if errors.As(err, &persistence) && persistence.PersistenceFailure() {
			return err
		}
		var reason harness.ModelStreamStop
		errors.As(err, &reason)
		message := "模型响应超时，本轮已停止。请检查网络和已完成的工具结果后再继续。"
		if reason == harness.StopToolInputLoop || reason == harness.StopReasoningLoop {
			message = "模型反复生成相同的工具参数或推理内容，本轮已停止。请检查已完成的工具结果后再继续。"
		}
		return &protocol.Error{Code: -32026, Message: message, Data: map[string]any{"kind": "model_stream_stopped", "reason": string(reason), "automaticReplay": false}}
	case errors.Is(err, harness.ErrModelResponseInvalid):
		return &protocol.Error{Code: -32026, Message: "模型返回的流式数据不完整或格式异常，本轮已停止。请检查已执行的工具结果后再继续。", Data: map[string]any{"kind": "model_response_invalid", "automaticReplay": false}}
	case errors.Is(err, harness.ErrModelRateLimited):
		var persistence interface{ PersistenceFailure() bool }
		if errors.As(err, &persistence) && persistence.PersistenceFailure() {
			return err
		}
		return &protocol.Error{Code: -32027, Message: "模型服务请求受到限流，本轮已停止。请稍后重试或切换模型；已完成的工具结果已保留，请检查结果后再继续。", Data: map[string]any{"kind": "model_rate_limited", "automaticReplay": false}}
	case errors.As(err, &circuitOpen):
		var persistence interface{ PersistenceFailure() bool }
		if errors.As(err, &persistence) && persistence.PersistenceFailure() {
			return err
		}
		retrySeconds := max(1, int(math.Ceil(circuitOpen.RetryAfter.Seconds())))
		return &protocol.Error{
			Code:    -32036,
			Message: fmt.Sprintf("模型服务连续故障，已触发短期熔断保护（约 %d 秒后自动探测恢复）。已完成的工具结果已保留，可稍后重试或切换其他模型。", retrySeconds),
			Data: map[string]any{
				"kind":              "provider_circuit_open",
				"model":             circuitOpen.Model,
				"retryAfterSeconds": retrySeconds,
				"automaticReplay":   false,
			},
		}
	case errors.Is(err, harness.ErrModelUnavailable):
		var persistence interface{ PersistenceFailure() bool }
		if errors.As(err, &persistence) && persistence.PersistenceFailure() {
			return err
		}
		return &protocol.Error{Code: -32033, Message: "模型服务或本地代理连接中断，本轮已停止。已完成的工具结果已保留；请检查网络或代理后在原会话发送新消息继续，系统不会自动重放已完成的操作。", Data: map[string]any{"kind": "model_transport_failed", "automaticReplay": false}}
	case errors.Is(err, harness.ErrModelToolsRequireResponses):
		var persistence interface{ PersistenceFailure() bool }
		if errors.As(err, &persistence) && persistence.PersistenceFailure() {
			return err
		}
		return &protocol.Error{Code: -32031, Message: "当前模型在 Chat Completions 接口下不支持此工具调用配置。请使用 Responses 接口，或切换到兼容工具调用的模型；已保存的执行记录会保留。", Data: map[string]any{"kind": "model_tools_require_responses", "automaticReplay": false}}
	case errors.As(err, &imageFailure):
		var persistence interface{ PersistenceFailure() bool }
		if errors.As(err, &persistence) && persistence.PersistenceFailure() {
			return err
		}
		return imageGenerationError(imageFailure)
	}
	return err
}

func (a *Agent) mapAgentError(err error) error {
	mapped := mapError(err)
	if a.v2Bridge.Load() {
		var rpc *protocol.Error
		if errors.As(mapped, &rpc) && rpc.Data == nil {
			switch {
			case errors.Is(err, harness.ErrNotAttached):
				rpc.Data = map[string]string{"kind": "not_attached"}
			case errors.Is(err, harness.ErrNotFound):
				rpc.Data = map[string]string{"kind": "not_found"}
			}
		}
	}
	return mapped
}

func (a *Agent) Handle(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	ctx = a.workspaceRoots.Context(a.userInputContext(ctx))
	if a.localACP && a.v2Bridge.Load() && (method == "session/prompt" || method == resumeExecutionMethod) {
		ctx = hr.WithWorkspaceApprovals(ctx)
	}
	result, err := a.handle(ctx, method, raw)
	return result, a.mapAgentError(err)
}
func (a *Agent) handle(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if protocol.IsNotification(ctx) && method != "session/cancel" {
		return nil, nil
	}
	if method == "initialize" {
		var req acp.InitializeRequest
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		if req.ProtocolVersion < 1 {
			return nil, rpcError(protocol.InvalidParams, "protocolVersion must be positive")
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		// During v2 version negotiation the client may retry initialize with
		// different capabilities before sending its first application request.
		bridge := req.ClientInfo != nil && req.ClientInfo.Name == "deerflow-acp-v2-backend"
		if a.initialized && (!a.v2Bridge.Load() || !bridge || a.used) {
			return nil, rpcError(protocol.InvalidRequest, "connection is already initialized")
		}
		a.initialized = true
		a.capabilities = req.ClientCapabilities
		a.v2Bridge.Store(bridge)
		clientDF, _ := req.ClientCapabilities.Meta["deerflow"].(map[string]any)
		a.statusUpdates = a.service.Status != nil && clientDF["runtimeStatus"] == float64(1) &&
			(!bridge || clientDF["runtimeStatusBridge"] == true)
		httpMCP, sseMCP := a.service.MCPCapabilities()
		response := map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "deerflow-go", "title": "DeerFlow Go Harness", "version": "0.1.0-dev"}, "authMethods": []any{}, "agentCapabilities": map[string]any{"loadSession": true, "promptCapabilities": map[string]bool{"image": a.service.ImageInputEnabled(), "audio": a.service.AudioInputEnabled(), "embeddedContext": a.service.Assets != nil}, "mcpCapabilities": map[string]bool{"http": httpMCP, "sse": sseMCP}, "sessionCapabilities": map[string]any{"additionalDirectories": map[string]any{}, "list": map[string]any{}, "close": map[string]any{}, "resume": map[string]any{}, "delete": map[string]any{}}}, "_meta": map[string]any{"deerflow": map[string]any{"toolReceipts": receiptCapabilities(), "history": map[string]any{"version": 1, "listMethod": historyListMethod}, "artifacts": map[string]any{"version": 1, "listMethod": listArtifactsMethod}}}}
		response["_meta"].(map[string]any)["deerflow"].(map[string]any)["team"] = teamMethods
		response["_meta"].(map[string]any)["deerflow"].(map[string]any)["goals"] = map[string]any{"version": 1, "command": "/goal", "maxAutoContinuations": 3}
		response["_meta"].(map[string]any)["deerflow"].(map[string]any)["sessionBudget"] = sessionBudgetCapabilities()
		response["_meta"].(map[string]any)["deerflow"].(map[string]any)["v2Submission"] = map[string]int{"version": 1}
		if a.service.Assets != nil {
			response["_meta"].(map[string]any)["deerflow"].(map[string]any)["documents"] = map[string]any{"version": 1, "formats": []string{"pdf", "docx", "xlsx", "csv", "tsv"}, "maxDocumentBytes": 8 << 20, "maxDocumentTotalBytes": 16 << 20, "pdfDependency": "pdftotext", "ocr": false}
		}
		if a.service.Memory != nil {
			response["_meta"].(map[string]any)["deerflow"].(map[string]any)["memory"] = memoryCapabilities(a.service.MemoryUserID != "", a.service.MemoryGlobalID != "")
		}
		if a.service.Store.Learning != nil {
			response["_meta"].(map[string]any)["deerflow"].(map[string]any)["skillLearning"] = learningCapabilities()
		}
		if a.service.DurableExecutionsEnabled() {
			response["_meta"].(map[string]any)["deerflow"].(map[string]any)["executions"] = executionCapabilities()
			response["_meta"].(map[string]any)["deerflow"].(map[string]any)["conversation"] = conversationCapabilities()
		}
		if a.service.SteeringEnabled() {
			response["_meta"].(map[string]any)["deerflow"].(map[string]any)["steering"] = steeringCapabilities()
		}
		if a.service.Background != nil {
			caps := backgroundCapabilities(a.service.Background)
			if a.service.DurableExecutionsEnabled() {
				caps["notifications"].(map[string]any)["automaticRootDelivery"] = true
				caps["notifications"].(map[string]any)["automaticForegroundRoleDelivery"] = true
				if a.service.BackgroundContinuation != nil {
					caps["notifications"].(map[string]any)["automaticBackgroundRoleDelivery"] = true
				}
				caps["notifications"].(map[string]any)["roleResultNotifications"] = true
				caps["notifications"].(map[string]any)["deliveryState"] = true
			}
			response["_meta"].(map[string]any)["deerflow"].(map[string]any)["background"] = caps
			if treeCaps := taskTreeCapabilities(a.service.Background); treeCaps != nil {
				if a.statusUpdates {
					treeCaps["statusNotification"] = runtimeStatusMethod
				}
				response["_meta"].(map[string]any)["deerflow"].(map[string]any)["taskTree"] = treeCaps
			}
		}
		if a.service.ExternalPromptPending != nil && a.service.ExternalPromptAcknowledge != nil {
			response["_meta"].(map[string]any)["deerflow"].(map[string]any)["externalPrompts"] = externalPromptCapabilities()
		}
		return response, nil
	}
	if !a.acceptRequest() {
		return nil, rpcError(protocol.InvalidRequest, "initialize must complete first")
	}
	switch method {
	case teamCapabilities, teamResolve, teamBind, teamBinding, teamDiscard:
		return a.teamRequest(ctx, method, raw)
	case lookupPromptMethod:
		return a.lookupPrompt(ctx, raw)
	case syncSessionMethod:
		return a.syncSession(ctx, raw)
	case submitSteeringMethod, listSteeringMethod:
		return a.steeringRequest(ctx, method, raw)
	case getSessionBudgetMethod, setSessionBudgetMethod:
		return a.sessionBudgetRequest(ctx, method, raw)
	case getLearningControlMethod, setLearningControlMethod, listExperiencesMethod, listExperiencePatternsMethod, listExperienceMatchesMethod, listLearningJobsMethod, startLearningEpisodeMethod, cancelLearningMethod:
		return a.learningRequest(ctx, method, raw)
	case taskTreeListMethod, taskTreeGetMethod, taskTreeCancelMethod:
		return a.taskTreeRequest(ctx, method, raw)
	case taskSteerMethod:
		return a.steerBackgroundTaskRequest(ctx, raw)
	case taskArtifactReadMethod:
		return a.taskArtifactRequest(ctx, raw)
	case taskArtifactListMethod:
		return a.taskArtifactListRequest(ctx, raw)
	case authorizeBackgroundResourcesMethod:
		return a.authorizeBackgroundResources(ctx, raw)
	case processBackgroundNotificationMethod:
		return a.processBackgroundNotification(ctx, raw)
	case getBackgroundPermissionMethod:
		return a.backgroundPermissionRequest(ctx, raw)
	case listBackgroundTasksMethod, getBackgroundTaskMethod, waitBackgroundTaskMethod, cancelBackgroundTaskMethod, resumeBackgroundTaskMethod, approveBackgroundTaskMethod, listBackgroundNotificationsMethod, ackBackgroundNotificationMethod:
		return a.backgroundRequest(ctx, method, raw)
	case getExecutionMethod, resumeExecutionMethod, cancelExecutionMethod:
		return a.executionRequest(ctx, method, raw)
	case historyListMethod:
		return a.historyRequest(ctx, raw)
	case conversationTurnsMethod, conversationForkMethod, conversationRewindMethod:
		return a.conversationRequest(ctx, method, raw)
	case listArtifactsMethod:
		return a.artifactRequest(ctx, raw)
	case listReceiptsMethod:
		return a.receiptRequest(ctx, method, raw)
	case pendingExternalPromptMethod, ackExternalPromptMethod:
		return a.externalPromptRequest(ctx, method, raw)
	case listMemoryMethod, searchMemoryMethod, getMemoryMethod, createMemoryMethod, replaceMemoryMethod, deleteMemoryMethod, clearMemoryMethod, flushMemoryMethod, promoteMemoryMethod:
		return a.memoryRequest(ctx, method, raw)
	case "session/new":
		var req acp.NewSessionRequest
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		if err := req.Validate(); err != nil {
			return nil, rpcError(protocol.InvalidParams, err.Error())
		}
		dirs, err := session.AdditionalDirectories(req.Cwd, req.AdditionalDirectories)
		if err != nil {
			return nil, err
		}
		servers, err := a.mcpServers(raw, false)
		if err != nil {
			return nil, err
		}
		x, err := a.createSession(ctx, raw, req.Cwd, servers, len(dirs))
		if err != nil {
			return nil, err
		}
		a.workspaceRoots.Replace(x.ID, dirs)
		a.rememberResources(x.ID, servers)
		a.startSessionUpdates(x.ID)
		return a.sessionResponse(x, true, nil), nil
	case "session/load", "session/resume":
		var sessionID, cwd string
		var additional []string
		tailTurns := 0
		if method == "session/load" {
			var req acp.LoadSessionRequest
			if err := decode(raw, &req); err != nil {
				return nil, err
			}
			if err := req.Validate(); err != nil {
				return nil, rpcError(protocol.InvalidParams, err.Error())
			}
			sessionID, cwd, additional = string(req.SessionId), req.Cwd, req.AdditionalDirectories
			var meta struct {
				Meta struct {
					DeerFlow struct {
						TailTurns int `json:"tailTurns"`
					} `json:"deerflow"`
				} `json:"_meta"`
			}
			if json.Unmarshal(raw, &meta) == nil && meta.Meta.DeerFlow.TailTurns > 0 {
				tailTurns = min(meta.Meta.DeerFlow.TailTurns, 5000)
			}
		} else {
			var req acp.ResumeSessionRequest
			if err := decode(raw, &req); err != nil {
				return nil, err
			}
			if err := req.Validate(); err != nil {
				return nil, rpcError(protocol.InvalidParams, err.Error())
			}
			sessionID, cwd, additional = string(req.SessionId), req.Cwd, req.AdditionalDirectories
		}
		if sessionID == "" {
			return nil, rpcError(protocol.InvalidParams, "sessionId is required")
		}
		dirs, err := session.AdditionalDirectories(cwd, additional)
		if err != nil {
			return nil, err
		}
		servers, err := a.mcpServers(raw, method == "session/resume")
		if err != nil {
			return nil, err
		}
		if err = a.checkTeamAttachment(ctx, raw, sessionID, servers, len(dirs)); err != nil {
			return nil, err
		}
		x, err := a.service.LoadTail(ctx, a.owner, sessionID, cwd, method == "session/load", tailTurns, a.replayEmitter(), servers...)
		if err != nil {
			return nil, err
		}
		a.workspaceRoots.Replace(x.ID, dirs)
		a.rememberResources(x.ID, servers)
		a.startSessionUpdates(x.ID)
		return a.sessionResponse(x, false, nil), nil
	case "session/list":
		var req acp.ListSessionsRequest
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		cwd, cursor := "", ""
		if req.Cwd != nil {
			// A list filter can name a workspace that no longer exists.
			if filepath.IsAbs(*req.Cwd) {
				if _, statErr := os.Stat(*req.Cwd); os.IsNotExist(statErr) {
					cwd = filepath.Clean(*req.Cwd)
				}
			}
			if cwd == "" {
				var err error
				cwd, err = session.NormalizeWorkspace(*req.Cwd)
				if err != nil {
					return nil, err
				}
			}
		}
		if req.Cursor != nil {
			cursor = *req.Cursor
			anchor, err := a.service.Store.ManagementSession(ctx, cursor)
			if errors.Is(err, harness.ErrNotFound) || (err == nil && cwd != "" && !session.SameWorkspace(anchor.CWD, cwd)) {
				return nil, rpcError(protocol.InvalidParams, "Invalid session list cursor")
			}
			if err != nil {
				return nil, err
			}
		}
		xs, err := a.service.Store.List(ctx, cwd, cursor, 51)
		if err != nil {
			return nil, err
		}
		var next string
		if len(xs) > 50 {
			xs = xs[:50]
			next = xs[49].ID
		}
		items := make([]any, 0, len(xs))
		for _, x := range xs {
			item := map[string]any{"sessionId": x.ID, "cwd": x.CWD, "title": x.Title, "updatedAt": x.UpdatedAt.Format(time.RFC3339Nano)}
			if paths := a.workspaceRoots.Paths(x.ID); len(paths) != 0 {
				item["additionalDirectories"] = paths
			}
			items = append(items, item)
		}
		result := map[string]any{"sessions": items}
		if next != "" {
			result["nextCursor"] = next
		}
		return result, nil
	case "session/close":
		var req acp.CloseSessionRequest
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		if err := a.service.CloseSession(ctx, a.owner, string(req.SessionId)); err != nil {
			return nil, err
		}
		a.stopSessionUpdates(string(req.SessionId))
		a.clearSubagents(string(req.SessionId))
		return map[string]any{}, nil
	case "session/delete":
		var req acp.UnstableDeleteSessionRequest
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		id := string(req.SessionId)
		if !validID(id, 256) {
			return nil, rpcError(protocol.InvalidParams, "invalid sessionId")
		}
		if _, err := a.service.DeleteAttachedSession(ctx, a.owner, id); err != nil {
			return nil, err
		}
		a.stopSessionUpdates(id)
		a.clearSubagents(id)
		return map[string]any{}, nil
	case "session/set_config_option":
		var req struct {
			SessionID string `json:"sessionId"`
			ConfigID  string `json:"configId"`
			Value     string `json:"value"`
			Type      string `json:"type"`
		}
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		if req.SessionID == "" || req.ConfigID == "" || req.Value == "" || (req.Type != "" && req.Type != "select") {
			return nil, rpcError(protocol.InvalidParams, "invalid select configuration request")
		}
		options, err := a.service.SetConfigOption(ctx, a.owner, req.SessionID, req.ConfigID, req.Value)
		if errors.Is(err, harness.ErrBusy) {
			return nil, &protocol.Error{Code: protocol.ServerBusy, Message: "Session configuration is busy. Check the execution status before retrying.", Data: map[string]any{"kind": "session_config_busy", "getMethod": getExecutionMethod}}
		}
		if err != nil {
			return nil, err
		}
		if err = a.update(ctx, req.SessionID, map[string]any{"sessionUpdate": "config_option_update", "configOptions": options}); err != nil {
			return nil, err
		}
		return map[string]any{"configOptions": options}, nil
	case "session/set_mode":
		var req acp.SetSessionModeRequest
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		if err := a.service.SetMode(ctx, a.owner, string(req.SessionId), string(req.ModeId)); err != nil {
			return nil, err
		}
		if err := a.update(ctx, string(req.SessionId), map[string]any{"sessionUpdate": "current_mode_update", "currentModeId": req.ModeId}); err != nil {
			return nil, err
		}
		return map[string]any{}, nil
	case "session/prompt":
		req, err := decodePrompt(raw)
		if err != nil {
			return nil, err
		}
		if req.Traceparent != "" {
			ctx = telemetry.ContextWithTraceparent(ctx, req.Traceparent)
		}
		ctx, promptSpan := telemetry.StartSpan(ctx, "acp.session_prompt", telemetry.SpanKindServer,
			telemetry.String("session.id", req.SessionID),
		)
		defer promptSpan.End()
		if req.PromptID != "" && a.service.SteeringEnabled() {
			ctx = hr.WithExecutionStarted(ctx, func(ctx context.Context, state harness.ExecutionState) error {
				return a.connectionError(ctx, a.peer.Notify(ctx, steeringTargetMethod, map[string]string{
					"sessionId": state.SessionID, "promptId": req.PromptID, "runId": state.RunID,
				}))
			})
		}
		res, runErr := a.runPrompt(ctx, req)
		if runErr != nil {
			promptSpan.SetError(runErr)
		}
		return res, runErr
	case "session/cancel":
		if !protocol.IsNotification(ctx) {
			return nil, rpcError(protocol.InvalidRequest, "session/cancel is a notification")
		}
		var req acp.CancelNotification
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		err := a.service.Cancel(ctx, a.owner, string(req.SessionId))
		if err == nil {
			a.notifySteeringStates(ctx, string(req.SessionId), "")
		}
		return nil, err
	default:
		return nil, rpcError(protocol.MethodNotFound, "Method not found")
	}
}

func (a *Agent) sessionResponse(x harness.Session, includeID bool, replayThrough *int64) map[string]any {
	r := map[string]any{"modes": map[string]any{"currentModeId": x.Mode, "availableModes": []any{map[string]any{"id": "default", "name": "Default", "description": "Execute tasks with approved tools."}, map[string]any{"id": "plan", "name": "Plan", "description": "Inspect and plan using read-only workspace tools."}}}}
	r["configOptions"] = a.service.ConfigOptions(x)
	if includeID {
		r["sessionId"] = x.ID
		if x.Team != nil {
			r["_meta"] = map[string]any{"deerflow": map[string]any{"teamSession": teamSessionMeta(x)}}
		}
	} else if a.v2Bridge.Load() {
		info := map[string]any{"sessionUpdate": "session_info_update", "updatedAt": x.UpdatedAt.Format(time.RFC3339Nano)}
		// A resume snapshot can update the timestamp without replacing a client's local title.
		if strings.TrimSpace(x.Title) != "" {
			info["title"] = x.Title
		}
		meta := map[string]any{"sessionInfo": info}
		if replayThrough != nil {
			meta["replayThrough"] = *replayThrough
		}
		r["_meta"] = map[string]any{"deerflow": meta}
	}
	return r
}
func (a *Agent) update(ctx context.Context, id string, update any) error {
	return a.connectionError(ctx, a.peer.Notify(ctx, "session/update", a.updateParams(ctx, id, update)))
}

func (a *Agent) updateAsync(ctx context.Context, id string, update any) error {
	if replay, _ := ctx.Value(replayUpdateKey{}).(bool); replay {
		return a.update(ctx, id, update)
	}
	return a.connectionError(ctx, a.peer.NotifyAsync(ctx, "session/update", a.updateParams(ctx, id, update)))
}

type replayUpdateKey struct{}

// Stored deltas arrive in a burst, unlike live provider output. Pace replay
// through the writer so a long history cannot overflow the live event queue
// and disconnect before its final image. The request context bounds the wait.
func (a *Agent) emitReplay(ctx context.Context, e harness.RunEvent) error {
	// Usage and private steering state describe live activity. They must not
	// overwrite the resuming client's current values with an old snapshot.
	if a.v2Bridge.Load() && (e.Kind == "context_usage" || e.Kind == "steering_updated") {
		return nil
	}
	return a.emit(context.WithValue(ctx, replayUpdateKey{}, true), e)
}

func (a *Agent) connectionError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	select {
	case <-a.peer.Done():
		return context.Canceled
	default:
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (a *Agent) emit(ctx context.Context, e harness.RunEvent) error {
	if a.v2Bridge.Load() && e.Sequence > 0 && e.Kind != "context_usage" && e.Kind != "steering_updated" {
		ctx = context.WithValue(ctx, updateSequenceKey{}, e.Sequence)
	}
	var update map[string]any
	switch e.Kind {
	case "model_retry":
		if e.ModelRetry == nil || ctx.Value(replayUpdateKey{}) != nil {
			return nil
		}
		// Optional, non-persistent UI notification. It never gates execution.
		_ = a.peer.NotifyAsync(ctx, "_deerflow/model/retry", map[string]any{"sessionId": e.SessionID, "runId": e.RunID, "retry": e.ModelRetry})
		return nil
	case "steering_updated":
		if e.Steering == nil {
			return nil
		}
		return a.peer.NotifyAsync(ctx, updatedSteeringMethod, e.Steering)
	case "subagent_start", "subagent_resumed", "subagent_suspended", "subagent_end":
		return a.emitSubagent(ctx, e)
	case "user_message":
		messageID := e.UserMessageID
		// The v2 bridge must see the same run-derived ID as submission lookup,
		// even when it replays a session originally created by a v1 client.
		if messageID == "" || a.v2Bridge.Load() {
			messageID = contentMessageID(e, "user")
		}
		for _, c := range e.Content {
			wire, err := a.wireContent(ctx, e.SessionID, c)
			if err != nil {
				return err
			}
			chunk := map[string]any{"sessionUpdate": "user_message_chunk", "messageId": messageID, "content": wire}
			if replay, _ := ctx.Value(replayUpdateKey{}).(bool); replay && e.ReplayStartedAt != "" {
				times := map[string]string{"turnStartedAt": e.ReplayStartedAt}
				if e.ReplayCompletedAt != "" {
					times["turnCompletedAt"] = e.ReplayCompletedAt
				}
				chunk["_meta"] = map[string]any{"deerflow": times}
			}
			if err := a.updateAsync(ctx, e.SessionID, chunk); err != nil {
				return err
			}
		}
		return nil
	case "text_delta", "reasoning_delta":
		kind := "agent_message_chunk"
		if e.Kind == "reasoning_delta" {
			kind = "agent_thought_chunk"
		}
		role := "assistant"
		if e.Kind == "reasoning_delta" {
			role = "thought"
		}
		update = map[string]any{"sessionUpdate": kind, "messageId": a.streamMessageID(e, role), "content": harness.Content{Type: "text", Text: e.Text}}
	case "image_delta":
		if len(e.Content) != 1 {
			return harness.ErrInvalidInput
		}
		wire, err := a.wireContent(ctx, e.SessionID, e.Content[0])
		if err != nil {
			return err
		}
		update = map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": a.streamMessageID(e, "assistant"), "content": wire}
	case "context_usage":
		if e.ContextUsage == nil || e.ContextUsage.Size <= 0 || e.ContextUsage.Used < 0 {
			return nil
		}
		update = map[string]any{"sessionUpdate": "usage_update", "size": e.ContextUsage.Size, "used": e.ContextUsage.Used}
		deerflowMeta := map[string]any{}
		if e.ContextUsage.CompactionThreshold > 0 {
			deerflowMeta["compactionThreshold"] = e.ContextUsage.CompactionThreshold
		}
		if e.ContextUsage.OutputReserve > 0 {
			deerflowMeta["outputReserve"] = e.ContextUsage.OutputReserve
		}
		if e.ContextUsage.EstimateScale > 1 {
			deerflowMeta["estimateScale"] = e.ContextUsage.EstimateScale
		}
		if e.ContextUsage.Breakdown != nil {
			deerflowMeta["breakdown"] = e.ContextUsage.Breakdown
		}
		if len(deerflowMeta) > 0 {
			update["_meta"] = map[string]any{"deerflow": deerflowMeta}
		}
	case "plan_update":
		entries := make([]acp.PlanEntry, 0, len(e.Plan))
		for _, item := range e.Plan {
			if item.Content == "" {
				continue
			}
			status := acp.PlanEntryStatus(item.Status)
			if status != acp.PlanEntryStatusInProgress && status != acp.PlanEntryStatusCompleted {
				status = acp.PlanEntryStatusPending
			}
			priority := acp.PlanEntryPriority(item.Priority)
			if priority != acp.PlanEntryPriorityHigh && priority != acp.PlanEntryPriorityLow {
				priority = acp.PlanEntryPriorityMedium
			}
			entries = append(entries, acp.PlanEntry{Content: item.Content, Status: status, Priority: priority})
		}
		update = map[string]any{"sessionUpdate": "plan", "entries": entries}
	case "budget_exhausted", "output_limit", "no_progress":
		update = map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": a.streamMessageID(e, "assistant"), "content": harness.Content{Type: "text", Text: e.Text}, "_meta": map[string]any{"deerflow": map[string]any{"event": e.Kind}}}
	case "schedule_result":
		msgID := e.RunID
		if msgID == "" {
			msgID = a.streamMessageID(e, "assistant")
		}
		meta := map[string]any{"event": "schedule_result"}
		if e.Schedule != nil {
			meta["schedule"] = e.Schedule
		}
		update = map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": msgID, "content": harness.Content{Type: "text", Text: e.Text}, "_meta": map[string]any{"deerflow": meta}}
	case "tool_start":
		update = map[string]any{"sessionUpdate": "tool_call", "toolCallId": e.ToolCallID, "title": e.ToolName, "kind": "other", "status": e.Status, "rawInput": e.Arguments}
	case "tool_execute", "tool_update", "tool_end", "tool_reconciled":
		if e.Kind == "tool_end" || e.Kind == "tool_reconciled" {
			a.resetContentStream(e)
		}
		update = map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": e.ToolCallID, "status": e.Status}
		if e.Kind == "tool_reconciled" && e.Status != "completed" {
			update["status"] = "failed"
		}
		var content []any
		for _, c := range e.Content {
			if e.Kind == "tool_end" && c.Asset != nil && c.Asset.Kind == harness.AssetArtifact {
				continue
			}
			wire, err := a.wireContent(ctx, e.SessionID, c)
			if err != nil {
				return err
			}
			content = append(content, map[string]any{"type": "content", "content": wire})
		}
		if e.Text != "" {
			content = append(content, map[string]any{"type": "content", "content": harness.Content{Type: "text", Text: e.Text}})
		}
		if len(content) > 0 {
			update["content"] = content
		}
	default:
		return nil
	}
	if e.Receipt != nil || e.ExternalToolActivity != "" {
		meta := map[string]any{}
		if e.ExternalToolActivity != "" {
			meta["externalToolActivity"] = e.ExternalToolActivity
		}
		if r := e.Receipt; r != nil {
			meta["receipt"] = map[string]any{"runId": r.RunID, "toolCallId": r.ToolCallID, "state": r.State, "version": r.Version, "review": r.Review}
			if r.ToolName == "invoke_acp_agent" && !r.CreatedAt.IsZero() {
				meta["externalStartedAt"] = r.CreatedAt.Unix()
			}
		}
		update["_meta"] = map[string]any{"deerflow": meta}
	}
	if err := a.updateAsync(ctx, e.SessionID, update); err != nil {
		return err
	}
	if e.Kind == "tool_end" {
		for _, c := range e.Content {
			if c.Asset == nil || c.Asset.Kind != harness.AssetArtifact {
				continue
			}
			wire, err := a.wireContent(ctx, e.SessionID, c)
			if err != nil {
				return err
			}
			if err := a.updateAsync(ctx, e.SessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": a.streamMessageID(e, "assistant"), "content": wire}); err != nil {
				return err
			}
		}
	}
	return nil
}

// ACP v1 permits an omitted messageId, but the v2 Bridge requires one to
// preserve streamed and replayed content.
func contentMessageID(e harness.RunEvent, role string) string {
	if e.RunID != "" {
		return e.RunID + "/" + role
	}
	return fmt.Sprintf("%s/%d/%s", e.SessionID, e.Sequence, role)
}

// A terminal tool event separates assistant messages within a run. Eino can
// publish the pending tool card before the model's preceding text delta, so
// resetting at tool_start would give both that text and the next model reply
// the same ID. The first persisted event sequence after the terminal boundary
// identifies the new message in live streaming and session/load replay.
func (a *Agent) streamMessageID(e harness.RunEvent, role string) string {
	key := contentKey{e.SessionID, role}
	a.mu.Lock()
	defer a.mu.Unlock()
	current := a.contentIDs[key]
	if current.runID != e.RunID || current.messageID == "" {
		current = contentState{runID: e.RunID, messageID: fmt.Sprintf("%s/%d", contentMessageID(e, role), e.Sequence)}
		a.contentIDs[key] = current
	}
	return current.messageID
}

func (a *Agent) resetContentStream(e harness.RunEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, role := range []string{"assistant", "thought"} {
		delete(a.contentIDs, contentKey{e.SessionID, role})
	}
}

func (a *Agent) emitSubagent(ctx context.Context, e harness.RunEvent) error {
	if e.SessionID == "" || e.RunID == "" || e.ToolCallID == "" {
		return nil
	}
	id := "subagent:" + e.RunID + ":" + e.ToolCallID
	key := subagentKey{sessionID: e.SessionID, runID: e.RunID, callID: e.ToolCallID}
	a.mu.Lock()
	started := a.subagents[key]
	if e.Kind == "subagent_end" {
		delete(a.subagents, key)
	} else {
		a.subagents[key] = true
	}
	a.mu.Unlock()
	if e.Kind == "subagent_start" || !started {
		title := e.ToolName
		if title == "" {
			title = "Subagent"
		}
		if err := a.updateAsync(ctx, e.SessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "title": title, "kind": "think", "status": "in_progress"}); err != nil {
			return err
		}
		if e.Kind == "subagent_start" {
			return nil
		}
	}
	status := "in_progress"
	if e.Kind == "subagent_end" {
		status = e.Status
		if status != "completed" {
			status = "failed"
		}
	}
	update := map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": status}
	if e.Kind == "subagent_suspended" {
		update["_meta"] = map[string]any{"deerflow": map[string]any{"state": "waiting_input"}}
	} else if e.Kind == "subagent_resumed" {
		update["_meta"] = map[string]any{"deerflow": map[string]any{"state": "running"}}
	}
	if len(e.Content) > 0 {
		content := make([]any, 0, len(e.Content))
		for _, item := range e.Content {
			wire, err := a.wireContent(ctx, e.SessionID, item)
			if err != nil {
				return err
			}
			content = append(content, map[string]any{"type": "content", "content": wire})
		}
		update["content"] = content
	}
	return a.updateAsync(ctx, e.SessionID, update)
}

func (a *Agent) clearSubagents(sessionID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.resourceHashes, sessionID)
	a.workspaceRoots.Replace(sessionID, nil)
	for key := range a.subagents {
		if key.sessionID == sessionID {
			delete(a.subagents, key)
		}
	}
	for key := range a.contentIDs {
		if key.sessionID == sessionID {
			delete(a.contentIDs, key)
		}
	}
}

func (a *Agent) permission(ctx context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
	return a.requestToolPermission(ctx, p, false)
}

func (a *Agent) enrollApprovedTool(ctx context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
	return a.requestToolPermission(ctx, p, true)
}

func (a *Agent) requestToolPermission(ctx context.Context, p harness.PermissionRequest, enrollmentOnly bool) (harness.PermissionDecision, error) {
	call := map[string]any{"toolCallId": p.ToolCallID, "title": p.ToolName, "status": "pending", "rawInput": p.Arguments}
	meta := map[string]any{"approvalId": p.ID, "configVersion": p.ConfigVersion, "executionRunId": p.RunID, "toolCallId": p.ToolCallID, "operation": p.ToolName, "trustedBuiltin": p.TrustedBuiltin, "requiresHuman": p.RequiresHuman, "argumentsDigest": teamHash(p.Arguments)}
	if p.SessionID != "" && a.service != nil && a.service.Store != nil {
		x, err := a.service.Store.Session(ctx, p.SessionID)
		if err != nil {
			return harness.RejectOnce, err
		}
		if x.Team != nil {
			meta["bindingId"], meta["resourceIdentity"] = x.Team.BindingID, x.Team.ResourceIdentity
			meta["risk"] = p.Risk
			meta["reviewDecision"] = p.ReviewDecision
			meta["canRemember"] = p.TeamCanRemember
			if p.TrustedBuiltin {
				target, version, err := hr.TeamTarget(x, p)
				if err != nil {
					return harness.RejectOnce, nil
				}
				meta["normalizedTarget"], meta["expectedFileVersion"] = target, version
				for _, doc := range p.DocumentAccessesIn(x.CWD) {
					if !doc.Outside(x.CWD) {
						continue
					}
					if !x.TeamDocumentAllowed(doc.Write) {
						return harness.RejectOnce, nil
					}
					if doc.Write {
						meta["externalDocumentWrite"] = true
					} else {
						meta["externalDocumentRead"] = true
					}
				}
			}
		}
	}
	if p.MCPServer != "" && p.MCPTool != "" {
		meta["mcpServer"], meta["mcpTool"] = p.MCPServer, p.MCPTool
	}
	if p.ExternalACPParentID != "" {
		meta["externalAcpParentId"] = p.ExternalACPParentID
	} else if p.ToolName == "invoke_acp_agent" && p.ToolCallID != "" {
		meta["externalAcpParentId"] = p.ToolCallID
	}
	explicit := harness.ExplicitSecretApproval(p)
	var enrollment *secrets.Enrollment
	if p.CredentialScope != nil && a.service.CredentialVault != nil && !a.localCredentialForm() {
		fields, err := secrets.ApprovalFields(p)
		if err != nil {
			return harness.RejectOnce, err
		}
		enrollment, err = a.service.CredentialVault.NewEnrollment(ctx, secrets.CredentialScope(*p.CredentialScope), fields, a.remoteCredentialVersion())
		if err != nil {
			return harness.RejectOnce, err
		}
		if enrollment != nil {
			meta["credentialForm"] = enrollment.Form
		}
	}
	if enrollmentOnly && enrollment == nil {
		return harness.AllowOnce, nil
	}
	allow := map[string]string{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"}
	reject := map[string]string{"optionId": "reject_once", "name": "Reject once", "kind": "reject_once"}
	options := []map[string]string{allow, reject}
	refresh := p.CanRefreshSecrets && !p.OnceOnly && explicit && enrollment == nil && !enrollmentOnly
	if !p.OnceOnly && !explicit && enrollment == nil {
		options = []map[string]string{
			allow, {"optionId": "allow_always", "name": "Allow identical calls in this session", "kind": "allow_always"},
			reject, {"optionId": "reject_always", "name": "Reject identical calls in this session", "kind": "reject_always"},
		}
	} else if refresh {
		options = []map[string]string{allow, {
			"optionId": string(harness.AllowSecretRefresh), "kind": "allow_always",
			"name": "Remember updates to the same bound secrets in this session. Ask and high-risk commands require an exact match.",
		}, reject}
	}
	if p.CanRememberWorkspace && !p.OnceOnly && enrollment == nil && !enrollmentOnly && (!explicit || refresh) {
		id, name := harness.AllowWorkspace, "Allow identical calls in this workspace across sessions and restarts"
		if refresh {
			id, name = harness.AllowWorkspaceSecretRefresh, "Remember updates to the same bound secrets for this workspace and source. Ask and high-risk commands require an exact match."
		}
		// Keep the session-only choice first for clients that select by kind.
		options = slices.Insert(options, 2, map[string]string{"optionId": string(id), "kind": "allow_always", "name": name})
	}
	if explicit || enrollment != nil {
		detail := "本次凭据授权 · " + p.ToolName + "\n"
		if refresh {
			detail = "命令请求写回密钥库 · " + p.ToolName + "\n"
		}
		if enrollment != nil {
			detail = "填写本次调用缺少的服务凭据 · " + p.ToolName + "\n"
		}
		if scope := p.CredentialScope; scope != nil {
			allow["name"] = "允许本次"
			reject["name"] = "拒绝本次"
			detail += "调用方  " + scope.Consumer + "\n服务  " + scope.Service + "\n账号别名  " + scope.Account + "\n"
		} else if p.CredentialTarget != "" {
			detail += "服务  " + p.CredentialTarget + "\n"
		}
		detail += secrets.MaskOutput(string(p.Arguments))
		call["content"] = []any{map[string]any{"type": "content", "content": map[string]string{"type": "text", "text": detail}}}
		meta["credentialApproval"] = true
	} else if len(p.Arguments) != 0 {
		// Show what this decision will run, including shell arguments.
		detail := secrets.MaskOutput(string(p.Arguments))
		call["content"] = []any{map[string]any{"type": "content", "content": map[string]string{"type": "text", "text": detail}}}
	}
	request := map[string]any{"sessionId": p.SessionID, "toolCall": call, "options": options, "_meta": map[string]any{"deerflow": meta}}
	var response struct {
		Meta struct {
			Credential *secrets.SealedCredential `json:"sealedCredential"`
		} `json:"_meta"`
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := a.peer.Call(ctx, "session/request_permission", request, &response); err != nil {
		return harness.PermissionCancelled, a.connectionError(ctx, err)
	}
	// Stop sends session/cancel before answering pending permissions. The
	// reader routes replies independently, so join that earlier notification
	// before a reply can preserve a wait or grant another execution attempt.
	if err := a.peer.DrainNotifications(ctx); err != nil {
		return harness.PermissionCancelled, a.connectionError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return harness.PermissionCancelled, err
	}
	if response.Outcome.Outcome == "cancelled" {
		return harness.PermissionCancelled, nil
	}
	if response.Outcome.Outcome != "selected" {
		return harness.RejectOnce, fmt.Errorf("invalid permission outcome")
	}
	decision := harness.PermissionDecision(response.Outcome.OptionID)
	if decision == harness.AllowOnce && enrollment != nil && response.Meta.Credential == nil {
		return harness.RejectOnce, errors.New("secure enrollment was required but the connected client returned only approval; no credential was saved or used")
	}
	if sealed := response.Meta.Credential; sealed != nil {
		if enrollment == nil || decision != harness.AllowOnce {
			return harness.RejectOnce, harness.ErrPermissionDenied
		}
		if err := a.service.Coordinator.Authorize(p.SessionID, a.owner); err != nil {
			return harness.RejectOnce, err
		}
		if err := enrollment.Save(ctx, a.service.CredentialVault, sealed); err != nil {
			return harness.RejectOnce, err
		}
	}
	for _, option := range options {
		if option["optionId"] == response.Outcome.OptionID {
			return decision, nil
		}
	}
	return harness.RejectOnce, harness.ErrPermissionDenied
}
