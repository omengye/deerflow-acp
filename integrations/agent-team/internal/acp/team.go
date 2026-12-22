package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

const teamPrefix = "_deerflow/team/"

type Selection struct {
	Inherit         bool     `json:"inheritRole,omitempty"`
	Role            string   `json:"role,omitempty"`
	Model           string   `json:"model,omitempty"`
	ReasoningEffort string   `json:"reasoningEffort,omitempty"`
	Seat            string   `json:"seat"`
	Permission      string   `json:"permission"`
	ExecutionKind   string   `json:"executionKind"`
	Purposes        []string `json:"purposes,omitempty"`
	team.Grant
}
type Effective struct {
	ThinkingMode      string `json:"thinkingMode,omitempty"`
	ToolPolicyDigest  string `json:"toolPolicyDigest,omitempty"`
	SkillPolicyDigest string `json:"skillPolicyDigest,omitempty"`
	ModelSettings     struct {
		Temperature json.Number `json:"temperature,omitempty"`
		MaxTokens   json.Number `json:"max_tokens,omitempty"`
	} `json:"modelSettings"`
	NodeID          string `json:"nodeId"`
	WorkspaceKey    string `json:"workspaceKey"`
	Role            string `json:"role"`
	RoleRevision    string `json:"roleRevision"`
	Model           string `json:"model"`
	ModelSource     string `json:"modelSource"`
	RouteRevision   string `json:"routeRevision"`
	ReasoningEffort string `json:"reasoningEffort"`
	EffortSource    string `json:"effortSource"`
	ApprovalMode    string `json:"approvalMode"`
	ExecutionKind   string `json:"executionKind"`
	Purpose         string `json:"stepPurpose"`
	Artifact        string `json:"artifactRevision"`
	Subagents       bool   `json:"subagents"`
}
type Resolution struct {
	RoleGrant  *team.Grant                     `json:"roleGrant,omitempty"`
	Effective  Effective                       `json:"effectiveConfig"`
	PlanDigest string                          `json:"planDigest"`
	Error      *struct{ Kind, Message string } `json:"error,omitempty"`
}
type Marker struct {
	Scope   string `json:"scopeId"`
	Kind    string `json:"executionKind"`
	Request string `json:"bindRequestId"`
	Proof   string `json:"ownerProof"`
}
type Binding struct {
	Resolution
	SessionID string `json:"sessionId"`
	Scope     string `json:"scopeId"`
	ID        string `json:"bindingId"`
	Digest    string `json:"bindingDigest"`
	Resource  string `json:"resourceIdentity"`
	Version   int64  `json:"configVersion"`
	Valid     bool   `json:"valid"`
}

func (c *Client) RequireTeam() error {
	for _, method := range []string{"capabilities", "resolve", "bind", "binding"} {
		if !c.Supports(teamPrefix + method) {
			return fmt.Errorf("%w: missing %s%s", ErrTeamMode, teamPrefix, method)
		}
	}
	return nil
}
func (c *Client) TeamCapabilities(ctx context.Context, cwd string) (map[string]any, error) {
	if err := c.RequireTeam(); err != nil {
		return nil, err
	}
	var out map[string]any
	if err := c.peer.call(ctx, teamPrefix+"capabilities", map[string]string{"cwd": cwd}, &out); err != nil {
		return nil, err
	}
	node, _ := out["nodeId"].(string)
	workspace, _ := out["workspaceKey"].(string)
	if node == "" || workspace == "" {
		return nil, ErrTeamMode
	}
	return out, nil
}
func (c *Client) ResolveTeam(ctx context.Context, cwd string, items []Selection) ([]Resolution, error) {
	info, err := c.TeamCapabilities(ctx, cwd)
	if err != nil {
		return nil, err
	}
	return c.ResolveAtNode(ctx, cwd, info, items)
}

