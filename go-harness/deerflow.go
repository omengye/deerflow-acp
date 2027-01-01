// Package deerflow assembles the embeddable harness and local ACP service.
package deerflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gofrs/flock"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/agent"
	acpclient "github.com/omengye/deerflow-acp/go-harness/internal/acp/client"
	agentregistry "github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/assets"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	budgetledger "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/configschema"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	hostengine "github.com/omengye/deerflow-acp/go-harness/internal/engine/host"
	"github.com/omengye/deerflow-acp/go-harness/internal/learning"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
	"github.com/omengye/deerflow-acp/go-harness/internal/network"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/runtimepaths"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/skillmaintenance"
	"github.com/omengye/deerflow-acp/go-harness/internal/skills"
	"github.com/omengye/deerflow-acp/go-harness/internal/skills/evolution"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"github.com/omengye/deerflow-acp/go-harness/internal/telemetry"
	"github.com/omengye/deerflow-acp/go-harness/internal/websearch"
)

type Config struct {
	StorageDomain          string
	ProviderOwnsKey        bool   // A linked provider supplies its own credential, including an empty one.
	RuntimeProfile         string // Host-selected portable user-data; empty for standalone SDK clients.
	EvolutionMigrationID   string // Internal startup journal identity.
	EvolutionMigrationPath string // Host launch path; not a customer setting.
	// ConfigPath is the host launch config.yaml; secret_manage import_config
	// moves its plaintext credentials into the secret vault.
	ConfigPath string
	Network    harness.NetworkConfig
	// MaxArtifactBytes limits each output artifact. Zero uses 500 MiB.
	MaxArtifactBytes int64
	DataDir          string
	Provider         string
	API              harness.ModelAPI
	APIKey           string
	BaseURL          string
	Model            string
	Instruction      string
	GoalAutoContinue bool
	WeChat           WeChatConfig
	// OutputTokenParameter controls only the default route's wire field.
	// ModelOutputLimits supplies the output allowance for each model route.
	OutputTokenParameter harness.OutputTokenParameter
	// MaxIterations is an optional per-agent loop limit; zero disables it.
	MaxIterations int
	// MaxActiveRuns bounds concurrent foreground executions across sessions.
	// Zero uses two slots. QueueTimeout is separate from the execution timeout;
	// zero disables the queue deadline.
	MaxActiveRuns int
	QueueTimeout  time.Duration
	// ContextWindow applies to Model. ContextWindows can specify sizes for
	// additional selectable models; unknown sizes do not produce ACP occupancy.
	ContextWindow  int
	ContextWindows map[string]int
	// Models are the public session choices. ModelRoutes maps non-default choice
	// IDs to host-owned backends; credentials never become session configuration.
	Models      []harness.ConfigValue
	ModelRoutes map[string]harness.ModelRoute
	// AuxiliaryModel is a trusted catalog choice. Empty follows the main model
	// for existing work and skips optional extra inference.
	AuxiliaryModel string
	// ModelReasoningEfforts allowlists the effort levels supported by each
	// configured model. Missing/empty entries do not expose an ACP selector.
	ModelReasoningEfforts map[string][]string
	ModelThinking         map[string]harness.ThinkingConfig
	ModelOutputLimits     map[string]harness.ModelOutputLimits
	DisableSubagents      bool
	// Subagents defines host-owned builtin overrides and custom roles. Runtime
	// model references are resolved by the configuration loader before Open.
	Subagents *harness.SubagentsConfig
	// ToolPolicy bounds the tool surface for every run, including native ADK
	// task and write_todos. Session configuration cannot enlarge this boundary.
	ToolPolicy harness.ToolPolicy
	// BuiltinTools maps the portable tools list to native Go implementations.
	// HostToolsAllowed separately opts into host_opencli. Nil preserves the SDK
	// workspace tool surface and does not enable any network or host adapter.
	BuiltinTools       []harness.BuiltinToolConfig
	HostToolsAllowed   bool
	Search             harness.SearchConfig
	SearchSettingsPath string
	search             *websearch.Manager
	// PermissionMode is the default for new sessions. Empty selects Auto.
	PermissionMode harness.PermissionMode
	// PermissionRules layers fine-grained Deny > Ask > Allow rules over
	// PermissionMode (matching tools, MCP origins, command prefix/regex, paths).
	PermissionRules harness.PermissionRuleSet
	// PermissionReviewModel is the optional settings name. PermissionReviewChoice
	// is the host-resolved catalog key, pinned independently of session models.
	PermissionAudit        harness.PermissionAuditPolicy
	PermissionReviewModel  string
	PermissionReviewChoice string
	// BackgroundWorkers bounds concurrent native background attempts. Zero uses
	// four workers. Native ADK sessions expose delegation when subagents are on.
	BackgroundWorkers int
	// Nil uses DefaultBudgetLimits. A non-nil zero value disables all quotas.
	// Token accounting is estimated until the provider reports actual usage.
	Budget *harness.BudgetLimits
	// DailyProactiveTokens and DailyProactiveCalls optionally bound daily
	// automatic/proactive Bot model spend. Zero disables each cap (default).
	DailyProactiveTokens int64
	DailyProactiveCalls  int
	MCP                  harness.MCPPolicy
	// HostMCPRecipes grants separate, exact-workspace host resource authority.
	// Nil preserves client-owned MCP behavior and never reconstructs client data.
	HostMCPRecipes []harness.HostMCPRecipe
	// ACPAgents is an explicit allowlist for optional external stdio delegation.
	// Empty disables the invoke_acp_agent tool.
	ACPAgents map[string]harness.ACPAgentConfig
	Sandbox   harness.SandboxConfig
	Skills    harness.SkillsConfig
	// SkillValidator is a trusted, resource-bounded evaluator for operator
	// proposals. Nil keeps history/review readable but new candidates fail
	// validation. This dependency alone does not enable model skill tools.
	SkillValidator harness.SkillValidator
	// SkillGeneration enables an independently budgeted worker for explicit
	// operator requests. Nil leaves generation disabled and history readable.
	SkillGeneration *harness.SkillGenerationOptions
	// SkillLearning opts into delayed procedural extraction and, separately,
	// bounded consolidation and authorized skill matching. It
	// neither enables discovery nor publishes skills. Its explicit sublimits
	// stay inside the same maintenance budget when generation is configured.
	SkillLearning               *harness.SkillLearningOptions
	SkillExperienceExtractor    harness.SkillExperienceExtractor
	SkillExperienceConsolidator harness.SkillExperienceConsolidator
	SkillExperienceMatcher      harness.SkillExperienceMatcher
	// SkillDiscovery explicitly opts into selected automatic proposal triggers.
	// It requires SkillGeneration and shares its maintenance budget; experience
	// patterns additionally require all learning stages; publication needs a
	// separate learning auto_patch grant or explicit review.
	// Nil leaves automatic selection disabled, including after migration.
	SkillDiscovery *harness.SkillDiscoveryOptions
	// SkillAutoPatch enables bounded publication and durable regression monitoring.
	// ExperiencePatternsEnabled is an independent learning publication opt-in.
	SkillAutoPatch *harness.SkillAutoPatchOptions
	// SkillBehavior evaluates host-defined fixtures using the independent
	// maintenance worker. Both options and evaluator must be supplied together.
	// It requires SkillGeneration; nil keeps behavioral execution disabled.
	SkillBehavior          *harness.SkillBehaviorOptions
	SkillBehaviorEvaluator harness.SkillBehaviorEvaluator
	// SkillProposalSources explicitly grants model candidate submission to
	// these configured sources, still intersected with the run's workspace,
	// visible skill snapshot and role policy. Empty disables skill_manage.
	// Model tools never receive approval or rollback authority.
	SkillProposalSources []string
	skillEvolution       *evolution.Service
	Media                harness.MediaConfig
	mediaPolicy          func() harness.MediaConfig
	// SkillSelection is host policy. Workspace is derived from each session;
	// global skills require IncludeGlobal. Sources are never installed implicitly.
	SkillSelection harness.SkillSelection
	// MemoryUserID enables workspace-bound user memory for an explicitly known
	// host identity. Empty leaves only session/workspace memory available.
	MemoryUserID string
	// MemoryEnabled controls model access to stored facts. Nil preserves the
	// SDK default (enabled). False keeps facts available to operator management
	// while disabling prompt injection, search_memory and extraction.
	MemoryEnabled *bool
	// MemoryScope selects the local memory range. Global selects workspace
	// plus global; empty preserves the SDK's session/workspace/user ranges.
	MemoryScope harness.MemoryScope
	// MemoryIncludeGlobal adds this portable profile's global facts to the
	// selected local scope. Nil enables sharing; extraction stays local.
	MemoryIncludeGlobal *bool
	memoryGlobalID      string
	// Used by compatibility fixtures to exercise a host that issued an older
	// checkpoint. Public callers always start new runs on the current protocol.
	memoryInitialWriteProtocol string
	// MemoryMode is empty for the Go SDK's original injection-plus-tool surface.
	// Desktop middleware mode injects facts; tool mode exposes search_memory.
	MemoryMode string
	// Nil retains the SDK defaults. Injection and retrieval are independent:
	// disabling retrieval injects a bounded list of facts in middleware mode.
	MemoryInjectionEnabled *bool
	MemoryRetrievalEnabled *bool
	// MemoryExtraction enables a bounded post-turn model call that proposes
	// descriptive facts for terminal promotion. Disabled by default.
	MemoryExtraction bool
	// Nil defaults to 200 UTC daily worker dispatch permits; zero disables new
	// automatic calls. This extra cap is not a substitute for root budgeting.
	MemoryDailyAttempts *int
	// MemorySingleUser enables synchronous personal memory tools and durable
	// background extraction for the installation's one persistent profile.
	MemorySingleUser     bool
	MemoryEmbeddingURL   string
	MemoryEmbeddingModel string
	MemoryIndex          harness.MemoryIndexConfig
	// Compaction enables budgeted native ADK session summarization.
	Compaction harness.CompactionConfig
	// Retention controls optional automatic cleanup of detached sessions.
	Retention harness.RetentionPolicy
	// Observability configures optional OTLP/HTTP JSON trace export (default off).
	Observability telemetry.Config
	// Engine allows embedding a custom execution backend without importing ADK.
	// When nil, the built-in engine owns admission and durable execution.
	Engine harness.Engine
	// NewSessionEngine selects the built-in engine for future root sessions.
	// Existing runs and conversations retain their stored engine.
	NewSessionEngine string

	// secretVault is opened by Open; it is never a caller setting.
	secretVault  *secrets.Vault
	commandStore *hr.Store
}

