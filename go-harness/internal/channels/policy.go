package channels

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

type FullAccessGrant struct {
	Account   string `json:"account"`
	Owner     string `json:"owner"`
	Workspace string `json:"workspace"`
	ID        string `json:"id"`
}

type Dispatch struct {
	Instance, Account, Conversation, Sender, Workspace, MessageID string
	Revision                                                      int64
}
type dispatchKey struct{}

func DispatchFromContext(ctx context.Context) (Dispatch, bool) {
	d, ok := ctx.Value(dispatchKey{}).(Dispatch)
	return d, ok
}

// WithDispatch is host-only provenance, never decoded from plugin/model input.
func WithDispatch(ctx context.Context, d Dispatch) context.Context {
	return context.WithValue(ctx, dispatchKey{}, d)
}
func (d Dispatch) scope() string {
	b, _ := json.Marshal([]string{d.Instance, d.Account, d.Conversation, d.Sender, d.Workspace})
	return string(b)
}

// ScheduleSource captures the locally granted capability, not the model's text.
func (m *Manager) ScheduleSource(d Dispatch, sessionID string) automation.Source {
	s := automation.Source{Kind: d.Instance, Account: d.Account, Sender: d.Sender, Workspace: d.Workspace, Conversation: d.Conversation, MessageID: d.MessageID, SessionID: sessionID}
	workspace, err := session.NormalizeWorkspace(d.Workspace)
	if err != nil {
		return s
	}
	s.Workspace = workspace
	i, err := m.get(d.Instance)
	if err != nil {
		return s
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cfg.Enabled && i.revision == d.Revision && i.auth.Account == d.Account && i.auth.Owner == d.Sender && i.cfg.Workspace == workspace && fullAccessAuthorized(i.cfg, i.auth) && effectiveApproval(i.cfg, i.auth) == harness.ApprovalFullAccess {
		s.Grant = i.cfg.FullAccess.ID
	}
	return s
}

func (m *Manager) AuthorizeSchedule(s automation.Source, full bool) bool {
	i, err := m.get(s.Kind)
	if err != nil {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return allowsSchedule(i.cfg, i.auth, s, full)
}

func allowsSchedule(cfg Config, auth channelproto.Auth, s automation.Source, full bool) bool {
	if !cfg.Enabled || auth.Account != s.Account || cfg.Workspace != s.Workspace || !allowed(cfg, auth, s.Sender) {
		return false
	}
	return !full || s.Grant != "" && fullAccessAuthorized(cfg, auth) && effectiveApproval(cfg, auth) == harness.ApprovalFullAccess && s.Grant == cfg.FullAccess.ID
}

func fullAccessAuthorized(cfg Config, auth channelproto.Auth) bool {
	g := cfg.FullAccess
	return g != nil && g.ID != "" && auth.Owner != "" && g.Account == auth.Account && g.Owner == auth.Owner && g.Workspace == cfg.Workspace && len(auth.Secret) > 0
}

// Desktop and chat share one mode. Full Access is valid only while the
// desktop grant still matches this owner, account and workspace.
func effectiveApproval(cfg Config, auth channelproto.Auth) string {
	if len(cfg.LegacyAllowed) > 0 {
		return harness.ApprovalAsk
	}
	mode := cfg.Approval
	if mode == "" {
		mode = harness.ApprovalAuto
	}
	if !harness.ValidApproval(mode) || (mode == harness.ApprovalFullAccess && !fullAccessAuthorized(cfg, auth)) {
		return harness.ApprovalAsk
	}
	return mode
}
func ApprovalLabel(mode string) string {
	return map[string]string{harness.ApprovalAsk: "Ask", harness.ApprovalAuto: "Auto", harness.ApprovalFullAccess: "Full Access"}[mode]
}

func resetApproval(cfg *Config) {
	cfg.FullAccess = nil
	cfg.CommandReview = false
	cfg.Approval = harness.ApprovalAuto
}

type PermissionUpdate struct {
	Approval      string
	CommandReview *bool
}

func (i *instance) supportsCommandReview() bool {
	return i.manifest.ID == "wechat" || i.manifest.ID == "feishu"
}

func (i *instance) commandReviewEnabled() bool {
	return i.supportsCommandReview() && i.cfg.CommandReview && len(i.cfg.LegacyAllowed) == 0 &&
		i.auth.Owner != "" && i.auth.Account != "" && i.cfg.Workspace != ""
}

// CommandReviewEnabled is a local, binding-specific opt-in. It can never be
// enabled by a permission command from chat or supplied by a plugin.
func (m *Manager) CommandReviewEnabled(d Dispatch, x harness.Session) bool {
	i, err := m.checkDispatch(d)
	if err != nil {
		return false
	}
	defer i.mu.Unlock()
	return i.commandReviewEnabled() && x.CWD == i.cfg.Workspace && bindingAllowsSession(i, x)
}

// SetPermissions changes the approval mode for this binding.
func (m *Manager) SetPermissions(ctx context.Context, id string, revision int64, approval string) (any, error) {
	return m.UpdatePermissions(ctx, id, revision, PermissionUpdate{Approval: approval})
}

func (m *Manager) UpdatePermissions(ctx context.Context, id string, revision int64, update PermissionUpdate) (any, error) {
	i, err := m.get(id)
	if err != nil {
		return nil, err
	}
	i.op.Lock()
	defer i.op.Unlock()
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.active != nil {
		return nil, userError("任务正在运行；请先发送 /stop 并等待结束")
	}
	var running bool
	if err = m.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_channel_messages WHERE instance=? AND delivery_mode='' AND status IN ('running','sending'))`, i.id).Scan(&running); err != nil {
		return nil, err
	}
	if running {
		return nil, userError("渠道正在处理消息，请稍后重试")
	}
	if revision != i.revision {
		return nil, userError("channel changed; refresh before saving")
	}
	if err = m.setPermissionsLocked(ctx, i, update, true, "desktop", ""); err != nil {
		return nil, err
	}
	return map[string]any{"saved": true, "revision": i.revision}, nil
}
func (m *Manager) setPermissionsLocked(ctx context.Context, i *instance, update PermissionUpdate, local bool, source, message string) error {
	approval := update.Approval
	if !harness.ValidApproval(approval) && !(local && approval == "" && update.CommandReview != nil) {
		return userError("invalid channel approval")
	}
	if i.auth.Owner == "" || len(i.auth.Secret) == 0 || i.cfg.Workspace == "" {
		return userError("请先绑定本人账号并选择工作目录")
	}
	if !local && approval == harness.ApprovalFullAccess && !fullAccessAuthorized(i.cfg, i.auth) {
		return userError("请先在本机渠道设置中为此绑定授权 Full Access。")
	}
	old := i.cfg
	if update.CommandReview != nil && (!local || !i.supportsCommandReview() || len(i.cfg.LegacyAllowed) != 0) {
		return userError("当前渠道不支持命令审批")
	}
	// Changing the command toggle alone never revokes or creates a grant.
	if approval != "" {
		i.cfg.Approval = approval
	}
	if local && approval != "" {
		// A repeat save must not invalidate schedules. Re-granting after
		// revocation must never reactivate an earlier schedule, even in the same millisecond.
		if approval != harness.ApprovalFullAccess {
			i.cfg.FullAccess = nil
		} else if !fullAccessAuthorized(old, i.auth) {
			i.cfg.FullAccess = &FullAccessGrant{Account: i.auth.Account, Owner: i.auth.Owner, Workspace: i.cfg.Workspace, ID: rand.Text()}
		}
	}
	if update.CommandReview != nil {
		i.cfg.CommandReview = *update.CommandReview
	}
	i.revision++
	tx, err := m.db.BeginTx(ctx, nil)
	if err == nil {
		defer tx.Rollback()
		err = m.persistWith(ctx, tx, i)
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO harness_channel_policy_audit(instance,account,owner,workspace,approval,source,revision,created_ms) VALUES(?,?,?,?,?,?,?,?)`, i.id, i.auth.Account, i.auth.Owner, i.cfg.Workspace, effectiveApproval(i.cfg, i.auth), source, i.revision, time.Now().UnixMilli())
		}
		if err == nil && message != "" {
			_, err = tx.ExecContext(ctx, `UPDATE harness_channel_messages SET status='ready',reply=? WHERE instance=? AND account=? AND id=? AND status='running'`, "权限已设为 "+ApprovalLabel(effectiveApproval(i.cfg, i.auth))+"。新消息使用此策略。请发送 /status 查看旧任务的审批或恢复方式。", i.id, i.auth.Account, message)
		}
		if err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		i.cfg = old
		i.revision--
	}
	return err
}

