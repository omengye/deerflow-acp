package eino

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
)

type roleCatalogKey struct{}
type pinnedRoleCatalog struct{ catalog *agents.Catalog }

func (e *Engine) RoleCatalog() (*agents.Catalog, error) {
	return agents.Snapshot(e.modelSnapshot().Subagents)
}

// RestoreRoles binds job-owned notification settings to this call only.
// An empty catalog must not inherit roles added after the job was accepted.
func (e *Engine) RestoreRoles(ctx context.Context, raw json.RawMessage) (context.Context, *Engine, error) {
	var catalog *agents.Catalog
	if len(raw) != 0 && json.Unmarshal(raw, &catalog) != nil {
		return ctx, nil, harness.ErrTaskOriginConflict
	}
	pinned, err := e.WithRoleCatalog(catalog)
	return context.WithValue(ctx, roleCatalogKey{}, pinnedRoleCatalog{catalog}), pinned, err
}

// WithRoleCatalog reconstructs definitions while retaining current host tool,
// provider, permission and budget policy. Changing those constraints still
// invalidates the original native execution contract.
func (e *Engine) WithRoleCatalog(catalog *agents.Catalog) (*Engine, error) {
	snap := e.modelSnapshot()
	pinned := *e
	pinned.roleOverride = true
	if catalog == nil {
		pinned.config.Subagents, pinned.roles = nil, nil
		return &pinned, nil
	}
	if err := catalog.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(catalog.Config)
	if err != nil {
		return nil, err
	}
	var config harness.SubagentsConfig
	if err = json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	providers := map[string]string{snap.Model: snap.Provider}
	for _, choice := range snap.Models {
		providers[choice.Value] = snap.Provider
	}
	if snap.ChatModelInjected {
		providers[snap.Model] = "injected"
	}
	for name, route := range snap.ModelRoutes {
		providers[name] = route.Provider
	}
	models := make(map[string]bool, len(providers))
	for name := range providers {
		models[name] = true
	}
	pinned.roles, err = agents.New(config, models)
	if err != nil {
		return nil, fmt.Errorf("restore role catalog: %w", err)
	}
	if err = config.ValidateModelOptions(providers); err != nil {
		return nil, err
	}
	pinned.config.Subagents = &config
	if pinned.config.Delegations == nil {
		pinned.config.Delegations, err = agents.NewController(nil)
		if err != nil {
			return nil, err
		}
	}
	return &pinned, nil
}

// EngineForRoleContext lets host extension factories use the same pinned
// catalog as the Eino parent. It never reads role definitions from tool input.
func (e *Engine) EngineForRoleContext(ctx context.Context) (*Engine, error) {
	if pinned, ok := ctx.Value(roleCatalogKey{}).(pinnedRoleCatalog); ok {
		return e.WithRoleCatalog(pinned.catalog)
	}
	return e, nil
}
