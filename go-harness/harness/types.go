// Package harness defines the transport-independent public contract of DeerFlow.
// Eino and ACP types are deliberately confined to their internal adapters.
package harness

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrInvalidInput      = errors.New("invalid input")
	ErrContextLimit      = errors.New("model context limit")
	ErrNoProgress        = errors.New("agent stopped without progress")
	ErrNotFound          = errors.New("not found")
	ErrBusy              = errors.New("session is busy")
	ErrQueueTimeout      = errors.New("run queue timeout")
	ErrNotAttached       = errors.New("session is not attached to this connection")
	ErrAttachedElsewhere = errors.New("session is attached to another connection")
	ErrPermissionDenied  = errors.New("permission denied")
)

type Content struct {
	Type        string    `json:"type"`
	Text        string    `json:"text,omitempty"`
	Data        string    `json:"data,omitempty"`
	MimeType    string    `json:"mimeType,omitempty"`
	URI         string    `json:"uri,omitempty"`
	OutputURI   string    `json:"-"` // Local presentation hint, populated only for transport.
	Name        string    `json:"name,omitempty"`
	Size        *int64    `json:"size,omitempty"`
	Description string    `json:"description,omitempty"`
	Asset       *AssetRef `json:"asset,omitempty"`
}

type Message struct {
	Role    string    `json:"role"`
	Content []Content `json:"content"`
}

