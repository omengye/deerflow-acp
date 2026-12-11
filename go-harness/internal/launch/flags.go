// Package launch shares optional runtime flags between the stdio and daemon
// executables. It contains no transport or provider initialization.
package launch

import (
	"flag"
	"fmt"
	"strings"
	"time"

	deerflow "github.com/omengye/deerflow-acp/go-harness"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func RuntimeFlags(flags *flag.FlagSet, cfg *deerflow.Config) *string {
	agentRevision := "disabled"
	flags.IntVar(&cfg.MaxIterations, "max-iterations", harness.DefaultMaxIterations, "optional model/tool iteration limit per agent run; 0 disables")
	flags.IntVar(&cfg.MaxActiveRuns, "max-active-runs", 2, "maximum concurrent foreground executions across sessions (1..128)")
	flags.DurationVar(&cfg.QueueTimeout, "queue-timeout", 0, "time a foreground run may wait for an execution slot; 0 (default) disables the deadline")
	flags.BoolVar(&cfg.Retention.Enabled, "session-cleanup-enabled", true, "periodically archive expired detached sessions and evict regenerable caches")
	flags.IntVar(&cfg.Retention.ClosedDays, "closed-session-retention-days", 30, "days before archiving explicitly closed sessions; 0 permits immediate archival")
	flags.IntVar(&cfg.Retention.InactiveDays, "inactive-session-retention-days", 30, "days before archiving inactive open sessions")
	flags.DurationVar(&cfg.Retention.CheckInterval, "session-cleanup-interval", time.Hour, "interval between automatic retention sweeps")
	sandboxFlags(flags, &cfg.Sandbox)
	skillsFlags(flags, cfg)
	flags.Func("vision-model", "explicit model ID supporting image input (repeatable; must also be the default or an allow-model)", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("vision model ID is empty")
		}
		cfg.Media.VisionModels = append(cfg.Media.VisionModels, value)
		return nil
	})
	flags.Func("audio-model", "explicit model ID supporting audio input (repeatable; must also be the default or an allow-model)", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("audio model ID is empty")
		}
		cfg.Media.AudioModels = append(cfg.Media.AudioModels, value)
		return nil
	})
	budget := harness.DefaultBudgetLimits()
	cfg.Budget = &budget
	flags.IntVar(&budget.MaxModelCalls, "max-model-calls", budget.MaxModelCalls, "model calls across main and child agents; 0 uses the long-task safety checkpoint (4000)")
	flags.IntVar(&budget.MaxToolCalls, "max-tool-calls", budget.MaxToolCalls, "tool calls across main and child agents; 0 uses the long-task safety checkpoint (12000)")
	flags.Int64Var(&budget.MaxTokens, "max-tokens", budget.MaxTokens, "aggregate run token budget, estimated until provider usage arrives; 0 disables")
	flags.Func("output-token-parameter", "default route output limit field: auto, max_tokens, or max_completion_tokens", func(value string) error {
		parameter := harness.OutputTokenParameter(value)
		if _, err := harness.ResolveOutputTokenParameter("openai", "", parameter); err != nil {
			return err
		}
		cfg.OutputTokenParameter = parameter
		return nil
	})
	flags.DurationVar(&budget.Timeout, "run-timeout", budget.Timeout, "optional cumulative run execution timeout; 0 (default) disables")
	flags.IntVar(&cfg.ContextWindow, "context-window", 0, "configured context size for the default model; 0 omits ACP usage_update")
	flags.BoolVar(&cfg.DisableSubagents, "disable-subagents", false, "disable subagent delegation")
	flags.IntVar(&cfg.BackgroundWorkers, "background-workers", 4, "maximum concurrent background attempts (1..64)")
	flags.BoolVar(&cfg.MemoryExtraction, "memory-extraction", false, "extract durable descriptive facts after successful foreground turns")
	flags.StringVar(&cfg.MemoryUserID, "memory-user-id", "", "explicit host user identity for workspace-bound user memory")
	flags.BoolVar(&cfg.Compaction.Enabled, "context-compaction", true, "automatically summarize long Eino conversations; false disables")
	flags.IntVar(&cfg.Compaction.ContextMessages, "compact-after-messages", 0, "additional native message-count trigger; 0 disables")
	flags.IntVar(&cfg.Compaction.ContextTokens, "compact-after-tokens", 0, "estimated input token trigger; 0 tracks the selected model window (32000 fallback)")
	flags.IntVar(&cfg.Compaction.KeepRecentMessages, "compact-keep-messages", 0, "minimum recent messages to retain with the active user turn; 0 uses the default")
	flags.Func("allow-model", "additional model ID allowed in session config (repeatable, same provider)", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("model ID is empty")
		}
		cfg.Models = append(cfg.Models, harness.ConfigValue{Value: value, Name: value})
		return nil
	})
	flags.Func("mcp-allow-command", "absolute MCP server executable allowed for client configs (repeatable)", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("MCP command is empty")
		}
		cfg.MCP.AllowedCommands = append(cfg.MCP.AllowedCommands, value)
		return nil
	})
	flags.Func("mcp-allow-url-prefix", "HTTP(S) URL prefix allowed for client streamable HTTP MCP servers (repeatable)", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("MCP URL prefix is empty")
		}
		cfg.MCP.AllowedURLPrefixes = append(cfg.MCP.AllowedURLPrefixes, value)
		return nil
	})
	flags.BoolVar(&cfg.MCP.AllowHTTP, "mcp-allow-http", false, "allow outgoing MCP streamable HTTP connections")
	flags.BoolVar(&cfg.MCP.AllowSSE, "mcp-allow-sse", false, "allow outgoing MCP SSE connections")
	flags.Func("acp-agents-config", "JSON allowlist for optional external ACP stdio agents", func(path string) error {
		entries, revision, err := ReadACPAgentEntries(path)
		if err != nil {
			return err
		}
		agents, err := ActiveACPAgents(entries)
		if err != nil {
			return err
		}
		cfg.ACPAgents = agents
		if len(agents) != 0 {
			agentRevision = revision
		} else {
			agentRevision = "disabled"
		}
		return nil
	})
	return &agentRevision
}

// ApplyLongTaskSafety runs after flags and configuration are resolved. A zero
// model/tool call quota no longer means "unbounded" for the local executables:
// it selects the long-task safety checkpoint so a runaway loop cannot spend
// without limit. Set a larger positive value to raise it.
func ApplyLongTaskSafety(cfg *deerflow.Config) {
	limits := harness.DefaultBudgetLimits()
	if cfg.Budget != nil {
		limits = *cfg.Budget
	}
	limits = limits.WithLongTaskSafety()
	cfg.Budget = &limits
}
