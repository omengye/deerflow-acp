// Package host owns immutable policy, role leases and resources for ADK attempts.
package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/circuitbreaker"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"google.golang.org/adk/v2/agent/llmagent"
)

// Config pins host policies and service dependencies for ADK invocations.
type Config struct {
	ProviderOwnsKey                               bool
	API                                           harness.ModelAPI
	Network                                       harness.NetworkConfig
	Provider, APIKey, BaseURL, Model, Instruction string
	OutputTokenParameter                          harness.OutputTokenParameter
	ModelRoutes                                   map[string]harness.ModelRoute
	AuxiliaryModel                                string
	ModelReasoningEfforts                         map[string][]string
	ModelThinking                                 map[string]harness.ThinkingConfig
	ModelOutputLimits                             map[string]harness.ModelOutputLimits
	Models                                        []harness.ConfigValue
	MaxIterations                                 int
	Budget                                        harness.BudgetLimits
	BudgetLedger                                  *durablebudget.Ledger
	Media                                         harness.MediaConfig
	WindowStore                                   harness.WindowStore
	GoalStore                                     harness.GoalStore
	GoalAutoContinue                              bool
	Compaction                                    harness.CompactionConfig
	ContextWindows                                map[string]int
	DisableSubAgent                               bool
	Subagents                                     *harness.SubagentsConfig
	Delegations                                   *agents.Controller
	ToolPolicy                                    harness.ToolPolicy
	PermissionMode                                harness.PermissionMode
	PermissionRules                               harness.PermissionRuleSet
}

type Engine struct {
	config       Config
	roles        *agents.Registry
	models       *atomic.Pointer[ModelCatalog]
	breaker      *circuitbreaker.Registry
	roleOverride bool
}

func providerCircuitKey(snap ModelCatalog, modelName string) string {
	provider, baseURL, target := snap.Provider, snap.BaseURL, modelName
	if route, ok := snap.ModelRoutes[modelName]; ok {
		provider, baseURL = route.Provider, route.BaseURL
		if route.Model != "" {
			target = route.Model
		}
	}
	if target == "" {
		target = snap.Model
	}
	return strings.ToLower(strings.TrimSpace(provider)) + "|" + strings.TrimRight(strings.TrimSpace(baseURL), "/") + "|" + strings.TrimSpace(target)
}

// ResetModelCircuit clears an open circuit breaker for the given model (or all
// models when modelName is empty), allowing an immediate retry.
func (e *Engine) ResetModelCircuit(modelName string) {
	if e == nil || e.breaker == nil {
		return
	}
	if strings.TrimSpace(modelName) == "" {
		e.breaker.ResetAll()
		return
	}
	e.breaker.Reset(providerCircuitKey(e.modelSnapshot(), modelName))
}

// RunExtensions is constructed exactly once for a run. State must describe the
// immutable resources used by both Tools and Handlers; it enters the execution
// contract and checkpoint. Cleanup runs after all tracked execution has joined.
type RunExtensions struct {
	MCP                                            *mcp.Lease
	MCPExposure, MCPOrigin                         string
	MCPHostRestore                                 bool
	Tools                                          []hosttool.Tool
	InstructionAppend, ForegroundInstructionAppend string
	SkillNames                                     []string
	RoleSkillTool                                  func([]string) (hosttool.Tool, error)
	ModelToolFactory                               func(context.Context, string) ([]hosttool.Tool, error)
	RoleToolFactory                                func(context.Context) ([]hosttool.Tool, error)
	BeforeModel                                    []llmagent.BeforeModelCallback
	BindToolModel                                  func(TextModel)
	PostRunFactory                                 func(context.Context, TextModel) (func(context.Context, string, bool) error, error)
	Cleanup                                        func() error
	State                                          json.RawMessage
}

type TextModel interface {
	Generate(context.Context, provider.TextRequest) (provider.TextResult, error)
}

const SecretManageToolName = "secret_manage"
const persistenceCleanupTimeout = 15 * time.Second

func New(ctx context.Context, config Config) (*Engine, error) {
	if err := config.PermissionMode.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if err := config.PermissionRules.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	config.PermissionRules = slices.Clone(config.PermissionRules)
	if err := config.ToolPolicy.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if err := validateBudget(config.Budget); err != nil {
		return nil, err
	}
	var err error
	config.Compaction, err = normalizeCompaction(config.Compaction)
	if err != nil {
		return nil, err
	}
	if config.MaxIterations < 0 {
		return nil, errors.New("max iterations must not be negative; 0 disables the limit")
	}
	config.ToolPolicy.Allowlist = slices.Clone(config.ToolPolicy.Allowlist)
	config.ToolPolicy.Denylist = slices.Clone(config.ToolPolicy.Denylist)
	if config.Delegations == nil {
		config.Delegations, err = agents.NewController(nil)
		if err != nil {
			return nil, err
		}
	}
	e := &Engine{config: config, models: &atomic.Pointer[ModelCatalog]{}, breaker: circuitbreaker.New(circuitbreaker.Config{})}
	if err = e.ReloadModels(ctx, config); err != nil {
		return nil, err
	}
	return e, nil
}

func validateBudget(l harness.BudgetLimits) error {
	if l.MaxModelCalls < 0 || l.MaxToolCalls < 0 || l.MaxTokens < 0 || l.Timeout < 0 {
		return fmt.Errorf("budget limits must not be negative")
	}
	return nil
}
