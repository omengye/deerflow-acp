package eino

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/checkpoint"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/network"
)

// turnItem records durable input identity and the immutable execution policy.
// Runtime.BeginRun commits the actual accepted content before Engine.Run.
// An explicit resume never substitutes new prompt text for the interrupted item.
type turnItem struct {
	RoleRevision, BindingDigest, RouteRevision string `json:",omitempty"`
	InputID, SessionID                         string
	ConfigVersion                              int64
	Model, Mode, ApprovalMode                  string
	Subagents                                  bool
	Workspace, Contract                        string
	RootBudgetID                               string
	SourceKind, SourceSHA, SourceContentSHA    string
	ReasoningEffort                            string `json:",omitempty"`
	ThinkingMode                               string `json:",omitempty"`
}

func itemFor(req harness.RunRequest) turnItem {
	inputID := req.InputID
	if inputID == "" {
		inputID = req.RunID
	}
	binding := ""
	if req.Session.Team != nil {
		binding = req.Session.Team.BindingDigest
	}
	return turnItem{RoleRevision: req.Session.RoleRevision, BindingDigest: binding, RouteRevision: req.Session.RouteRevision, InputID: inputID, SessionID: req.Session.ID, ConfigVersion: req.Session.ConfigVersion, Model: req.Session.Model, ReasoningEffort: req.Session.ReasoningEffort, ThinkingMode: req.Session.ThinkingMode, Mode: req.Session.Mode, ApprovalMode: req.Session.ApprovalMode, Subagents: req.Session.Subagents, Workspace: req.Session.CWD, RootBudgetID: req.RootBudgetID}
}