type Client struct {
	search            *websearch.Manager
	scheduler         *automation.Scheduler
	scheduleEvents    *scheduleEventBroker
	channels          *channels.Manager
	service           *hr.Service
	engine            *hostengine.Engine
	baseCfg           Config
	store             *sqlite.Store
	mcp               *mcp.Manager
	skills            *skills.Registry
	evolution         *evolution.Service
	learning          *learning.Store
	assets            *assets.Store
	secrets           *secrets.Vault
	budgets           *budgetledger.Ledger
	background        *backgroundHost
	retention         harness.RetentionPolicy
	audit             *hr.AuditMaintenance
	lock              *flock.Flock
	owner             string
	dataDir           string
	skillSelection    harness.SkillSelection
	skillReadAllowed  bool
	mu                sync.Mutex
	manageMu          sync.Mutex
	closed            bool
	agents            map[*agent.Agent]struct{}
	operations        sync.WaitGroup
	closeDone         chan struct{}
	closeErr          error
	memoryCancel      context.CancelFunc
	memoryDone        chan struct{}
	memoryWorkerMu    sync.Mutex
	memoryExtractor   atomic.Pointer[hostengine.MemoryExtractor]
	memoryIndexCancel context.CancelFunc
	memoryIndexDone   chan struct{}
}

func Open(ctx context.Context, cfg Config) (*Client, error) {
	return open(ctx, cfg, nil)
}

