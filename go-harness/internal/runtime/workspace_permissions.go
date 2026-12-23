package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"runtime"
	"sort"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

type workspaceApprovalsKey struct{}

// WithWorkspaceApprovals is set only on foreground prompts from the desktop
// bridge over the authenticated local transport. It is never serialized.
func WithWorkspaceApprovals(ctx context.Context) context.Context {
	return context.WithValue(session.WithLocalDocuments(ctx), workspaceApprovalsKey{}, true)
}

type workspacePermission struct {
	workspace, tool, scope string
	digest                 [sha256.Size]byte
}

// Called only after evaluating the live host rules and the session policy.
// MCP names can refer to different programs on a new session. Only reuse
// permissions for host-identified built-ins, never a client-provided name.
func (s *Service) workspacePermission(ctx context.Context, x harness.Session, p harness.PermissionRequest) (*workspacePermission, error) {
	// A background continuation or delegated role explicitly disables grants.
	// A verified automation may look up its own grants without a live desktop.
	enabled, explicit := ctx.Value(workspaceApprovalsKey{}).(bool)
	if (!enabled && (explicit || x.AutomationScope == "")) || s.Store == nil || !p.TrustedBuiltin ||
		p.OnceOnly || p.RequiresHuman || p.CredentialScope != nil || p.CredentialTarget != "" ||
		p.ExternalACPParentID != "" || p.MCPServer != "" || p.MCPTool != "" || p.ToolName == "" ||
		x.TeamControlled() || x.Mode == "plan" || x.ID == "" {
		return nil, nil
	}
	path, err := session.NormalizeWorkspace(x.CWD)
	if err != nil || !session.SameWorkspace(path, x.CWD) {
		return nil, nil
	}
	key := &workspacePermission{workspace: path, tool: p.ToolName, scope: "exact"}
	if p.CanRefreshSecrets {
		key.scope = "secret_refresh"
	}
	if x.AutomationScope != "" {
		// Keep grants for automated sources in distinct, revocable namespaces.
		key.scope = strings.SplitN(x.AutomationScope, ":", 2)[0] + ":" + key.scope
	}
	roots := session.RootsFromContext(ctx).Paths(x.ID)
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
		for i := range roots {
			roots[i] = strings.ToLower(roots[i])
		}
	}
	sort.Strings(roots)
	// Session revisions and event identifiers are ephemeral. Match authority
	// instead, including the mode and any additional attached directories.
	p.ID, p.SessionID, p.RunID, p.ToolCallID, p.ConfigVersion = "", "", "", "", 0
	raw, err := json.Marshal(struct {
		Version                                         int
		Policy                                          string
		Path, Scope, Mode, Approval, Role, RoleRevision string
		Source                                          string
		Host                                            harness.PermissionMode
		Directories                                     []string
		Request                                         harness.PermissionRequest
	}{
		Version: 1, Policy: harness.PermissionPolicyVersion, Path: path, Scope: key.scope,
		Mode: x.Mode, Approval: x.ApprovalMode, Role: x.Role, RoleRevision: x.RoleRevision,
		Source: x.AutomationScope, Host: s.PermissionMode, Directories: roots, Request: p,
	})
	if err != nil {
		return nil, err
	}
	key.digest = sha256.Sum256(raw)
	return key, nil
}

func (s *Store) hasWorkspacePermission(ctx context.Context, key *workspacePermission) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_workspace_approvals WHERE digest=? AND tool=? AND scope=?)`,
		key.digest[:], key.tool, key.scope).Scan(&found)
	return found, err
}

func (s *Store) saveWorkspacePermission(ctx context.Context, key *workspacePermission) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO harness_workspace_approvals(id,workspace,tool,scope,digest,created_at)
		VALUES(?,?,?,?,?,?) ON CONFLICT(digest) DO NOTHING`,
		NewID(), key.workspace, key.tool, key.scope, key.digest[:], timestamp())
	return err
}

func (s *Store) workspacePermissions(ctx context.Context) ([]RememberedPermission, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,workspace,tool,scope FROM harness_workspace_approvals ORDER BY created_at DESC,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []RememberedPermission
	for rows.Next() {
		r := RememberedPermission{Action: harness.PermissionActionAllow}
		if err = rows.Scan(&r.ID, &r.Workspace, &r.Tool, &r.Scope); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}

func (s *Store) revokeWorkspacePermissions(ctx context.Context, id string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM harness_workspace_approvals WHERE ?='' OR id=?`, id, id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}