func (e *Engine) executionContract(infos []*schema.ToolInfo, extension json.RawMessage, legacyOutput int, trusted ...map[string]bool) (string, error) {
	// Preserve the base digest for runs whose approval policy is unchanged.
	// PreparedAttempt binds the direct-search revision after role/goal identity.
	const basePermissionPolicy = "trusted-builtins-v3-scoped-credential-reads"
	routes := maps.Clone(e.config.ModelRoutes)
	for name, route := range routes {
		route.API = contractModelAPI(route.API)
		routes[name] = route
	}
	var policy *harness.ToolPolicy
	if e.config.ToolPolicy.Allowlist != nil || len(e.config.ToolPolicy.Denylist) > 0 {
		policy = &e.config.ToolPolicy
	}
	// Preserve the field order hashed by older checkpoints. The retired field
	// comes only from that root's persisted policy and never limits a request.
	type contractBudget struct {
		harness.BudgetLimits
		LegacyOutput int           `json:"maxOutputTokens,omitempty"`
		Timeout      time.Duration `json:"timeout,omitempty"`
	}
	budget := contractBudget{e.config.Budget, legacyOutput, e.config.Budget.Timeout}
	data, err := json.Marshal(struct {
		Provider, BaseURL, Model, Instruction string
		OutputTokenParameter                  harness.OutputTokenParameter
		ModelRoutes                           map[string]harness.ModelRoute `json:",omitempty"`
		MaxIterations                         int
		Budget                                contractBudget
		DisableSubagent                       bool
		Tools                                 []*schema.ToolInfo
		Extension                             json.RawMessage
		Media                                 harness.MediaConfig
		Compaction                            harness.CompactionConfig
		ToolPolicy                            *harness.ToolPolicy `json:",omitempty"`
		PermissionMode                        harness.PermissionMode
		PermissionRules                       harness.PermissionRuleSet `json:",omitempty"`
		Subagents                             *harness.SubagentsConfig  `json:",omitempty"`
		ContextWindows                        map[string]int            `json:",omitempty"`
		ContextPolicy                         string
		ModelThinking                         map[string]harness.ThinkingConfig    `json:",omitempty"`
		ModelOutputLimits                     map[string]harness.ModelOutputLimits `json:",omitempty"`
		PermissionPolicy                      string
		TrustedBuiltins                       []map[string]bool
		Network                               string           `json:",omitempty"`
		API                                   harness.ModelAPI `json:",omitempty"`
	}{e.config.Provider, e.config.BaseURL, e.config.Model, e.config.Instruction, e.config.OutputTokenParameter, routes, e.config.MaxIterations, budget, e.config.DisableSubAgent, infos, extension, e.config.Media, e.config.Compaction, policy, e.config.PermissionMode, e.config.PermissionRules, e.config.Subagents, e.config.ContextWindows, "adaptive-window-compaction-v3/output-parameter-v1/output-continuation-v2/stopped-tool-followup-v1/unknown-tool-feedback-v1/user-input-v1/progress-v1/continuity-v1/steering-v1", e.config.ModelThinking, e.config.ModelOutputLimits, basePermissionPolicy, trusted, network.Fingerprint(e.config.Network), contractModelAPI(e.config.API)})
	if err != nil {
		return "", fmt.Errorf("encode execution contract: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (e *Engine) turnLoop(ctx context.Context, req harness.RunRequest, resumeID, contract string, resumeContracts []string, extension json.RawMessage, budget *runBudget, saved *checkpointEnvelope, agent adk.Agent, consume func(*adk.AsyncIterator[*adk.AgentEvent]) error) (*adk.TurnLoop[turnItem, *schema.Message], *checkedCheckpoints, error) {
	hooks := executionHooks(ctx)
	params, err := resumeParams(hooks, saved)
	if err != nil {
		return nil, nil, err
	}
	key := CheckpointID(req.RunID)
	if resumeID != "" {
		key = resumeID
		if saved == nil {
			return nil, nil, fmt.Errorf("%w: checkpoint was not loaded", harness.ErrInvalidInput)
		}
	}
	item := itemFor(req)
	item.Contract = contract
	source, err := executionInputSource(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	if source != nil {
		item.SourceKind, item.SourceSHA, item.SourceContentSHA = source.Kind, source.SHA, source.ContentSHA
	}
	var input []*schema.Message
	if resumeID == "" {
		input, err = e.input(ctx, req)
		if err != nil {
			return nil, nil, err
		}
	}
	catalog, err := e.RoleCatalog()
	if err != nil {
		return nil, nil, err
	}
	checkpoints := &checkedCheckpoints{inner: e.config.CheckpointStore, key: key, budget: budget, extension: append(json.RawMessage(nil), extension...), cached: saved, hooks: hooks, inputSource: source, roles: catalog}
	sessionID, sessionStore := req.Session.ID, e.config.SessionStore
	if source != nil && hooks.InputSource.RoleContext != nil {
		// Private context comes from the committed role snapshot. Checkpoints
		// retain its native state; never load or append the root conversation.
		sessionID, sessionStore = "", nil
	}
	loop := adk.NewTurnLoop(adk.TurnLoopConfig[turnItem, *schema.Message]{
		Store: checkpoints, CheckpointID: key, SessionID: sessionID, SessionStore: sessionStore,
		GenInput: func(_ context.Context, _ *adk.TurnLoop[turnItem, *schema.Message], items []turnItem) (*adk.GenInputResult[turnItem, *schema.Message], error) {
			if resumeID != "" {
				return nil, fmt.Errorf("%w: checkpoint has no suspended execution", harness.ErrInvalidInput)
			}
			if len(items) != 1 || items[0] != item {
				return nil, fmt.Errorf("%w: unexpected persisted input identity", harness.ErrInvalidInput)
			}
			return &adk.GenInputResult[turnItem, *schema.Message]{Input: &adk.AgentInput{Messages: input, EnableStreaming: true}, Consumed: items}, nil
		},
		GenResume: func(_ context.Context, _ *adk.TurnLoop[turnItem, *schema.Message], interrupted, unhandled, newItems []turnItem) (*adk.GenResumeResult[turnItem, *schema.Message], error) {
			if resumeID == "" {
				return nil, fmt.Errorf("%w: explicit checkpoint resume is required", harness.ErrInvalidInput)
			}
			if len(interrupted) != 1 || len(unhandled) != 0 || len(newItems) != 1 || newItems[0] != item {
				return nil, fmt.Errorf("%w: unexpected checkpoint input identity", harness.ErrInvalidInput)
			}
			previous := interrupted[0]
			// Local legacy callers historically supplied a fresh invocation ID.
			// Durable execution preserves its original accepted input identity.
			if saved.Version == 1 && hooks == nil {
				previous.InputID = item.InputID
			}
			// Every alias was re-hashed from the current complete policy with
			// one explicitly compatible builtin schema. All other settings and
			// the durable input/session identity must still match exactly.
			if slices.Contains(resumeContracts, previous.Contract) {
				previous.Contract = item.Contract
			}
			if previous != item {
				return nil, fmt.Errorf("%w: checkpoint session or policy changed", harness.ErrInvalidInput)
			}
			return &adk.GenResumeResult[turnItem, *schema.Message]{Consumed: []turnItem{item}, ResumeParams: params}, nil
		},
		PrepareAgent: func(context.Context, *adk.TurnLoop[turnItem, *schema.Message], []turnItem) (adk.Agent, error) {
			return agent, nil
		},
		OnAgentEvents: func(_ context.Context, tc *adk.TurnContext[turnItem, *schema.Message], events *adk.AsyncIterator[*adk.AgentEvent]) error {
			// Permit checkpoint mutations only after TurnLoop has entered agent
			// execution (and on resume, after runner.resumeInternal consumed the
			// loaded checkpoint), so pre-start cancellations never overwrite it.
			checkpoints.allowWrites()
			err := consume(events)
			// One accepted foreground input owns this invocation. Background
			// notifications will be admitted explicitly by the runtime scheduler.
			tc.Loop.Stop()
			return err
		},
	})
	if accepted, _ := loop.Push(item); !accepted {
		return nil, nil, errors.New("turn loop refused accepted input")
	}
	return loop, checkpoints, nil
}

// The envelope pins the execution budget and extension state alongside opaque
// native state. New writes frame metadata and losslessly compressed native bytes;
// old v1/v2 JSON envelopes remain readable with their original budget semantics.
type checkpointEnvelope struct {
	Version          int                           `json:"version"`
	Native           []byte                        `json:"native"`
	Budget           *budgetSnapshot               `json:"budget"`
	Ledger           *durablebudget.Identity       `json:"ledger,omitempty"`
	Extension        json.RawMessage               `json:"extension,omitempty"`
	Interrupts       []ExecutionInterruptBinding   `json:"interrupts,omitempty"`
	TaskWaits        []interaction.TaskWaitBinding `json:"taskWaits,omitempty"`
	TaskWaitsEnabled bool                          `json:"taskWaitsEnabled,omitempty"`
	UserInputEnabled *bool                         `json:"userInputEnabled,omitempty"`
	InputSource      *executionSourceIdentity      `json:"inputSource,omitempty"`
	Roles            *agents.Catalog               `json:"roles,omitempty"`
}

// Old TurnLoop checkpoints keep the accepted contract in the interrupted item.
// Project only that field from the outer gob. The runner payload stays opaque.
func (s *checkpointEnvelope) interruptedContract() string {
	var outer struct{ CanceledItems []struct{ Contract string } }
	if gob.NewDecoder(bytes.NewReader(s.Native)).Decode(&outer) != nil || len(outer.CanceledItems) != 1 {
		return ""
	}
	return outer.CanceledItems[0].Contract
}

// Native TurnLoop can persist pending resume items or empty-state envelopes
// when stopped before the runner produces resumable state. DeerFlow's
// GenResume only accepts a single interrupted item with runner state and
// no queued unhandled or resume items.
func isResumableTurnCheckpoint(data []byte) bool {
	var outer struct {
		RunnerCheckpoint []byte
		HasRunnerState   bool
		UnhandledItems   []turnItem
		ResumeItems      []turnItem
		CanceledItems    []turnItem
	}
	if gob.NewDecoder(bytes.NewReader(data)).Decode(&outer) != nil {
		return false
	}
	return outer.HasRunnerState && len(outer.RunnerCheckpoint) > 0 &&
		len(outer.CanceledItems) == 1 && len(outer.UnhandledItems) == 0 && len(outer.ResumeItems) == 0
}

func decodeCheckpointEnvelope(data []byte) (*checkpointEnvelope, error) {
	metadata, native, stats, err := checkpoint.Unpack(data)
	if err != nil {
		return nil, err
	}
	var saved checkpointEnvelope
	if err := json.Unmarshal(metadata, &saved); err != nil {
		return nil, fmt.Errorf("%w: decode harness checkpoint: %v", harness.ErrCheckpointInvalid, err)
	}
	if stats.Format != "legacy-json" {
		if len(saved.Native) != 0 {
			return nil, fmt.Errorf("%w: framed metadata duplicates native state", harness.ErrCheckpointInvalid)
		}
		saved.Native = native
	}
	if len(saved.Native) == 0 || (saved.Version != 1 && saved.Version != 2) || (saved.Version == 1 && (saved.Budget == nil || saved.Ledger != nil)) || (saved.Version == 2 && (saved.Ledger == nil || saved.Budget != nil)) {
		return nil, fmt.Errorf("%w: unsupported or empty harness checkpoint", harness.ErrCheckpointInvalid)
	}
	if saved.Roles != nil {
		if err := saved.Roles.Validate(); err != nil {
			return nil, fmt.Errorf("%w: saved role catalog: %v", harness.ErrCheckpointInvalid, err)
		}
	}
	return &saved, nil
}

func loadCheckpointEnvelope(ctx context.Context, store adk.CheckPointStore, key string) (*checkpointEnvelope, error) {
	if !strings.HasPrefix(key, "harness/turn/v1/") {
		return nil, fmt.Errorf("%w: unsupported checkpoint format", harness.ErrInvalidInput)
	}
	data, found, err := store.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	if !found || len(data) == 0 {
		return nil, harness.ErrNotFound
	}
	return decodeCheckpointEnvelope(data)
}

// Native TurnLoop may Delete after a rejected/corrupt resume, and its iterator
// can end before provider I/O and resource cleanup. Buffer all mutations until
// the complete harness invocation has succeeded. Failed invocations leave the
// original bytes untouched, including failures after native resume validation.
// Consequently, attempts that fail after spending resources do not advance this
// checkpoint's budget; charging retries requires a separate durable ledger.
type checkedCheckpoints struct {
	inner        adk.CheckPointStore
	mu           sync.Mutex
	err          error
	writeAllowed bool
	key          string
	budget       *runBudget
	extension    json.RawMessage
	cached       *checkpointEnvelope
	pending      bool
	delete       bool
	data         []byte
	hooks        *ExecutionHooks
	interrupts   []ExecutionInterruptBinding
	taskWaits    []interaction.TaskWaitBinding
	inputSource  *executionSourceIdentity
	roles        *agents.Catalog
	userInput    bool
}

func (s *checkedCheckpoints) setInterrupts(bindings []ExecutionInterruptBinding, waits []interaction.TaskWaitBinding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interrupts = append([]ExecutionInterruptBinding(nil), bindings...)
	s.taskWaits = append([]interaction.TaskWaitBinding(nil), waits...)
}

func (s *checkedCheckpoints) allowWrites() { s.mu.Lock(); s.writeAllowed = true; s.mu.Unlock() }
func (s *checkedCheckpoints) record(err error) {
	if err != nil {
		s.mu.Lock()
		s.err = errors.Join(s.err, err)
		s.mu.Unlock()
	}
}
func (s *checkedCheckpoints) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if key == s.key && s.cached != nil {
		return append([]byte(nil), s.cached.Native...), true, nil
	}
	data, ok, err := s.inner.Get(ctx, key)
	if err == nil && ok && len(data) > 0 {
		var saved *checkpointEnvelope
		saved, err = decodeCheckpointEnvelope(data)
		if err == nil {
			data = saved.Native
		}
	}
	s.record(err)
	return data, ok, err
}
func (s *checkedCheckpoints) Set(_ context.Context, key string, data []byte) error {
	return s.stage(key, data, false)
}
func (s *checkedCheckpoints) Delete(_ context.Context, key string) error {
	return s.stage(key, nil, true)
}
func (s *checkedCheckpoints) stage(key string, data []byte, remove bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.writeAllowed {
		return nil
	}
	if key != s.key {
		err := fmt.Errorf("unexpected checkpoint mutation: %q", key)
		s.err = errors.Join(s.err, err)
		return err
	}
	if !remove && !isResumableTurnCheckpoint(data) {
		return nil
	}
	s.pending, s.delete, s.data = true, remove, append([]byte(nil), data...)
	return nil
}
func (s *checkedCheckpoints) commit(ctx context.Context, deleteAllowed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if !s.pending {
		return nil
	}
	var err error
	if s.delete {
		// A provider can return context.Canceled without native resumable state.
		// Cancellation never consumes the previous checkpoint just because alpha
		// cleanup requested its deletion; only a completed turn can do so.
		if !deleteAllowed {
			return nil
		}
		if s.hooks != nil && s.hooks.StageCheckpoint != nil {
			err = s.hooks.StageCheckpoint(ctx, StagedExecutionCheckpoint{ID: s.key, Remove: true})
		} else if d, ok := s.inner.(adk.CheckPointDeleter); ok {
			err = d.Delete(ctx, s.key)
		} else {
			// Eino's Get/Set-only store contract uses empty data as no state.
			err = s.inner.Set(ctx, s.key, nil)
		}
	} else {
		envelope := checkpointEnvelope{Native: s.data, Extension: s.extension, Interrupts: append([]ExecutionInterruptBinding(nil), s.interrupts...), InputSource: s.inputSource, Roles: s.roles}
		envelope.TaskWaits = append([]interaction.TaskWaitBinding(nil), s.taskWaits...)
		envelope.TaskWaitsEnabled = s.hooks != nil && s.hooks.TaskWaitsEnabled
		envelope.UserInputEnabled = &s.userInput
		if s.budget.ledger != nil {
			envelope.Version = 2
			envelope.Ledger, err = s.budget.durableIdentity(ctx)
		} else {
			envelope.Version = 1
			var snapshot budgetSnapshot
			snapshot, err = s.budget.snapshot()
			envelope.Budget = &snapshot
		}
		if err == nil {
			// Only small control metadata is JSON. Native gob bytes are framed
			// directly, avoiding base64 and duplicate JSON buffers on every pause.
			envelope.Native = nil
			var metadata, data []byte
			metadata, err = json.Marshal(envelope)
			if err == nil {
				data, _, err = checkpoint.Pack(metadata, s.data)
			}
			if err == nil {
				if s.hooks != nil && s.hooks.StageCheckpoint != nil {
					err = s.hooks.StageCheckpoint(ctx, StagedExecutionCheckpoint{ID: s.key, Data: data, Interrupts: append([]ExecutionInterruptBinding(nil), s.interrupts...), TaskWaits: append([]interaction.TaskWaitBinding(nil), s.taskWaits...)})
				} else {
					err = s.inner.Set(ctx, s.key, data)
				}
			}
		}
	}
	if err != nil {
		s.err = errors.Join(s.err, err)
		return err
	}
	s.pending = false
	return nil
}
func (s *checkedCheckpoints) failure() error { s.mu.Lock(); defer s.mu.Unlock(); return s.err }