func controlCommand(text string) bool {
	text = strings.TrimSpace(text)
	return text == "/status" || text == "/stop" || text == "/help" || text == "/permission" || strings.HasPrefix(text, "/permission ")
}

// Scope pins approval memory to an authenticated binding, never to message
// text, a user-provided label, or the interactive desktop session.
func bindingScope(i *instance) string {
	raw, _ := json.Marshal([]any{i.id, i.auth.Account, i.auth.Owner, i.cfg.Workspace, i.cfg.bindingEpoch()})
	return fmt.Sprintf("channel:%s:%x", i.id, sha256.Sum256(raw))
}
func (m *Manager) ApprovalScope(d Dispatch) (string, error) {
	i, err := m.get(d.Instance)
	if err != nil {
		return "", err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.cfg.Enabled || len(i.auth.Secret) == 0 || i.revision != d.Revision || i.auth.Account != d.Account || !allowed(i.cfg, i.auth, d.Sender) || i.cfg.Workspace != d.Workspace {
		return "", harness.ErrPermissionDenied
	}
	if i.auth.Owner != d.Sender {
		return "", harness.ErrPermissionDenied
	}
	return bindingScope(i), nil
}
func bindingAllowsSession(i *instance, x harness.Session) bool {
	mode := effectiveApproval(i.cfg, i.auth)
	return i.cfg.Enabled && i.auth.Owner != "" && len(i.auth.Secret) > 0 && x.PermissionScope() == bindingScope(i) && (x.BotChannel != nil || x.CWD == i.cfg.Workspace) &&
		harness.ValidApproval(x.ApprovalMode) && harness.LimitApproval(x.ApprovalMode, mode) == x.ApprovalMode
}

// Read the persisted policy on the same connection as the effect check.
// Taking the manager lock here would invert the lock order used by updates.
func policyTx(ctx context.Context, tx *sql.Tx, id string) (*instance, error) {
	var cfg, auth []byte
	if err := tx.QueryRowContext(ctx, "SELECT config,auth FROM harness_channels WHERE id=?", id).Scan(&cfg, &auth); err != nil {
		if err == sql.ErrNoRows {
			return nil, harness.ErrPermissionDenied
		}
		return nil, err
	}
	i := &instance{id: id}
	if len(auth) == 0 || json.Unmarshal(cfg, &i.cfg) != nil || !i.cfg.Enabled {
		return nil, harness.ErrPermissionDenied
	}
	plain, err := openCredentials(auth)
	if err != nil || json.Unmarshal(plain, &i.auth) != nil || len(i.auth.Secret) == 0 {
		return nil, harness.ErrPermissionDenied
	}
	return i, nil
}

func CheckScopeTx(ctx context.Context, tx *sql.Tx, x harness.Session) error {
	parts := strings.SplitN(x.PermissionScope(), ":", 3)
	if len(parts) != 3 || parts[0] != "channel" {
		return harness.ErrPermissionDenied
	}
	i, err := policyTx(ctx, tx, parts[1])
	if err != nil {
		return err
	}
	if !bindingAllowsSession(i, x) {
		return harness.ErrPermissionDenied
	}
	if x.BotChannel != nil {
		// Bot follows the topic workspace, pinned by the execution config.
		// The binding still has to belong to the original paired owner.
		var bound bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_bot_channel_bindings
			WHERE instance=? AND account=? AND sender=? AND enabled=1)`, i.id, i.auth.Account, i.auth.Owner).Scan(&bound); err != nil {
			return err
		}
		if !bound {
			return harness.ErrPermissionDenied
		}
	}
	return nil
}

func CheckScheduleTx(ctx context.Context, tx *sql.Tx, source automation.Source) error {
	i, err := policyTx(ctx, tx, source.Kind)
	if err != nil {
		return err
	}
	if !allowsSchedule(i.cfg, i.auth, source, true) {
		return harness.ErrPermissionDenied
	}
	return nil
}
