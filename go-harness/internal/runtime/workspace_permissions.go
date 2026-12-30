package runtime

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"runtime"
	"sort"
	"strings"
	"time"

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
	if x.BotChannel != nil || (!enabled && (explicit || x.AutomationScope == "")) || s.Store == nil || !p.TrustedBuiltin ||
		p.OnceOnly || p.RequiresHuman || p.CredentialScope != nil || p.CredentialTarget != "" ||
		p.ExternalACPParentID != "" || p.MCPServer != "" || p.MCPTool != "" || p.ToolName == "" ||
		x.TeamControlled() || x.Mode == "plan" || x.ID == "" {
		return nil, nil
	}
	path, err := session.NormalizeWorkspace(x.CWD)
	if err != nil || !session.SameWorkspace(path, x.CWD) {
		return nil, nil
	}
	return s.workspaceMatchKey(x, p, path, session.RootsFromContext(ctx).Paths(x.ID))
}

func (s *Service) workspaceMatchKey(x harness.Session, p harness.PermissionRequest, path string, roots []string) (*workspacePermission, error) {
	key := &workspacePermission{workspace: path, tool: p.ToolName, scope: "exact"}
	if p.CanRefreshSecrets {
		key.scope = "secret_refresh"
	}
	if x.AutomationScope != "" {
		// Keep grants for automated sources in distinct, revocable namespaces.
		key.scope = strings.SplitN(x.AutomationScope, ":", 2)[0] + ":" + key.scope
	}
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
		for i := range roots {
			roots[i] = strings.ToLower(roots[i])
		}
	}
	sort.Strings(roots)
	// Session revisions and event identifiers are ephemeral. Match authority
	// instead, including the mode and any additional attached directories.
	p = canonicalRememberedRequest(p)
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

func migrateWorkspaceApprovals(ctx context.Context, db *sql.DB) error {
	for _, col := range []string{"operation_kind", "command_info"} {
		var found bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('harness_workspace_approvals') WHERE name=?)`, col).Scan(&found); err != nil {
			return err
		}
		if !found {
			if _, err := db.ExecContext(ctx, `ALTER TABLE harness_workspace_approvals ADD COLUMN `+col+` TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) saveWorkspacePermission(ctx context.Context, key *workspacePermission, operation string, command approvalCommand) error {
	var info string
	if commandTool(key.tool) {
		raw, err := json.Marshal(command)
		if err != nil {
			return err
		}
		info = string(raw)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO harness_workspace_approvals(id,workspace,tool,scope,digest,created_at,operation_kind,command_info)
		VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(digest) DO NOTHING`,
		NewID(), key.workspace, key.tool, key.scope, key.digest[:], timestamp(), operation, info)
	return err
}

func (s *Service) workspacePermissions(ctx context.Context, previews bool) ([]RememberedPermission, error) {
	if previews && !s.approvalCommandsRecovered.Load() {
		if err := s.recoverApprovalCommands(ctx); err != nil {
			return nil, err
		}
		s.approvalCommandsRecovered.Store(true)
	}
	rows, err := s.Store.db.QueryContext(ctx, `SELECT id,workspace,tool,scope,created_at,operation_kind,CASE WHEN ? THEN command_info ELSE '' END FROM harness_workspace_approvals ORDER BY created_at DESC,id`, previews)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []RememberedPermission
	for rows.Next() {
		r := RememberedPermission{Action: harness.PermissionActionAllow}
		var created, info string
		if err = rows.Scan(&r.ID, &r.Workspace, &r.Tool, &r.Scope, &created, &r.OperationKind, &info); err != nil {
			return nil, err
		}
		if previews && commandTool(r.Tool) {
			r.Command = storedCommand(info).summary()
		}
		if at, err := time.Parse(time.RFC3339Nano, created); err == nil {
			r.CreatedMS = at.UnixMilli()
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