// A caller supplying a generator drives its queue explicitly with RunGeneration.
func open(ctx context.Context, cfg Config, manualGenerator skillmaintenance.Generator) (client *Client, err error) {
	if cfg.MaxActiveRuns == 0 {
		cfg.MaxActiveRuns = 2
	}
	if cfg.MaxActiveRuns < 1 || cfg.MaxActiveRuns > 128 || cfg.QueueTimeout < 0 || cfg.QueueTimeout > harness.MaxExecutionTimeoutSeconds*time.Second {
		return nil, fmt.Errorf("%w: invalid run queue limits", harness.ErrInvalidInput)
	}
	cfg.PermissionAudit = cfg.PermissionAudit.Defaults()
	if err := cfg.PermissionAudit.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.PermissionMode.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if err := cfg.PermissionRules.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if err := cfg.ToolPolicy.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if cfg.Subagents != nil {
		models := map[string]bool{cfg.Model: true}
		for _, choice := range cfg.Models {
			models[choice.Value] = true
		}
		for name := range cfg.ModelRoutes {
			models[name] = true
		}
		if _, err := agentregistry.New(*cfg.Subagents, models); err != nil {
			return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
		}
		if cfg.Subagents.Enabled != nil && !*cfg.Subagents.Enabled {
			cfg.DisableSubagents = true
		}
	}
	cfg.BuiltinTools = slices.Clone(cfg.BuiltinTools)
	toolNames := map[string]bool{}
	for i, config := range cfg.BuiltinTools {
		if err := config.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
		}
		if toolNames[config.Name] {
			return nil, fmt.Errorf("%w: duplicate configured tool %s", harness.ErrInvalidInput, config.Name)
		}
		toolNames[config.Name] = true
		cfg.BuiltinTools[i].AllowedSites = slices.Clone(config.AllowedSites)
	}
	if !cfg.ToolPolicy.Allows("task") {
		cfg.DisableSubagents = true
	}
	if cfg.ToolPolicy.Allowlist != nil {
		cfg.ToolPolicy.Allowlist = append([]string{}, cfg.ToolPolicy.Allowlist...)
	}
	if cfg.ToolPolicy.Denylist != nil {
		cfg.ToolPolicy.Denylist = append([]string{}, cfg.ToolPolicy.Denylist...)
	}
	if err := hr.ValidateRetention(cfg.Retention); err != nil {
		return nil, fmt.Errorf("%w: invalid session retention policy", err)
	}
	if cfg.ContextWindow < 0 || cfg.ContextWindow > 1<<30 {
		return nil, fmt.Errorf("%w: context window must be 0..2^30", harness.ErrInvalidInput)
	}
	contextWindows := make(map[string]int, len(cfg.ContextWindows)+1)
	for modelID, size := range cfg.ContextWindows {
		if modelID == "" || size <= 0 || size > 1<<30 {
			return nil, fmt.Errorf("%w: invalid context window for model %q", harness.ErrInvalidInput, modelID)
		}
		contextWindows[modelID] = size
	}
	if cfg.ContextWindow > 0 {
		if cfg.Model == "" {
			return nil, fmt.Errorf("%w: context window requires a default model", harness.ErrInvalidInput)
		}
		contextWindows[cfg.Model] = cfg.ContextWindow
	}
	if cfg.BackgroundWorkers < 0 || cfg.BackgroundWorkers > 64 {
		return nil, fmt.Errorf("%w: background worker limit must be 0..64", harness.ErrInvalidInput)
	}
	if cfg.MemoryUserID != "" && (len(cfg.MemoryUserID) > 256 || strings.TrimSpace(cfg.MemoryUserID) != cfg.MemoryUserID || strings.ContainsRune(cfg.MemoryUserID, 0) || !utf8.ValidString(cfg.MemoryUserID)) {
		return nil, fmt.Errorf("%w: invalid memory user identity", harness.ErrInvalidInput)
	}
	if cfg.MemoryScope != "" && cfg.MemoryScope != harness.MemorySession && cfg.MemoryScope != harness.MemoryWorkspace && cfg.MemoryScope != harness.MemoryGlobal {
		return nil, fmt.Errorf("%w: memory scope must be session, workspace, or global", harness.ErrInvalidInput)
	}
	if cfg.MemoryScope == harness.MemoryGlobal && cfg.MemoryIncludeGlobal != nil && !*cfg.MemoryIncludeGlobal && (cfg.MemoryEnabled == nil || *cfg.MemoryEnabled) {
		return nil, fmt.Errorf("%w: global memory scope requires include_global=true", harness.ErrInvalidInput)
	}
	if cfg.MemorySingleUser && (cfg.MemoryScope == harness.MemorySession || cfg.MemoryIncludeGlobal != nil && !*cfg.MemoryIncludeGlobal) {
		return nil, fmt.Errorf("%w: single-user memory requires a shared profile", harness.ErrInvalidInput)
	}
	if cfg.MemoryMode != "" && cfg.MemoryMode != "middleware" && cfg.MemoryMode != "tool" {
		return nil, fmt.Errorf("%w: memory mode must be middleware or tool", harness.ErrInvalidInput)
	}
	if cfg.MemoryMode == "tool" && cfg.MemoryRetrievalEnabled != nil && !*cfg.MemoryRetrievalEnabled && (cfg.MemoryEnabled == nil || *cfg.MemoryEnabled) {
		return nil, fmt.Errorf("%w: memory tool mode requires retrieval_enabled=true", harness.ErrInvalidInput)
	}
	if err := network.Validate(cfg.Network); err != nil {
		return nil, err
	}
	cfg.Network = network.Clone(cfg.Network)
	cfg.Media.AudioModels = slices.Clone(cfg.Media.AudioModels)
	cfg.Media.VisionModels = slices.Clone(cfg.Media.VisionModels)
	cfg.Media.ImageGenerationModels = slices.Clone(cfg.Media.ImageGenerationModels)
	cfg.ModelRoutes = maps.Clone(cfg.ModelRoutes)
	cfg.ModelThinking = maps.Clone(cfg.ModelThinking)
	cfg.ModelOutputLimits = maps.Clone(cfg.ModelOutputLimits)
	for name, output := range cfg.ModelOutputLimits {
		if err := output.Validate(); err != nil {
			return nil, fmt.Errorf("model %q: %w", name, err)
		}
	}
	for name, thinking := range cfg.ModelThinking {
		provider := cfg.Provider
		if route, ok := cfg.ModelRoutes[name]; ok {
			provider = route.Provider
		}
		if err := thinking.Validate(provider, cfg.ModelReasoningEfforts[name]); err != nil {
			return nil, fmt.Errorf("model %q: %w", name, err)
		}
	}
	cfg.ModelReasoningEfforts = maps.Clone(cfg.ModelReasoningEfforts)
	for name, efforts := range cfg.ModelReasoningEfforts {
		provider := cfg.Provider
		if route, ok := cfg.ModelRoutes[name]; ok {
			provider = route.Provider
		}
		if err := harness.ValidateReasoningEfforts(provider, efforts); err != nil {
			return nil, fmt.Errorf("model %q: %w", name, err)
		}
		cfg.ModelReasoningEfforts[name] = slices.Clone(efforts)
	}
	cfg.ACPAgents = maps.Clone(cfg.ACPAgents)
	cfg.WeChat.AllowedUsers = slices.Clone(cfg.WeChat.AllowedUsers)
	for name, agent := range cfg.ACPAgents {
		agent.Args = slices.Clone(agent.Args)
		agent.Env = maps.Clone(agent.Env)
		cfg.ACPAgents[name] = agent
	}
	if cfg.DataDir == "" {
		base, e := os.UserConfigDir()
		if e != nil {
			return nil, e
		}
		cfg.DataDir = filepath.Join(base, "deerflow-go")
	}
	cfg.DataDir, err = filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(cfg.DataDir, 0700); err != nil {
		return nil, err
	}
	// Resolve aliases before locking, so symlink spellings cannot acquire two
	// independent lock paths for one database. The OS releases locks on crashes.
	cfg.DataDir, err = filepath.EvalSymlinks(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	if cfg.SearchSettingsPath == "" {
		cfg.SearchSettingsPath = filepath.Join(cfg.DataDir, "search-providers.json")
	}
	cfg.search, err = websearch.New(cfg.SearchSettingsPath, websearch.Seed(cfg.Search, cfg.BuiltinTools, ""), cfg.Network)
	if err != nil {
		return nil, err
	}
	if len(cfg.ACPAgents) > 0 {
		if _, err = acpclient.Tool(cfg.DataDir, harness.Session{ID: "configuration"}, cfg.ACPAgents); err != nil {
			return nil, err
		}
	}
	lock := flock.New(filepath.Join(cfg.DataDir, "runtime.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("data directory already has a running harness: %s", cfg.DataDir)
	}
	defer func() {
		if err != nil {
			_ = lock.Close()
		}
	}()
	if cfg.RuntimeProfile != "" {
		if _, err = runtimepaths.ResolvePortable(cfg.RuntimeProfile, cfg.DataDir); err != nil {
			return nil, err
		}
	}
	if cfg.Engine == nil {
		if cfg.NewSessionEngine != "" && cfg.NewSessionEngine != EngineADK {
			return nil, fmt.Errorf("%w: only adk is supported for built-in sessions", harness.ErrInvalidInput)
		}
		if err = hr.CheckADKUpgrade(ctx, runtimepaths.Database(cfg.DataDir)); err != nil {
			return nil, err
		}
	}
	store, err := sqlite.Open(runtimepaths.Database(cfg.DataDir))
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = store.Close()
		}
	}()
	if err = runtimepaths.BindCreated(cfg.RuntimeProfile, cfg.DataDir); err != nil {
		return nil, err
	}
	business, err := hr.NewStore(ctx, store.DB())
	if err != nil {
		return nil, err
	}
	if cfg.Engine == nil {
		if err = hr.ActivateADKOnly(ctx, store.DB()); err != nil {
			return nil, err
		}
	}
	business.CheckAutomationTx = checkAutomationTx
	vault, err := secrets.Open(ctx, store.DB(), runtimepaths.SecretVault(cfg.DataDir))
	if err != nil {
		return nil, fmt.Errorf("open secret vault: %w", err)
	}
	defer func() {
		if err != nil {
			_ = vault.Close()
		}
	}()
	cfg.secretVault = vault
	cfg.commandStore = business
	cfg.search.UseSecrets(searchSecrets(vault))
	cfg.search.UseSecretCheck(searchSecretExists(vault))
	if cfg.SkillLearning == nil && cfg.SkillExperienceExtractor != nil {
		return nil, fmt.Errorf("%w: extractor requires skill learning opt-in", harness.ErrInvalidInput)
	}
	if cfg.SkillExperienceConsolidator != nil && (cfg.SkillLearning == nil || cfg.SkillLearning.Consolidation == nil) {
		return nil, fmt.Errorf("%w: consolidator requires explicit learning consolidation opt-in", harness.ErrInvalidInput)
	}
	if cfg.SkillExperienceMatcher != nil && (cfg.SkillLearning == nil || cfg.SkillLearning.Matching == nil) {
		return nil, fmt.Errorf("%w: matcher requires explicit learning matching opt-in", harness.ErrInvalidInput)
	}
	if cfg.SkillLearning != nil {
		copy := *cfg.SkillLearning
		if copy.Consolidation != nil {
			model := *copy.Consolidation
			copy.Consolidation = &model
		}
		if copy.Matching != nil {
			model := *copy.Matching
			copy.Matching = &model
		}
		cfg.SkillLearning = &copy
		if cfg.SkillGeneration != nil && cfg.SkillGeneration.Policy != copy.Policy {
			return nil, fmt.Errorf("%w: learning and generation must share one maintenance scheduling policy", harness.ErrInvalidInput)
		}
	}
	learningStore, err := learning.New(skillmaintenance.WithMigrationID(ctx, cfg.EvolutionMigrationID), store.DB(), cfg.SkillLearning)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = learningStore.Close()
		}
	}()
	business.Learning = learningStore
	if err = learningStore.ConfigureRootEvidence(business.LearningRootObservationsTx); err != nil {
		return nil, err
	}
	if err = acpclient.CleanupOrphans(ctx, cfg.DataDir, store.DB()); err != nil {
		return nil, fmt.Errorf("cleanup external ACP session orphans: %w", err)
	}
	limits := harness.DefaultBudgetLimits()
	if cfg.Budget != nil {
		limits = *cfg.Budget
	}
	memoryStore, err := memory.New(ctx, store.DB())
	if err != nil {
		return nil, err
	}
	var background *backgroundHost
	ledger, err := budgetledger.New(store.DB(), budgetledger.Config{UsageOwnerTx: hostengine.BudgetUsageOwnerTx, CheckEffectTx: func(ctx context.Context, tx *sql.Tx, scope budgetledger.Scope) error {
		if err := hostengine.CheckTaskTreeEffectTx(ctx, tx, scope.RootBudgetID); err != nil {
			return err
		}
		var kind string
		if err := tx.QueryRowContext(ctx, "SELECT kind FROM budget_members WHERE id=?", scope.MemberID).Scan(&kind); err != nil {
			return err
		}
		if kind == "memory_job" {
			return memoryStore.CheckJobBudgetEffectTx(ctx, tx, scope)
		}
		if kind == "task" || kind == "background_continuation" {
			if background == nil {
				return harness.ErrBackgroundUnavailable
			}
			return background.CheckEffectTx(ctx, tx, scope)
		}
		if cfg.Engine == nil {
			return business.CheckExecutionEffectTx(ctx, tx, scope)
		}
		return nil
	}, CheckHeartbeatTx: func(ctx context.Context, tx *sql.Tx, scope budgetledger.Scope) error {
		var kind string
		if err := tx.QueryRowContext(ctx, "SELECT kind FROM budget_members WHERE id=?", scope.MemberID).Scan(&kind); err != nil {
			return err
		}
		if kind == "memory_job" {
			return memoryStore.CheckJobBudgetHeartbeatTx(ctx, tx, scope)
		}
		return nil
	}})
	if err != nil {
		return nil, err
	}
	memoryStore.SetJobLedger(ledger)
	if err = memoryStore.RecoverJobs(ctx); err != nil {
		return nil, err
	}
	business.BudgetLedger, business.BudgetLimits = ledger, limits
	if err = business.ReconcileInterrupted(ctx); err != nil {
		return nil, err
	}
	manager, err := mcp.New(cfg.MCP)
	if err != nil {
		return nil, err
	}
	manager.SetDesktopProfile(cfg.RuntimeProfile)
	defer func() {
		if err != nil {
			_ = manager.Close()
		}
	}()
	if err = manager.SetCatalogDB(ctx, store.DB()); err != nil {
		return nil, err
	}
	if err = manager.ConfigureHostRecipes(cfg.HostMCPRecipes); err != nil {
		return nil, err
	}
	registry, err := skills.NewRegistry(ctx, cfg.Skills, store.DB())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = registry.Close()
		}
	}()
	if err = registry.RecoverEdits(ctx); err != nil {
		return nil, fmt.Errorf("recover installed skill edits: %w", err)
	}
	if err = registry.RecoverPublications(ctx); err != nil {
		return nil, fmt.Errorf("recover file publications: %w", err)
	}
	for _, install := range cfg.Skills.Install {
		if err = registry.InstallConfigured(ctx, install.SourceID, install.Directory, install.Enabled); err != nil {
			return nil, fmt.Errorf("install configured skill %s/%s: %w", install.SourceID, install.Directory, err)
		}
	}
	if err = registry.ObserveImports(ctx); err != nil {
		return nil, fmt.Errorf("observe managed skill imports: %w", err)
	}
	if err = registry.RefreshAllSources(ctx); err != nil {
		return nil, fmt.Errorf("refresh authoritative skill sources: %w", err)
	}
	if err = registry.ReconcileExports(ctx, false); err != nil {
		return nil, fmt.Errorf("restore managed skill exports: %w", err)
	}
	cfg.SkillProposalSources = slices.Clone(cfg.SkillProposalSources)
	if err = validateSkillProposalSources(cfg, registry); err != nil {
		return nil, err
	}
	skillEvolution, err := evolution.New(ctx, registry, cfg.SkillValidator)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = skillEvolution.Close()
		}
	}()
	if cfg.SkillGeneration != nil {
		generator := manualGenerator
		if generator == nil {
			generator, err = hostengine.NewSkillCandidateGenerator(ctx, cfg.SkillGeneration.Model)
			if err != nil {
				return nil, err
			}
		}
		if err = skillEvolution.ConfigureGeneration(ctx, generator, cfg.SkillGeneration.Policy, cfg.SkillGeneration.Sources, cfg.SkillGeneration.AllowBuiltinOverlays); err != nil {
			return nil, err
		}
	}
	if cfg.SkillLearning != nil {
		extractor := cfg.SkillExperienceExtractor
		if extractor == nil {
			extractor, err = hostengine.NewSkillExperienceExtractor(ctx, cfg.SkillLearning.Model)
			if err != nil {
				return nil, err
			}
		}
		queue := skillEvolution.MaintenanceQueue()
		if err = learningStore.Configure(ctx, extractor, queue); err != nil {
			return nil, err
		}
		if cfg.SkillLearning.Consolidation != nil {
			consolidator := cfg.SkillExperienceConsolidator
			if consolidator == nil {
				consolidator, err = hostengine.NewSkillExperienceConsolidator(ctx, *cfg.SkillLearning.Consolidation)
				if err != nil {
					return nil, err
				}
			}
			if err = learningStore.ConfigureConsolidation(consolidator); err != nil {
				return nil, err
			}
		}
		if cfg.SkillLearning.Matching != nil {
			selection := cfg.SkillSelection
			if !cfg.ToolPolicy.Allows("skill") && !cfg.ToolPolicy.Allows("read_skill_file") {
				selection.Names = []string{}
			}
			access, buildErr := registry.NewMatchAccess(selection)
			if buildErr != nil {
				return nil, buildErr
			}
			matcher := cfg.SkillExperienceMatcher
			if matcher == nil {
				matcher, err = hostengine.NewSkillExperienceMatcher(ctx, *cfg.SkillLearning.Matching)
				if err != nil {
					return nil, err
				}
			}
			if err = learningStore.ConfigureMatching(matcher, access); err != nil {
				return nil, err
			}
		}
		if queue != nil {
			err = skillEvolution.RegisterMaintenanceProducer(skillmaintenance.ExperienceExtract, learningStore.ExtractionHooks(), learningStore.Handle)
			if err != nil {
				return nil, err
			}
			if cfg.SkillLearning.Consolidation != nil {
				if err = skillEvolution.RegisterMaintenanceProducer(skillmaintenance.ExperienceConsolidate, learningStore.ConsolidationHooks(), learningStore.HandleConsolidation); err != nil {
					return nil, err
				}
			}
			if cfg.SkillLearning.Matching != nil {
				if err = skillEvolution.RegisterMaintenanceProducer(skillmaintenance.SkillMatch, learningStore.MatchingHooks(), learningStore.HandleMatch); err != nil {
					return nil, err
				}
			}
		}
	}
	if (cfg.SkillBehavior == nil) != (cfg.SkillBehaviorEvaluator == nil) {
		return nil, fmt.Errorf("%w: skill behavior requires both options and evaluator", harness.ErrInvalidInput)
	}
	if cfg.SkillBehavior != nil {
		if err = skillEvolution.ConfigureBehavior(cfg.SkillBehaviorEvaluator, *cfg.SkillBehavior); err != nil {
			return nil, err
		}
	}
	if cfg.SkillGeneration != nil && cfg.SkillLearning != nil && cfg.SkillLearning.Matching != nil {
		if err = skillEvolution.ConfigureExperienceDiscoverySource(learningStore); err != nil {
			return nil, err
		}
	}
	if cfg.SkillDiscovery != nil {
		if err = skillEvolution.ConfigureDiscovery(*cfg.SkillDiscovery); err != nil {
			return nil, err
		}
	}
	if cfg.SkillAutoPatch != nil {
		if err = skillEvolution.ConfigureAutoPatch(*cfg.SkillAutoPatch); err != nil {
			return nil, err
		}
	}
	if cfg.SkillGeneration != nil && cfg.SkillGeneration.PublishAfterSecurityReview {
		if err = skillEvolution.ConfigureSecurityPublication(ctx); err != nil {
			return nil, err
		}
	}
	if err = skillEvolution.RecoverApprovals(ctx); err != nil {
		return nil, fmt.Errorf("recover approved skill publications: %w", err)
	}
	cfg.skillEvolution = skillEvolution
	if cfg.SkillGeneration == nil || !cfg.SkillGeneration.PublishAfterSecurityReview {
		business.CaptureSkillOracle = skillEvolution.CaptureTaskOracleTx
	}
	assetStore, err := assets.NewStoreWithArtifactLimit(ctx, filepath.Join(cfg.DataDir, "assets"), store.DB(), cfg.MaxArtifactBytes)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = assetStore.Close()
		}
	}()
	if cfg.MemoryDailyAttempts != nil {
		if err = memoryStore.SetDailyAttempts(*cfg.MemoryDailyAttempts); err != nil {
			return nil, err
		}
	}
	cfg.memoryGlobalID, err = memoryStore.ProfileID(ctx)
	if err != nil {
		return nil, err
	}
	business.CaptureMemoryInput = memoryInputCapture(memoryStore, cfg)
	if err = memoryStore.SetIndexConfig(cfg.MemoryIndex); err != nil {
		return nil, err
	}
	if cfg.MemoryEmbeddingURL != "" && (cfg.MemoryEnabled == nil || *cfg.MemoryEnabled) {
		embedder, embedErr := memory.NewHTTPEmbedder(cfg.MemoryEmbeddingURL, cfg.MemoryEmbeddingModel, cfg.Network)
		if embedErr != nil {
			return nil, embedErr
		}
		memoryStore.SetEmbedder(embedder)
	}
	var liveService *hr.Service
	engine := cfg.Engine
	var nativeEngine *hostengine.Engine
	if engine != nil && cfg.NewSessionEngine != "" {
		return nil, fmt.Errorf("%w: a custom Engine cannot select a built-in session engine", harness.ErrInvalidInput)
	}
	if engine == nil {
		if cfg.NewSessionEngine == "" {
			cfg.NewSessionEngine = EngineADK
		}
		modelMemory := memoryStore
		if cfg.MemoryEnabled != nil && !*cfg.MemoryEnabled {
			modelMemory = nil
			cfg.MemoryExtraction = false
		}
		extCfg := cfg
		extCfg.mediaPolicy = func() harness.MediaConfig {
			if liveService != nil {
				return liveService.CurrentMedia()
			}
			return cfg.Media
		}
		baseExtensions := extensionFactory(extCfg, manager, registry, assetStore, modelMemory)
		extensions := func(ctx context.Context, req harness.RunRequest, pinned json.RawMessage) (hostengine.RunExtensions, error) {
			out, err := baseExtensions(ctx, req, pinned)
			if err != nil {
				return out, err
			}
			// Team sessions have no personal foreground agent. Keep the
			// scheduling, credential and background-agent instructions out
			// of the prompt as well as removing the tools themselves.
			if req.Session.Team != nil {
				return out, nil
			}
			tools, err := background.ToolsForRun(ctx, req, out.State)
			out.Tools = append(out.Tools, tools...)
			if err != nil {
				return out, err
			}
			if req.Session.AutomationScope == "" && req.Session.Mode != "plan" && !req.Session.IsReadOnly() && hasToolNamed(ctx, tools, "background_agent") {
				if isBotMain, homeErr := business.IsPersonalHomeMain(ctx, req.Session.ID); homeErr == nil && isBotMain {
					out.ForegroundInstructionAppend += "\nPersonal assistant foreground behavior: Answer quick or dependent questions directly. When the user asks to delegate independent or long-running work in the background while keeping the chat responsive, call background_agent with a short description and self-contained instruction (plus handoff goal, constraints and acceptanceCriteria when helpful), report the returned task ID, and end this turn immediately without task_wait or polling. Call task_wait only when the user wants this turn to wait for the result before answering. For follow-up questions about an earlier background task in this chat, call task_status first; if the user wants to adjust a currently running native task with a known taskId, call task_send; if the user wants to continue executing in a completed task's context, pass its returned childSessionId (native) or followupTaskId (external) to background_agent. When receiving a background completion notification for a brief summary, reply in 1-3 concise sentences summarizing the outcome and artifacts without dispatching new background tasks. When recalling earlier compacted conversation details, verify with history_search/history_read instead of guessing, and keep active long-running work notes in task_note.\n"
					if recentSchedules := client.recentBotSchedulePrompt(ctx); recentSchedules != "" {
						out.ForegroundInstructionAppend += recentSchedules
					}
				}
			}
			schedules, instruction, err := client.scheduleTools(ctx, req)
			if err != nil {
				return out, err
			}
			out.Tools = append(out.Tools, schedules...)
			out.InstructionAppend += instruction
			vaultTools, vaultInstruction, err := secretTools(cfg.secretVault, req, secretSources{config: cfg.ConfigPath, search: cfg.search})
			if err != nil {
				return out, err
			}
			out.Tools = append(out.Tools, vaultTools...)
			out.ForegroundInstructionAppend += vaultInstruction
			state := append(json.RawMessage(nil), out.State...)
			out.RoleToolFactory = func(ctx context.Context) ([]hosttool.Tool, error) {
				return background.RoleToolsForRun(ctx, req, state)
			}
			return out, err
		}
		delegations, admissionErr := agentregistry.NewController(store.DB())
		if admissionErr != nil {
			return nil, admissionErr
		}
		nativeEngine, err = hostengine.New(ctx, hostengine.Config{ProviderOwnsKey: cfg.ProviderOwnsKey, API: cfg.API, Network: cfg.Network, Delegations: delegations, Provider: cfg.Provider, APIKey: cfg.APIKey, BaseURL: cfg.BaseURL, Model: cfg.Model, OutputTokenParameter: cfg.OutputTokenParameter, ModelRoutes: cfg.ModelRoutes, AuxiliaryModel: cfg.AuxiliaryModel, ModelReasoningEfforts: cfg.ModelReasoningEfforts, ModelThinking: cfg.ModelThinking, ModelOutputLimits: cfg.ModelOutputLimits, Models: cfg.Models, Instruction: cfg.Instruction, MaxIterations: cfg.MaxIterations, Budget: limits, BudgetLedger: ledger, DisableSubAgent: cfg.DisableSubagents, Subagents: cfg.Subagents, ToolPolicy: cfg.ToolPolicy, PermissionMode: cfg.PermissionMode, PermissionRules: cfg.PermissionRules, Media: cfg.Media, WindowStore: business, GoalStore: business, GoalAutoContinue: cfg.GoalAutoContinue, Compaction: cfg.Compaction, ContextWindows: contextWindows})
		if err != nil {
			return nil, err
		}
		engine, err = builtins(ctx, cfg, nativeEngine, business, store, ledger, assetStore, extensions)
		if err != nil {
			return nil, err
		}
	}
	service, err := hr.NewServiceWithRunQueue(business, engine, cfg.Model, hr.RunQueueConfig{MaxActiveRuns: cfg.MaxActiveRuns, QueueTimeout: cfg.QueueTimeout})
	if err != nil {
		return nil, err
	}
	liveService = service
	service.StorageDomain = cfg.StorageDomain
	service.TeamTools = teamTools(cfg)
	service.TeamWebStatus = func() map[string]string { return teamWebStatus(cfg) }
	service.PermissionMode = cfg.PermissionMode
	service.PermissionRules = slices.Clone(cfg.PermissionRules)
	if cfg.Engine == nil {
		reviewer, err := provider.NewPermissionReviewer(ctx, permissionReviewRoute(cfg), permissionReviewThinking(cfg))
		if err != nil {
			return nil, err
		}
		service.Reviews = hr.NewPermissionReviews(business, reviewer)
	}
	service.CredentialVault = cfg.secretVault
	if len(cfg.ACPAgents) > 0 {
		service.ExternalPromptPending = func(ctx context.Context, owner, sessionID, agent string) (harness.ExternalPromptState, error) {
			return pendingExternalPrompt(ctx, service, cfg.DataDir, cfg.ACPAgents, owner, sessionID, agent)
		}
		service.ExternalPromptAcknowledge = func(ctx context.Context, owner, sessionID, agent, promptID string) error {
			return acknowledgeExternalPrompt(ctx, service, cfg.DataDir, cfg.ACPAgents, owner, sessionID, agent, promptID)
		}
	}
	// A disabled external agent can still own history, deliveries and clean
	// worktrees from earlier runs. Purge them with the owning session.
	service.SessionCleanup = func(id string) error { return acpclient.CleanupSession(cfg.DataDir, id) }
	service.Memory, service.MemoryUserID = memoryStore, cfg.MemoryUserID
	service.MemoryAsync = cfg.MemorySingleUser
	service.MemoryGlobalID = cfg.memoryGlobalID
	service.DailyProactiveLimits = budgetledger.DailyLimits{MaxTokens: cfg.DailyProactiveTokens, MaxModelCalls: cfg.DailyProactiveCalls}
	service.Resources = manager
	service.CheckExecutionResources = executionResourceChecker(manager)
	service.Media, service.Assets = cfg.Media, assetStore
	service.Settings = hr.ConfigSettings{Models: append([]harness.ConfigValue(nil), cfg.Models...), ModelReasoningEfforts: cfg.ModelReasoningEfforts, ModelThinking: cfg.ModelThinking, EnableSubagents: !cfg.DisableSubagents, DefaultSubagents: !cfg.DisableSubagents}
	if native := nativeEngine; native != nil {
		service.BusyClassifier = func(classifyCtx context.Context, in hr.BusyClassifyInput) (hr.BusyClassifyResult, error) {
			sysPrompt, userPrompt := hr.BuildBusyClassifyPrompt(in)
			text, usage, called, err := native.AuxiliaryTextGenerate(classifyCtx, in.SessionModel, "classification", sysPrompt, userPrompt, 256)
			res := hr.BusyClassifyResult{Usage: usage, Called: called}
			if err != nil || !called {
				return res, err
			}
			decision, reply, ok := hr.ParseBusyClassification(text)
			if !ok {
				return res, nil
			}
			res.Decision, res.Reply = decision, reply
			return res, nil
		}
		background, err = newBackgroundHost(ctx, cfg, store, service, native, ledger, assetStore, manager, cfg.BackgroundWorkers)
		if err != nil {
			return nil, err
		}
		background.router, _ = engine.(*builtinRouter)
		service.Background = background
		if err = background.restoreHostResources(ctx); err != nil {
			return nil, err
		}
	}
	if cfg.EvolutionMigrationPath != "" {
		if err = configschema.CompleteEvolutionFile(ctx, cfg.EvolutionMigrationPath, store.DB()); err != nil {
			return nil, err
		}
	}
	if background != nil {
		if err = store.Status.Enable(ctx); err != nil {
			return nil, err
		}
		service.Status = store.Status
		if err = background.service.StartWorkers(context.Background()); err != nil {
			return nil, err
		}
	}
	if err = registry.StartExportWorker(); err != nil {
		return nil, err
	}
	if err = skillEvolution.StartCollector(); err != nil {
		return nil, err
	}
	if manualGenerator == nil {
		if err = skillEvolution.StartGeneration(); err != nil {
			return nil, err
		}
	}
	if err = skillEvolution.StartDiscovery(); err != nil {
		return nil, err
	}
	if err = skillEvolution.StartAutoPatch(); err != nil {
		return nil, err
	}
	if err = learningStore.Start(); err != nil {
		return nil, err
	}
	client = &Client{search: cfg.search, service: service, engine: nativeEngine, baseCfg: cfg, store: store, mcp: manager, skills: registry, evolution: skillEvolution, learning: learningStore, assets: assetStore, secrets: vault, budgets: ledger, background: background, retention: cfg.Retention, lock: lock, owner: hr.NewID(), agents: make(map[*agent.Agent]struct{}), closeDone: make(chan struct{})}
	client.dataDir, client.skillSelection = cfg.DataDir, cfg.SkillSelection
	if cfg.SkillSelection.Names != nil {
		client.skillSelection.Names = append([]string{}, cfg.SkillSelection.Names...)
	}
	client.skillReadAllowed = cfg.ToolPolicy.Allows("skill") || cfg.ToolPolicy.Allows("read_skill_file")
	if err = client.startAutomation(ctx, cfg); err != nil {
		return nil, err
	}
	if background != nil {
		background.onBotAlert = func(kind, sessionID, targetID string, version int64, summary string) {
			alertCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = client.NotifyBotChannelAlert(alertCtx, kind, sessionID, targetID, version, summary)
		}
	}
	if cfg.MemorySingleUser && cfg.MemoryExtraction && (cfg.MemoryEnabled == nil || *cfg.MemoryEnabled) && cfg.Engine == nil {
		if err = client.startMemoryWorker(ctx, cfg); err != nil {
			_ = client.Close()
			return nil, err
		}
	}
	if cfg.MemoryEmbeddingURL != "" && (cfg.MemoryEnabled == nil || *cfg.MemoryEnabled) {
		client.startMemoryIndexWorker()
	}
	client.audit = business.StartAuditMaintenance(cfg.PermissionAudit)
	return client, nil
}

