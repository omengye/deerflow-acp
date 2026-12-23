package harness

import (
	"fmt"
	"slices"
)

// Model reasoning capabilities are explicitly configured, never inferred from
// a model name or an OpenAI-compatible endpoint.
func ValidateReasoningEfforts(provider string, efforts []string) error {
	seen := make(map[string]bool, len(efforts))
	for _, effort := range efforts {
		if seen[effort] || effort == "" {
			return fmt.Errorf("reasoning_efforts contains an empty or duplicate value")
		}
		if err := (AgentConfig{ReasoningEffort: effort}).ValidateModelOptions(provider); err != nil {
			return err
		}
		seen[effort] = true
	}
	return nil
}

func ReasoningEffortAllowed(efforts []string, effort string) bool {
	return effort == "" || effort == "default" || slices.Contains(efforts, effort)
}

const (
	// Public approval modes.
	ApprovalAsk        = "ask"
	ApprovalAuto       = "auto"
	ApprovalFullAccess = "full_access"
	// Internal read-only capability, never a selectable mode.
	ApprovalReadOnly = "read_only"
	// ApprovalTeam asks the attached coordinator for each tool effect. Only
	// narrowly defined native observation tools can proceed without it.
	ApprovalTeam = "team_controlled"
	// ApprovalTeamTools forwards all tool decisions to the member's coordinator.
	// Like ApprovalTeam, it never caches a grant or attaches personal memory.
	ApprovalTeamTools = "team_tools"
)

func (x Session) IsReadOnly() bool { return x.ReadOnly || x.ApprovalMode == ApprovalReadOnly }

func (x Session) UsesSessionApproval() bool {
	return ValidApproval(x.ApprovalMode)
}

func (x Session) TeamControlled() bool {
	return x.Team != nil || x.ApprovalMode == ApprovalTeam || x.ApprovalMode == ApprovalTeamTools
}

// ConfigValue describes an allowlisted choice without exposing provider secrets.
type ConfigValue struct {
	Value       string         `json:"value"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Supplier    *ModelSupplier `json:"-"`
}

// ModelSupplier identifies a configured connection in the public model catalog.
type ModelSupplier struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ModelRoute is host-only configuration for an allowed session model choice.
// APIKey must never be included in ACP config options or persisted sessions.
type ModelRoute struct {
	ProviderOwnsKey      bool          `json:",omitempty"`
	Network              NetworkConfig `json:"-"`
	Provider             string
	API                  ModelAPI `json:",omitempty"`
	Model                string
	BaseURL              string
	APIKey               string
	OutputTokenParameter OutputTokenParameter `json:",omitempty"`
}

// ConfigOption is transport-independent metadata for a select control. Values
// only become available when the runtime actually consumes them.
type ConfigOption struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Description  string         `json:"description,omitempty"`
	Category     string         `json:"category,omitempty"`
	Type         string         `json:"type"`
	CurrentValue string         `json:"currentValue"`
	Options      []ConfigValue  `json:"options"`
	Meta         map[string]any `json:"_meta,omitempty"`
}