// ResolveAtNode validates the target scopes advertised on this connection.
// A successful resolve alone is insufficient when a gateway ignores a scope.
func (c *Client) ResolveAtNode(ctx context.Context, cwd string, info map[string]any, items []Selection) ([]Resolution, error) {
	if err := c.RequireTeam(); err != nil {
		return nil, err
	}
	scopes, _ := info["supportedScopes"].([]any)
	supported := map[string]bool{}
	for _, entry := range scopes {
		if s, ok := entry.(string); ok {
			supported[s] = true
		}
	}
	for _, in := range items {
		for _, required := range []struct {
			name string
			used bool
		}{
			{"inheritRole", in.Inherit}, {"mcpServers", len(in.MCPServers) > 0}, {"readWorkspace", in.Reads()}, {"writeFiles", len(in.WriteFiles) > 0}, {"writeDirectories", len(in.WriteDirectories) > 0},
			{"webTools", len(in.WebTools) > 0}, {"extraTools", len(in.ExtraTools) > 0}, {"delegateTo", len(in.DelegateTo) > 0},
		} {
			if required.used && !supported[required.name] {
				return nil, team.Invalid("unsupported_scope: %s", required.name)
			}
		}
	}
	var out struct {
		Items []Resolution `json:"items"`
	}
	if err := c.peer.call(ctx, teamPrefix+"resolve", map[string]any{"cwd": cwd, "selections": items}, &out); err != nil {
		return nil, err
	}
	if len(out.Items) != len(items) {
		return nil, ErrTeamMode
	}
	for i, r := range out.Items {
		if r.Error != nil {
			return nil, team.Invalid("%s: %s", r.Error.Kind, r.Error.Message)
		}
		cfg := r.Effective
		in := items[i]
		if in.Inherit {
			g := r.RoleGrant
			if g == nil || g.ReadWorkspace == nil || g.MemberID != "" || len(g.WriteFiles) > 0 || len(g.WriteDirectories) > 1 || len(g.WriteDirectories) == 1 && g.WriteDirectories[0] != "." {
				return nil, team.Invalid("invalid or missing role scope")
			}
			for _, server := range g.MCPServers {
				if !slices.Contains(in.MCPServers, server) {
					return nil, team.Invalid("unconfigured MCP server")
				}
			}
			for _, name := range g.ExtraTools {
				if strings.Contains(name, "/") {
					return nil, team.Invalid("invalid extra tool origin")
				}
			}
			g.MemberID = in.MemberID
			if err := g.Validate(in.Seat == "reviewer", true); err != nil {
				return nil, err
			}
			if in.Permission == "deny" && (g.Writes() || len(g.WebTools) > 0 || in.Role == "" && g.Reads()) {
				return nil, team.Invalid("role grant exceeds node limit")
			}
			in.Grant = *g
		}
		mode := "team_controlled"
		if in.Writes() || len(in.WebTools)+len(in.DelegateTo) > 0 {
			mode = "team_tools"
		}
		if cfg.NodeID == "" || cfg.WorkspaceKey == "" || cfg.NodeID != info["nodeId"] || cfg.WorkspaceKey != info["workspaceKey"] || cfg.Subagents || cfg.ExecutionKind != in.ExecutionKind || cfg.Role != in.Role || cfg.Role != "" && cfg.RoleRevision == "" || cfg.Model == "" || cfg.RouteRevision == "" || r.PlanDigest == "" || cfg.ApprovalMode != mode {
			return nil, team.Invalid("binding_mismatch: node, workspace, role or approval mode differs from the requested selection")
		}
	}
	return out.Items, nil
}
func (c *Client) NewManaged(ctx context.Context, cwd string, servers []MCPServer, m Marker) (string, int64, error) {
	if err := c.RequireTeam(); err != nil {
		return "", 0, err
	}
	var out struct {
		SessionID string `json:"sessionId"`
		Meta      map[string]struct {
			Team struct {
				Managed bool
				Scope   string `json:"scopeId"`
				Request string `json:"bindRequestId"`
				Kind    string `json:"executionKind"`
				Version int64  `json:"configVersion"`
			} `json:"teamSession"`
		} `json:"_meta"`
	}
	params := map[string]any{"cwd": cwd, "mcpServers": nonNil(servers), "_meta": m.meta()}
	if err := c.peer.call(ctx, "session/new", params, &out); err != nil {
		return "", 0, err
	}
	x := out.Meta[ExtensionsMetaKey].Team
	if !x.Managed || x.Scope != m.Scope || x.Request != m.Request || x.Kind != m.Kind || x.Version <= 0 || out.SessionID == "" {
		return "", 0, fmt.Errorf("%w: missing or invalid teamSession metadata", ErrTeamMode)
	}
	return out.SessionID, x.Version, nil
}
func (m Marker) meta() map[string]any {
	return map[string]any{ExtensionsMetaKey: map[string]any{"teamSession": m}}
}
func (c *Client) BindTeam(ctx context.Context, id string, version int64, m Marker, in Selection, r Resolution, purpose, artifact string) (Binding, error) {
	params := map[string]any{"sessionId": id, "scopeId": m.Scope, "bindRequestId": m.Request, "expectedConfigVersion": version, "expectedPlanDigest": r.PlanDigest, "selection": in, "stepPurpose": purpose, "artifactRevision": artifact}
	var b Binding
	if err := c.peer.call(ctx, teamPrefix+"bind", params, &b); err != nil {
		return b, err
	}
	want := r.Effective
	want.Purpose = purpose
	want.Artifact = artifact
	if !b.Valid || b.ID == "" || b.Resource == "" || b.Version <= version || b.Digest == "" || b.PlanDigest != r.PlanDigest || b.Scope != m.Scope || b.SessionID != id || b.Effective != want {
		return Binding{}, fmt.Errorf("%w: binding_mismatch", ErrTeamMode)
	}
	return b, nil
}
func (c *Client) TeamBinding(ctx context.Context, id string, m Marker) (Binding, error) {
	var response struct {
		Binding
		IsValid *bool `json:"valid"`
	}
	err := c.peer.call(ctx, teamPrefix+"binding", map[string]string{"sessionId": id, "scopeId": m.Scope, "ownerProof": m.Proof, "bindRequestId": m.Request}, &response)
	out := response.Binding
	if err != nil {
		return out, err
	}
	if response.IsValid == nil {
		return Binding{}, ErrTeamMode
	}
	out.Valid = *response.IsValid
	if out.SessionID == "" || id != "" && out.SessionID != id || out.Scope != m.Scope {
		return Binding{}, ErrTeamMode
	}
	return out, nil
}
func (c *Client) DiscardUnusedTeam(ctx context.Context, id string, m Marker) error {
	var out struct {
		Discarded bool   `json:"discarded"`
		SessionID string `json:"sessionId"`
	}
	params := map[string]string{"sessionId": id, "scopeId": m.Scope, "executionKind": m.Kind, "ownerProof": m.Proof, "bindRequestId": m.Request}
	if err := c.peer.call(ctx, teamPrefix+"discard", params, &out); err != nil {
		return err
	}
	if !out.Discarded || out.SessionID != id {
		return ErrTeamMode
	}
	return nil
}

func (c *Client) ResumeManaged(ctx context.Context, cwd string, servers []MCPServer, m Marker, expected Binding) error {
	params := map[string]any{"cwd": cwd, "sessionId": expected.SessionID, "mcpServers": nonNil(servers), "_meta": m.meta()}
	var out sessionOptions
	if err := c.peer.call(ctx, "session/resume", params, &out); err != nil {
		return err
	}
	if err := out.requireApproval(expected.Effective.ApprovalMode); err != nil {
		return err
	}
	return c.VerifyManaged(ctx, m, expected)
}

// A negative validity result is actionable only for the authenticated original
// binding. Missing metadata or a different identity never permits cancellation.
var ErrBindingChanged = errors.New("role_changed: the bound role or route is no longer valid")

func (c *Client) VerifyManaged(ctx context.Context, m Marker, expected Binding) error {
	actual, err := c.TeamBinding(ctx, expected.SessionID, m)
	if err != nil {
		return err
	}
	valid := actual.Valid
	actual.Valid = true
	if expected.ID == "" || actual != expected {
		return fmt.Errorf("%w: binding_mismatch", ErrTeamMode)
	}
	if !valid {
		return ErrBindingChanged
	}
	return nil
}