// DataDirectory identifies the canonical state directory owned by this client.
func (c *Client) DataDirectory() string { return c.dataDir }

// Expose availability only. Probing a node must not contact a provider,
// reveal its credentials or enqueue a provider configuration request.
// Only advertise adapters enabled by this node. Workspace primitives are
// always constructed by ConfiguredWorkspaceFactory.
func teamTools(cfg Config) []string {
	names := []string{"read_file", "list_directory", "search_files", "write_file", "edit_file", "skill", "read_skill_file", "skill_inspect", "write_todos", "task_note"}
	if cfg.ToolPolicy.Allows("present_files") && cfg.ToolPolicy.Allows("read_file") {
		names = append(names, "present_files")
	}
	for _, t := range cfg.BuiltinTools {
		switch t.Name {
		case "ls", "grep", "glob", "str_replace", "image_search":
		case "bash":
			if !cfg.Sandbox.Enabled || !cfg.Sandbox.AllowShell {
				continue
			}
		case "host_opencli":
			if !cfg.HostToolsAllowed {
				continue
			}
		default:
			continue
		}
		names = append(names, t.Name)
	}
	if cfg.Sandbox.Enabled {
		names = append(names, "execute", "skill_run")
	}
	return names
}

func teamWebStatus(cfg Config) map[string]string {
	out := map[string]string{"web_search": "disabled", "web_fetch": "disabled"}
	if cfg.search == nil {
		return out
	}
	status, err := cfg.search.Status()
	for _, tool := range cfg.BuiltinTools {
		name := tool.Name
		if _, ok := out[name]; !ok || !cfg.ToolPolicy.Allows(name) {
			continue
		}
		if err != nil {
			out[name] = "configuration_unavailable"
			continue
		}
		provider := status.DefaultProvider
		if name == "web_fetch" {
			if status.FetchProvider == "local" {
				out[name] = "ready"
				continue
			}
			provider = status.FetchProvider
		}
		out[name] = "provider_not_configured"
		for _, p := range status.Providers {
			if p.Name == provider && p.Configured {
				out[name] = "ready"
				break
			}
		}
	}
	return out
}

