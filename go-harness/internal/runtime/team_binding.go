package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

type TeamWorkspace struct {
	NodeID       string `json:"nodeId"`
	WorkspaceKey string `json:"workspaceKey"`
	Domain       string `json:"storageDomain"`
	Explicit     bool   `json:"explicitDomain"`
}

func (s *Service) TeamNodeID() string { return s.Store.nodeID }

func (s *Service) TeamWorkspace(cwd string) (TeamWorkspace, error) {
	root, err := session.NormalizeWorkspace(cwd)
	if err != nil {
		return TeamWorkspace{}, err
	}
	if runtime.GOOS == "windows" {
		root = strings.ToLower(filepath.ToSlash(root))
	}
	domain := s.StorageDomain
	if domain == "" {
		domain = s.Store.nodeID
	}
	return TeamWorkspace{s.Store.nodeID, fmt.Sprintf("%x", sha256.Sum256([]byte(domain+"\x00"+root))), domain, s.StorageDomain != ""}, nil
}
func (s *Store) TeamScope(ctx context.Context, scope string) (harness.Session, error) {
	return scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM harness_sessions s JOIN harness_session_configs c ON c.session_id=s.id WHERE json_extract(c.role_config,'$.team.scopeId')=?`, scope))
}

type TeamSelection struct {
	Inherit     bool     `json:"inheritRole,omitempty"`
	MCPServers  []string `json:"mcpServers,omitempty"`
	Role        string   `json:"role,omitempty"`
	Seat        string   `json:"seat"`
	Model       string   `json:"model,omitempty"`
	Effort      string   `json:"reasoningEffort,omitempty"`
	Kind        string   `json:"executionKind"`
	Purposes    []string `json:"purposes,omitempty"`
	Permission  string   `json:"permission"`
	Read        *bool    `json:"readWorkspace,omitempty"`
	Files       []string `json:"writeFiles,omitempty"`
	Directories []string `json:"writeDirectories,omitempty"`
	Web         []string `json:"webTools,omitempty"`
	Extra       []string `json:"extraTools,omitempty"`
	Delegate    []string `json:"delegateTo,omitempty"`
}

func validTarget(root, path string, dir bool) bool {
	if path == "." && dir {
		return true
	}
	if path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, ":\\\x00") || !filepath.IsLocal(filepath.FromSlash(path)) {
		return false
	}
	current := root
	for part := range strings.SplitSeq(path, "/") {
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			continue
		}
		// Windows directory junctions are irregular files in newer Go
		// versions. Neither links nor junctions are valid team targets.
		if err != nil || !info.IsDir() && !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func TeamTarget(x harness.Session, p harness.PermissionRequest) (string, string, error) {
	switch p.ToolName {
	case "write_file", "edit_file", "str_replace":
	default:
		return "", "", nil
	}
	var input struct {
		Path    string `json:"path"`
		Version string `json:"expected_version"`
	}
	if x.Team == nil || x.Team.ReviewOnly() || json.Unmarshal(p.Arguments, &input) != nil {
		return "", "", harness.ErrPermissionDenied
	}
	if (harness.DocumentAccess{Path: input.Path}).Outside(x.CWD) {
		if !p.TrustedBuiltin || !x.TeamDocumentAllowed(true) || !session.ValidDocumentPath(input.Path) {
			return "", "", harness.ErrPermissionDenied
		}
	} else if !validTarget(x.CWD, input.Path, false) || (!slices.Contains(x.Team.WriteFiles, input.Path) && !slices.ContainsFunc(x.Team.WriteDirectories, func(d string) bool { return d == "." || strings.HasPrefix(input.Path, d+"/") })) {
		return "", "", harness.ErrPermissionDenied
	}
	if input.Version == "" {
		input.Version = "absent"
	}
	return input.Path, input.Version, nil
}

// inheritRole expands a role into a concrete, replayable selection. Only
// that normalized selection is digested, so bind can use the saved scope
// even when the client reconnects. Role and host policies are checked again
// when constructing tools and dispatching each call.
func (s *Service) inheritRole(in *TeamSelection) error {
	if in.Kind != "work" || in.Read != nil || len(in.Files)+len(in.Directories)+len(in.Web)+len(in.Extra)+len(in.Delegate) != 0 {
		return executionInvalid("role inheritance cannot take tool overrides")
	}
	read := false
	in.Read = &read
	in.Inherit = false
	servers := in.MCPServers
	in.MCPServers = nil
	if in.Role == "" && in.Permission == "deny" {
		return nil
	}
	resolver, ok := s.Engine.(interface {
		TeamRolePolicy(string) (harness.ToolPolicy, bool, error)
	})
	if !ok || in.Role == "" {
		return executionInvalid("role_missing")
	}
	p, skills, err := resolver.TeamRolePolicy(in.Role)
	if err != nil {
		return err
	}
	edit := in.Seat != "reviewer" && in.Permission != "deny"
	for _, name := range s.TeamTools {
		if !p.Allows(name) {
			continue
		}
		switch name {
		case "read_file", "ls", "list_directory", "search_files", "glob", "grep":
			read = true
		case "write_file", "edit_file", "str_replace":
			if edit {
				in.Directories = []string{"."}
			}
		case "present_files":
			// Publishing a snapshot requires both a named grant and workspace read access.
			if edit && p.Allows("read_file") && slices.Contains(p.Allowlist, name) {
				in.Extra = append(in.Extra, name)
			}
		case "skill", "read_skill_file", "skill_inspect", "skill_run":
			if edit && skills && (name != "skill_run" || p.Allows("execute")) {
				in.Extra = append(in.Extra, name)
			}
		case "execute", "bash", "image_search", "host_opencli", "write_todos", "task_note":
			if edit {
				in.Extra = append(in.Extra, name)
			}
		}
	}
	if in.Permission != "deny" && s.TeamWebStatus != nil {
		status := s.TeamWebStatus()
		for _, name := range []string{"web_search", "web_fetch"} {
			if status[name] == "ready" && p.Allows(name) {
				in.Web = append(in.Web, name)
			}
		}
	}
	// Servers come from the coordinator's pinned profile. The concrete
	// tool name and authenticated origin are checked at discovery and call.
	if edit && (p.Allowlist == nil || slices.ContainsFunc(p.Allowlist, func(n string) bool { return strings.HasPrefix(n, "mcp_") && p.Allows(n) })) {
		in.MCPServers = servers
	}
	return nil
}

func (s *Service) ResolveTeam(cwd string, in TeamSelection) (harness.Session, error) {
	var x harness.Session
	w, err := s.TeamWorkspace(cwd)
	if err != nil {
		return x, err
	}
	if in.Seat == "" {
		in.Seat = "worker"
	}
	if !slices.Contains([]string{"worker", "lead", "reviewer"}, in.Seat) || !slices.Contains([]string{"work", "coordinate"}, in.Kind) || !slices.Contains([]string{"deny", "ask", "auto", "full_access"}, in.Permission) {
		return x, executionInvalid("invalid team selection")
	}
	if in.Inherit {
		if err := s.inheritRole(&in); err != nil {
			return x, err
		}
	}
	for _, server := range in.MCPServers {
		if server == "" || server == "agent-team" || strings.ContainsAny(server, "/\\") {
			return x, executionInvalid("invalid external MCP server")
		}
	}
	for _, f := range in.Files {
		if !validTarget(cwd, f, false) {
			return x, executionInvalid("invalid write file")
		}
	}
	for _, d := range in.Directories {
		if !validTarget(cwd, d, true) {
			return x, executionInvalid("invalid write directory")
		}
	}
	var web map[string]string
	if len(in.Web) > 0 && s.TeamWebStatus != nil {
		web = s.TeamWebStatus()
	}
	for _, name := range in.Web {
		if name != "web_search" && name != "web_fetch" {
			return x, executionInvalid("invalid web tool")
		}
		if web[name] != "ready" {
			return x, executionInvalid(fmt.Sprintf("unavailable %s (%s): configure the node or use a material-only free turn", name, web[name]))
		}
	}
	writable := len(in.Files)+len(in.Directories)+len(in.Extra)+len(in.MCPServers)+len(in.Delegate) > 0
	tools := writable || len(in.Web) > 0
	if in.Kind == "coordinate" && in.Read != nil && *in.Read || in.Seat == "reviewer" && writable || tools && (in.Permission == "deny" || in.Kind == "coordinate") {
		return x, executionInvalid("grant exceeds approval or seat")
	}
	x.CWD = cwd
	x.Mode = "default"
	x.Team = &harness.TeamBinding{ExecutionKind: in.Kind, WorkspaceKey: w.WorkspaceKey, NodeID: w.NodeID, ReadWorkspace: in.Kind == "work" && (in.Read == nil || *in.Read), WriteFiles: in.Files, WriteDirectories: in.Directories, WebTools: in.Web, ExtraTools: in.Extra, MCPServers: in.MCPServers, DelegateTo: in.Delegate, Seat: in.Seat}
	x.Team.PermissionCeiling = in.Permission
	x.ModelOverride, x.EffortOverride, x.Role = in.Model, in.Effort, in.Role
	x.ApprovalMode = harness.ApprovalTeam
	if tools {
		x.ApprovalMode = harness.ApprovalTeamTools
	}
	resolver, ok := s.Engine.(harness.SessionResolver)
	if !ok {
		return x, executionInvalid("missing role resolver")
	}
	x, err = resolver.ResolveSession(x)
	if err != nil {
		return x, err
	}
	data, err := json.Marshal([]any{in, x.SessionSelection, x.Model, x.ReasoningEffort, x.ApprovalMode, s.PermissionMode, s.PermissionRules})
	if err != nil {
		return x, err
	}
	x.Team.PlanDigest = executionDigest(data)
	return x, nil
}

type TeamBindRequest struct {
	SessionID       string        `json:"sessionId"`
	ScopeID         string        `json:"scopeId"`
	RequestID       string        `json:"bindRequestId"`
	ExpectedVersion int64         `json:"expectedConfigVersion"`
	ExpectedDigest  string        `json:"expectedPlanDigest"`
	Selection       TeamSelection `json:"selection"`
	Purpose         string        `json:"stepPurpose,omitempty"`
	Artifact        string        `json:"artifactRevision,omitempty"`
}

func (s *Service) BindTeam(ctx context.Context, owner string, r TeamBindRequest) (harness.Session, error) {
	var empty harness.Session
	ctx, release, err := s.Coordinator.Begin(ctx, r.SessionID, owner)
	if err != nil {
		return empty, err
	}
	defer release()
	s.CatalogMu.RLock()
	defer s.CatalogMu.RUnlock()
	x, err := s.Store.Session(ctx, r.SessionID)
	if err != nil {
		return empty, err
	}
	prev := x.Team
	if prev == nil || prev.ScopeID != r.ScopeID || prev.RequestID != r.RequestID || prev.ExecutionKind != r.Selection.Kind {
		return empty, harness.ErrPermissionDenied
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return empty, err
	}
	digest := executionDigest(raw)
	if prev.BindingID != "" {
		if prev.RequestDigest != digest {
			return empty, harness.ErrExecutionConflict
		}
		return x, s.validateSessionRole(x)
	}
	if x.ConfigVersion != r.ExpectedVersion {
		return empty, harness.ErrExecutionConflict
	}
	var started bool
	if err = s.Store.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM harness_runs WHERE session_id=?)", x.ID).Scan(&started); err != nil {
		return empty, err
	}
	if started {
		return empty, harness.ErrPermissionDenied
	}
	resolved, err := s.ResolveTeam(x.CWD, r.Selection)
	if err != nil {
		return empty, err
	}
	b := resolved.Team
	if b.PlanDigest != r.ExpectedDigest {
		return empty, executionInvalid("binding_mismatch")
	}
	if r.Purpose != "" && !slices.Contains(r.Selection.Purposes, r.Purpose) {
		return empty, harness.ErrPermissionDenied
	}
	review := r.Purpose == "review" || r.Purpose == "fact_check"
	if review && (b.Seat != "reviewer" || b.ExecutionKind != "work") {
		return empty, harness.ErrPermissionDenied
	}
	if review != (r.Artifact != "") {
		return empty, executionInvalid("missing or unexpected artifact revision")
	}
	b.ScopeID, b.RequestID, b.ResourceIdentity, b.OwnerDigest = prev.ScopeID, prev.RequestID, prev.ResourceIdentity, prev.OwnerDigest
	b.StepPurpose, b.ArtifactRevision, b.RequestDigest = r.Purpose, r.Artifact, digest
	b.BindingID = NewID()
	encoded, err := json.Marshal([]any{x.ID, b})
	if err != nil {
		return empty, err
	}
	b.BindingDigest = executionDigest(encoded)
	x.SessionSelection = resolved.SessionSelection
	x.Model, x.ReasoningEffort, x.ApprovalMode, x.Subagents = resolved.Model, resolved.ReasoningEffort, resolved.ApprovalMode, false
	x.ConfigVersion++
	if err = s.Store.SaveConfig(ctx, x); err != nil {
		return empty, err
	}
	return x, nil
}

// RoleCatalogRevision is computed from effective roles, including built-ins.
// Discovery and hot publication must describe the same engine snapshot.
func RoleCatalogRevision(revisions map[string]string) string {
	b, _ := json.Marshal(revisions)
	return executionDigest(b)
}

func (s *Service) TeamCapabilities(cwd string) (map[string]any, error) {
	s.CatalogMu.RLock()
	defer s.CatalogMu.RUnlock()
	w, err := s.TeamWorkspace(cwd)
	if err != nil {
		return nil, err
	}
	resolver, ok := s.Engine.(harness.SessionResolver)
	if !ok {
		return nil, executionInvalid("missing resolver")
	}
	roles := resolver.SessionRoles(true)
	state := s.currentModels()
	var models []map[string]any
	for _, m := range s.modelOptions() {
		x := harness.Session{}
		x.ModelOverride = m.Value
		detail, err := resolver.ResolveSession(x)
		if err != nil {
			return nil, err
		}
		models = append(models, map[string]any{"value": m.Value, "name": m.Name, "routeRevision": detail.RouteRevision, "reasoningEfforts": state.ModelReasoningEfforts[m.Value]})
	}
	revisions := make(map[string]string, len(roles))
	for _, role := range roles {
		revisions[role.Value] = role.Revision
	}
	data, err := json.Marshal([]any{models, state.DefaultModel})
	if err != nil {
		return nil, err
	}
	var web map[string]string
	if s.TeamWebStatus != nil {
		web = s.TeamWebStatus()
	}
	return map[string]any{"webTools": web, "nodeId": w.NodeID, "workspaceKey": w.WorkspaceKey, "storageDomain": w.Domain, "explicitDomain": w.Explicit, "catalogRevision": RoleCatalogRevision(revisions), "modelCatalogRevision": executionDigest(data), "roles": roles, "models": models, "defaultModel": state.DefaultModel, "supportedScopes": []string{"readWorkspace", "writeFiles", "writeDirectories", "webTools", "extraTools", "delegateTo", "inheritRole", "mcpServers"}}, nil
}

func (s *Service) TeamBindingValid(x harness.Session) bool { return s.validateSessionRole(x) == nil }
