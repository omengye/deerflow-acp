package agents

import (
	"bytes"
	"fmt"
	"io"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"go.yaml.in/yaml/v3"
)

// DecodeConfig is shared by launch and desktop validation. Unknown fields must
// not become settings that can be saved but have no execution meaning.
func DecodeConfig(data []byte, models map[string]bool) (harness.SubagentsConfig, error) {
	var config harness.SubagentsConfig
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil {
		return config, fmt.Errorf("subagents: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return config, fmt.Errorf("subagents: expected one configuration document")
	}
	DiscardLegacyTurnLimits(&config)
	return config, config.Validate(models)
}

// DiscardLegacyTurnLimits applies the current host policy to an owned config.
// Persisted catalogs retain the values covered by their digest and checkpoints.
func DiscardLegacyTurnLimits(config *harness.SubagentsConfig) {
	config.MaxTurns = nil
	for _, roles := range []map[string]harness.AgentConfig{config.Agents, config.CustomAgents} {
		for name, role := range roles {
			role.MaxTurns = nil
			roles[name] = role
		}
	}
}