// TeamRoleRevisions publishes only the node's effective role identifiers.
func (c *Client) TeamRoleRevisions() map[string]string {
	result := map[string]string{}
	if c.engine != nil {
		for _, r := range c.engine.SessionRoles(true) {
			result[r.Value] = r.Revision
		}
	}
	return result
}

func (c *Client) TeamNodeID() string { return c.service.TeamNodeID() }

func (c *Client) TeamCatalogRevision() string {
	return hr.RoleCatalogRevision(c.TeamRoleRevisions())
}

func permissionReviewChoiceName(cfg Config) string {
	name := cfg.PermissionReviewChoice
	if name == "" {
		name = cfg.PermissionReviewModel
	}
	if name == "" {
		name = cfg.Model
	}
	return name
}

func permissionReviewThinking(cfg Config) harness.ThinkingConfig {
	return cfg.ModelThinking[permissionReviewChoiceName(cfg)]
}

func permissionReviewRoute(cfg Config) harness.ModelRoute {
	name := permissionReviewChoiceName(cfg)
	if route, ok := cfg.ModelRoutes[name]; ok {
		return route
	}
	if name != cfg.Model && !slices.ContainsFunc(cfg.Models, func(choice harness.ConfigValue) bool { return choice.Value == name }) {
		// Never send a misspelled route to the primary provider.
		return harness.ModelRoute{}
	}
	return harness.ModelRoute{ProviderOwnsKey: cfg.ProviderOwnsKey, Provider: cfg.Provider, API: cfg.API, Model: name, BaseURL: cfg.BaseURL, APIKey: cfg.APIKey, OutputTokenParameter: cfg.OutputTokenParameter, Network: cfg.Network}
}