type Session struct {
	SessionSelection
	ID              string `json:"id"`
	CWD             string `json:"cwd"`
	Title           string `json:"title,omitempty"`
	Mode            string `json:"mode"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	ThinkingMode    string `json:"thinkingMode,omitempty"`
	ApprovalMode    string `json:"approvalMode"`
	// Per-execution authority is persisted with the run, never in SessionSelection
	// or the desktop session settings. Old runs carry neither capability.
	BotChannel       *BotChannelPolicy `json:"botChannel,omitempty"`
	DesktopAuto      bool              `json:"desktopAuto,omitempty"`
	Subagents        bool              `json:"subagents"`
	ConfigVersion    int64             `json:"configVersion"`
	BudgetVersion    int64             `json:"budgetVersion,omitempty"`
	MaxRunTokens     int64             `json:"maxRunTokens,omitempty"`
	MaxRunModelCalls int               `json:"maxRunModelCalls,omitempty"`
	MaxRunToolCalls  int               `json:"maxRunToolCalls,omitempty"`
	CreatedAt        time.Time         `json:"createdAt"`
	UpdatedAt        time.Time         `json:"updatedAt"`
}

// RetentionPolicy controls automatic cleanup of detached sessions. A zero
// ClosedDays expires explicitly closed sessions immediately; InactiveDays must
// be positive whenever Enabled is true.
type RetentionPolicy struct {
	Enabled       bool
	ClosedDays    int
	InactiveDays  int
	CheckInterval time.Duration
}

type RunRequest struct {
	RoleSkills []string    `json:"-"`
	RoleTools  *ToolPolicy `json:"-"`
	Session    Session
	RunID      string
	// RootBudgetID binds this logical execution and its delegated work to the
	// host-owned durable budget. Callers cannot supply a new policy on resume.
	RootBudgetID string
	InputID      string
	Input        []Content
	History      []Message
}

type Usage struct {
	InputTokens     int64 `json:"inputTokens"`
	OutputTokens    int64 `json:"outputTokens"`
	TotalTokens     int64 `json:"totalTokens"`
	CachedTokens    int64 `json:"cachedTokens,omitempty"`
	ReasoningTokens int64 `json:"reasoningTokens,omitempty"`
	Estimated       bool  `json:"estimated,omitempty"`
}

// ContextBreakdown estimates how the latest lead model request's input
// context was distributed across major categories. Categories are disjoint
// estimates in tokens; provider-reported Used remains authoritative overall.
type ContextBreakdown struct {
	System         int64 `json:"system"`
	Skills         int64 `json:"skills"`
	ToolSchemas    int64 `json:"toolSchemas"`
	MCPToolSchemas int64 `json:"mcpToolSchemas,omitempty"`
	History        int64 `json:"history"`
	ToolOutputs    int64 `json:"toolOutputs"`
	Media          int64 `json:"media,omitempty"`
}

// ContextUsage is the context occupancy of one model request in the lead
// conversation (run event) or in a delegated invocation (task-tree node).
type ContextUsage struct {
	Size                int64             `json:"size"`
	Used                int64             `json:"used"`
	CompactionThreshold int64             `json:"compactionThreshold,omitempty"`
	OutputReserve       int64             `json:"outputReserve,omitempty"`
	EstimateScale       float64           `json:"estimateScale,omitempty"`
	Breakdown           *ContextBreakdown `json:"breakdown,omitempty"`
}

type PlanEntry struct {
	Content  string `json:"content"`
	Status   string `json:"status"`
	Priority string `json:"priority"`
}

// PermissionTrace is host-only provenance for the initial tool receipt.
// It is never sent to a model, persisted in chat history, or used to grant access.
type PermissionTrace struct {
	Session       Session
	Route, RuleID string
}

// ModelRetry is a transient foreground activity. An empty value clears it.
type ModelRetry struct {
	Attempt    int   `json:"attempt"`
	Limit      int   `json:"limit"`
	StatusCode int   `json:"statusCode"`
	RetryAtMs  int64 `json:"retryAtMs"`
}

type RunEvent struct {
	ModelRetry      *ModelRetry      `json:"-"`
	PermissionTrace *PermissionTrace `json:"-"`
	Sequence        int64            `json:"sequence,omitempty"`
	SessionID       string           `json:"sessionId"`
	RunID           string           `json:"runId"`
	Kind            string           `json:"kind"`
	AgentName       string           `json:"agentName,omitempty"`
	Text            string           `json:"text,omitempty"`
	ToolCallID      string           `json:"toolCallId,omitempty"`
	ToolName        string           `json:"toolName,omitempty"`
	Status          string           `json:"status,omitempty"`
	Arguments       json.RawMessage  `json:"arguments,omitempty"`
	Content         []Content        `json:"content,omitempty"`
	Usage           *Usage           `json:"usage,omitempty"`
	ContextUsage    *ContextUsage    `json:"contextUsage,omitempty"`
	Plan            []PlanEntry      `json:"plan,omitempty"`
	Timing          *ModelTiming     `json:"timing,omitempty"`
	Receipt         *ToolReceipt     `json:"receipt,omitempty"`
	// UserMessageID preserves a client-supplied identity on user_message events.
	UserMessageID string `json:"userMessageId,omitempty"`
	// Replay-only RFC3339 timestamps from the owning run, never from stored
	// message content. The end time is absent for non-terminal runs.
	ReplayStartedAt   string `json:"-"`
	ReplayCompletedAt string `json:"-"`
	// Public title from a foreground external ACP tool_call notification.
	ExternalToolActivity string              `json:"externalToolActivity,omitempty"`
	Steering             *SteeringRecord     `json:"steering,omitempty"`
	Schedule             *ScheduleResultMeta `json:"schedule,omitempty"`
}

// ScheduleResultMeta carries host-authored provenance for a schedule_result
// event recorded in a target conversation (for example, the Bot main session).
type ScheduleResultMeta struct {
	ScheduleID      string `json:"scheduleId"`
	ScheduleName    string `json:"scheduleName"`
	OccurrenceID    string `json:"occurrenceId"`
	RunSessionID    string `json:"runSessionId,omitempty"`
	Status          string `json:"status"`
	Trigger         string `json:"trigger,omitempty"`
	Due             string `json:"due,omitempty"`
	AttentionReason string `json:"attentionReason,omitempty"`
}

// ModelTiming contains operational metadata only, never request or response text.
type ModelTiming struct {
	Purpose        string    `json:"purpose,omitempty"`
	StartedAt      time.Time `json:"started_at"`
	DurationMS     int64     `json:"duration_ms"`
	FirstTokenMS   *int64    `json:"first_token_ms,omitempty"`
	RequestAttempt int       `json:"request_attempt,omitempty"`
	StopReason     string    `json:"stop_reason,omitempty"`
	FinishReason   string    `json:"finish_reason,omitempty"`
	Estimated      bool      `json:"estimated,omitempty"`
	InputTokens    int64     `json:"input_tokens"`
	OutputTokens   int64     `json:"output_tokens"`
	// A missing cache counter means unknown, even if other usage is available.
	CachedTokens   *int64   `json:"cached_tokens,omitempty"`
	UncachedTokens *int64   `json:"uncached_tokens,omitempty"`
	CacheHitRatio  *float64 `json:"cache_hit_ratio,omitempty"`
	RootBudgetID   string   `json:"root_budget_id,omitempty"`
	AttemptID      string   `json:"attempt_id,omitempty"`
}

// ServiceCredentialScope is assigned by the host to the exact approved consumer.
type ServiceCredentialScope struct {
	Consumer string `json:"consumer"`
	Service  string `json:"service"`
	Account  string `json:"account"`
}

type PermissionRequest struct {
	ID            string `json:"id"`
	SessionID     string `json:"sessionId"`
	RunID         string `json:"runId"`
	ConfigVersion int64  `json:"configVersion"`
	ToolCallID    string `json:"toolCallId"`
	ToolName      string `json:"toolName"`
	// ExternalACPParentID ties a nested permission to the foreground tool row.
	ExternalACPParentID string `json:"externalAcpParentId,omitempty"`
	// TrustedBuiltin is assigned by engine constructors, never tool metadata.
	TrustedBuiltin   bool                    `json:"trustedBuiltin,omitempty"`
	CredentialTarget string                  `json:"credentialTarget,omitempty"`
	CredentialScope  *ServiceCredentialScope `json:"credentialScope,omitempty"`
	Arguments        json.RawMessage         `json:"arguments"`
	// MCPServer and MCPTool name the MCP origin of ToolName when the tool came
	// from an MCP server: the configured server name and the server's own tool
	// name. Clients use them instead of reproducing the exposed-name rules.
	// A session cache entry is valid only for the same origin.
	MCPServer string `json:"mcpServer,omitempty"`
	MCPTool   string `json:"mcpTool,omitempty"`
	// Advisory data from the bound adapter, never part of the permission
	// identity, a saved grant, the tool arguments or the client prompt.
	MCPReviewInfo json.RawMessage `json:"-"`
	// OnceOnly limits the live prompt without changing persisted request identity.
	OnceOnly bool `json:"-"`
	// CanRefreshSecrets is set only by the live permission broker. It permits
	// offering a separate, binding-limited grant instead of blanket approval.
	CanRefreshSecrets bool `json:"-"`
	// Offered only on eligible foreground requests from the local desktop.
	CanRememberWorkspace bool `json:"-"`
	// Risk is computed by the execution host after argument preparation.
	// It is only sent to the coordinator, never accepted from model inputs.
	Risk string `json:"-"`
	// Only the local host can attest a review. The coordinator still checks
	// membership, the live ceiling and all resource grants.
	ReviewDecision string `json:"-"`
	// Team approvals are persisted by the coordinator, never by the member.
	TeamCanRemember bool `json:"-"`
	RequiresHuman   bool `json:"requiresHuman,omitempty"`
}

type PermissionDecision string

const (
	AllowOnce          PermissionDecision = "allow_once"
	AllowAlways        PermissionDecision = "allow_always"
	AllowSecretRefresh PermissionDecision = "allow_secret_refresh"
	// These describe live user choices only. The broker converts them into
	// the existing per-call decisions before handing them to the engine.
	AllowWorkspace              PermissionDecision = "allow_workspace"
	AllowWorkspaceSecretRefresh PermissionDecision = "allow_workspace_secret_refresh"
	RejectOnce                  PermissionDecision = "reject_once"
	RejectAlways                PermissionDecision = "reject_always"
	PermissionCancelled         PermissionDecision = "cancelled"
)

type PermissionHandler func(context.Context, PermissionRequest) (PermissionDecision, error)
type EventHandler func(context.Context, RunEvent) error

type RunResult struct {
	StopReason string
	Limit      string
	// OptionalPostRunSkipped is host engine evidence that the optional hook
	// was never invoked for this terminal turn. It is not a success override.
	OptionalPostRunSkipped bool
	// Execution describes a durable waiting/terminal state when execution
	// recovery is enabled. It does not extend ACP's standard stopReason enum.
	Execution *ExecutionState
	// A notification can enqueue a new native task for its private parent.
	Background *BackgroundTask
}

// Engine must stop model/tool execution when ctx is cancelled and finish cleanup
// before returning. Event handlers may fail, which must also end the run.
type Engine interface {
	Run(context.Context, RunRequest, EventHandler, PermissionHandler) (RunResult, error)
}