// ReloadModels validates and atomically applies updated model catalog settings
// without draining or interrupting active runs.
func (c *Client) ReloadModels(ctx context.Context, next Config) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	c.manageMu.Lock()
	defer c.manageMu.Unlock()

	next.PermissionAudit = next.PermissionAudit.Defaults()
	if err := next.PermissionAudit.Validate(); err != nil {
		return err
	}
	if next.ContextWindow < 0 || next.ContextWindow > 1<<30 {
		return fmt.Errorf("%w: context window must be 0..2^30", harness.ErrInvalidInput)
	}
	contextWindows := make(map[string]int, len(next.ContextWindows)+1)
	for modelID, size := range next.ContextWindows {
		if modelID == "" || size <= 0 || size > 1<<30 {
			return fmt.Errorf("%w: invalid context window for model %q", harness.ErrInvalidInput, modelID)
		}
		contextWindows[modelID] = size
	}
	if next.ContextWindow > 0 {
		if next.Model == "" {
			return fmt.Errorf("%w: context window requires a default model", harness.ErrInvalidInput)
		}
		contextWindows[next.Model] = next.ContextWindow
	}
	disableSubagents := c.baseCfg.DisableSubagents
	if next.Subagents != nil && next.Subagents.Enabled != nil && !*next.Subagents.Enabled {
		disableSubagents = true
	}
	media := harness.MediaConfig{
		AudioModels:           slices.Clone(next.Media.AudioModels),
		VisionModels:          slices.Clone(next.Media.VisionModels),
		ImageGenerationModels: slices.Clone(next.Media.ImageGenerationModels),
	}
	routes := maps.Clone(next.ModelRoutes)
	thinking := maps.Clone(next.ModelThinking)
	efforts := make(map[string][]string, len(next.ModelReasoningEfforts))
	for name, items := range next.ModelReasoningEfforts {
		efforts[name] = slices.Clone(items)
	}
	outputLimits := maps.Clone(next.ModelOutputLimits)
	models := slices.Clone(next.Models)

	for name, output := range outputLimits {
		if err := output.Validate(); err != nil {
			return fmt.Errorf("model %q: %w", name, err)
		}
	}
	for name, tcfg := range thinking {
		provider := next.Provider
		if route, ok := routes[name]; ok {
			provider = route.Provider
		}
		if err := tcfg.Validate(provider, efforts[name]); err != nil {
			return fmt.Errorf("model %q: %w", name, err)
		}
	}
	for name, items := range efforts {
		provider := next.Provider
		if route, ok := routes[name]; ok {
			provider = route.Provider
		}
		if err := harness.ValidateReasoningEfforts(provider, items); err != nil {
			return fmt.Errorf("model %q: %w", name, err)
		}
	}
	if next.Subagents != nil {
		validModels := map[string]bool{next.Model: true}
		for _, choice := range models {
			validModels[choice.Value] = true
		}
		for name := range routes {
			validModels[name] = true
		}
		if _, err := agentregistry.New(*next.Subagents, validModels); err != nil {
			return fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
		}
	}

	next.Network = c.baseCfg.Network
	var nextExtract *hostengine.MemoryExtractor
	if c.memoryExtractor.Load() != nil {
		// Validate the new worker before changing any active model references.
		nextExtract, err = memoryExtractorFor(ctx, next)
		if err != nil {
			return err
		}
	}
	if c.engine != nil {
		reviewer, err := provider.NewPermissionReviewer(ctx, permissionReviewRoute(next), permissionReviewThinking(next))
		if err != nil {
			return err
		}
		hostCfg := hostengine.Config{
			ProviderOwnsKey:       next.ProviderOwnsKey,
			API:                   next.API,
			Network:               c.baseCfg.Network,
			Provider:              next.Provider,
			APIKey:                next.APIKey,
			BaseURL:               next.BaseURL,
			Model:                 next.Model,
			OutputTokenParameter:  next.OutputTokenParameter,
			ModelRoutes:           routes,
			AuxiliaryModel:        next.AuxiliaryModel,
			ModelReasoningEfforts: efforts,
			ModelThinking:         thinking,
			ModelOutputLimits:     outputLimits,
			Models:                models,
			DisableSubAgent:       disableSubagents,
			Subagents:             next.Subagents,
			Media:                 media,
			ContextWindows:        contextWindows,
		}
		c.service.CatalogMu.Lock()
		defer c.service.CatalogMu.Unlock()
		if err := c.engine.ReloadModels(ctx, hostCfg); err != nil {
			return err
		}
		c.service.Reviews.Reload(reviewer)
	}

	c.baseCfg.ProviderOwnsKey = next.ProviderOwnsKey
	c.baseCfg.API = next.API
	c.baseCfg.Provider = next.Provider
	c.baseCfg.APIKey = next.APIKey
	c.baseCfg.BaseURL = next.BaseURL
	c.baseCfg.Model = next.Model
	c.baseCfg.PermissionAudit = next.PermissionAudit
	c.audit.Update(next.PermissionAudit)
	c.baseCfg.PermissionReviewModel = next.PermissionReviewModel
	c.baseCfg.PermissionReviewChoice = next.PermissionReviewChoice
	c.baseCfg.OutputTokenParameter = next.OutputTokenParameter
	c.baseCfg.ModelRoutes = routes
	c.baseCfg.AuxiliaryModel = next.AuxiliaryModel
	c.baseCfg.ModelReasoningEfforts = efforts
	c.baseCfg.ModelThinking = thinking
	c.baseCfg.ModelOutputLimits = outputLimits
	c.baseCfg.Models = models
	c.baseCfg.Media = media
	c.baseCfg.ContextWindows = contextWindows
	c.baseCfg.ContextWindow = next.ContextWindow
	c.baseCfg.Subagents = next.Subagents
	c.baseCfg.DisableSubagents = disableSubagents
	if nextExtract != nil {
		c.memoryExtractor.Store(nextExtract)
	}

	if c.background != nil {
		if err := c.background.reloadModels(c.baseCfg); err != nil {
			return err
		}
	}

	c.service.ReloadModels(hr.ModelRuntimeState{
		DefaultModel:          next.Model,
		Models:                models,
		ModelReasoningEfforts: efforts,
		ModelThinking:         thinking,
		Media:                 media,
	})
	return nil
}

func (c *Client) operation() (func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, fmt.Errorf("harness is closed")
	}
	c.operations.Add(1)
	return c.operations.Done, nil
}
func (c *Client) NewSession(ctx context.Context, cwd string, servers ...harness.MCPServer) (harness.Session, error) {
	done, err := c.operation()
	if err != nil {
		return harness.Session{}, err
	}
	defer done()
	return c.service.NewSession(ctx, c.owner, cwd, servers...)
}
func (c *Client) LoadSession(ctx context.Context, id, cwd string, replay bool, emit harness.EventHandler, servers ...harness.MCPServer) (harness.Session, error) {
	done, err := c.operation()
	if err != nil {
		return harness.Session{}, err
	}
	defer done()
	return c.service.Load(ctx, c.owner, id, cwd, replay, emit, servers...)
}

func (c *Client) SetConfigOption(ctx context.Context, id, key, value string) ([]harness.ConfigOption, error) {
	done, err := c.operation()
	if err != nil {
		return nil, err
	}
	defer done()
	return c.service.SetConfigOption(ctx, c.owner, id, key, value)
}

func (c *Client) ConfigOptions(ctx context.Context, id string) ([]harness.ConfigOption, error) {
	done, err := c.operation()
	if err != nil {
		return nil, err
	}
	defer done()
	ctx, release, err := c.service.Coordinator.Begin(ctx, id, c.owner)
	if err != nil {
		return nil, err
	}
	defer release()
	x, err := c.service.Store.Session(ctx, id)
	if err != nil {
		return nil, err
	}
	return c.service.ConfigOptions(x), nil
}

func (c *Client) ListToolReceipts(ctx context.Context, id string) ([]harness.ToolReceipt, error) {
	done, err := c.operation()
	if err != nil {
		return nil, err
	}
	defer done()
	return c.service.ListToolReceipts(ctx, c.owner, id)
}

// ReconcileToolReceipt records the operator's observed outcome. It never
// invokes the tool. An uncertain effect must be reviewed before another run.
func (c *Client) ReconcileToolReceipt(ctx context.Context, id string, review harness.ToolReconciliation) (harness.ToolReceipt, error) {
	done, err := c.operation()
	if err != nil {
		return harness.ToolReceipt{}, err
	}
	defer done()
	return c.service.ReconcileToolReceipt(ctx, c.owner, id, review)
}

func (c *Client) SetMode(ctx context.Context, id, mode string) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	return c.service.SetMode(ctx, c.owner, id, mode)
}
func (c *Client) Run(ctx context.Context, id string, input []harness.Content, emit harness.EventHandler, approve harness.PermissionHandler) (harness.RunResult, error) {
	done, err := c.operation()
	if err != nil {
		return harness.RunResult{}, err
	}
	defer done()
	return c.service.Run(ctx, c.owner, id, input, emit, approve)
}
func (c *Client) Cancel(id string) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.service.Cancel(ctx, c.owner, id)
}

// ServeSessionUpdates resumes ready durable waits and processes terminal task
// notifications whose saved automatic-continuation policy allows new runs.
// It runs until ctx ends, the session closes, or this client closes. Run it in
// a caller-owned goroutine. Handlers must honor cancellation and must not
// synchronously close the client/session from inside a callback.
func (c *Client) ServeSessionUpdates(ctx context.Context, id string, handlers harness.SessionUpdates) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	return c.service.ServeSessionUpdates(ctx, c.owner, id, handlers)
}
func (c *Client) CloseSession(ctx context.Context, id string) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	return c.service.CloseSession(ctx, c.owner, id)
}

// ServeACP owns the streams until they close, ctx is cancelled, or Close is
// called. Multiple connections share ownership checks and persistent sessions.
func (c *Client) ServeACP(ctx context.Context, in io.ReadCloser, out io.WriteCloser) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return fmt.Errorf("harness is closed")
	}
	a := agent.New(c.service, in, out)
	c.agents[a] = struct{}{}
	c.operations.Add(1)
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.agents, a); c.mu.Unlock(); c.operations.Done() }()
	return a.Serve(ctx)
}

func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		<-c.closeDone
		return c.closeErr
	}
	c.closed = true
	agents := make([]*agent.Agent, 0, len(c.agents))
	for a := range c.agents {
		agents = append(agents, a)
	}
	c.mu.Unlock()
	c.audit.Stop()
	if c.scheduler != nil {
		c.scheduler.Stop()
	}
	if c.channels != nil {
		c.channels.Stop()
	}
	if c.scheduler != nil {
		c.scheduler.Close()
	}
	if c.channels != nil {
		c.channels.Close()
	}
	for _, a := range agents {
		_ = a.Close()
	}
	disconnectErr := c.service.Disconnect(context.Background(), c.owner)
	c.operations.Wait()
	c.stopMemoryWorkers()
	// Stop and join local evidence collection before any dependency is closed,
	// including the error path where background resource draining fails.
	collectorErr := errors.Join(c.evolution.Close(), c.learning.Close())
	if c.background != nil {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			drainErr := c.background.service.DrainAndClose(ctx)
			timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
			cancel()
			// Close has no deadline. Keep actual worker resources alive until
			// cleanup joins; native close requires bounded waits per attempt.
			if timedOut && !errors.Is(drainErr, harness.ErrBackgroundUncertain) {
				continue
			}
			if drainErr != nil {
				c.closeErr = errors.Join(disconnectErr, collectorErr, drainErr)
				close(c.closeDone)
				return c.closeErr
			}
			break
		}
	}
	c.closeErr = errors.Join(disconnectErr, collectorErr, c.mcp.Close(), c.skills.Close(), c.assets.Close(), c.secrets.Close(), c.store.Close(), c.lock.Close())
	close(c.closeDone)
	return c.closeErr
}

func hasToolNamed(ctx context.Context, tools []hosttool.Tool, name string) bool {
	for _, t := range tools {
		if t == nil {
			continue
		}
		if info, err := t.Info(ctx); err == nil && info != nil && info.Name == name {
			return true
		}
	}
	return false
}
