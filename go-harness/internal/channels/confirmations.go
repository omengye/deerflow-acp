package channels

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// A host-authored offer must be sent before its explicit code can be used.
// A bare /approve must never pick up a shell command.
const commandCodePrefix = "C-"

// Codes contain no spaces. Match complete tokens in the host's offer, never
// in reply text (which may contain model output).
const containsCommandOfferSQL = `instr(' ' || offered_confirmation || ' ', ' ' || ? || ' ') > 0`

func IsCommandTool(name string) bool { return name == "execute" || name == "bash" }

// Check the whole offer at send time, including replies recovered on restart.
// A truncated reply must not create a delivery receipt for an invisible code.
func (m *Manager) validCommandOffers(ctx context.Context, d Dispatch, session, offered, reply string) (bool, error) {
	codes := strings.Fields(offered)
	lines := "\n" + reply + "\n"
	for _, code := range codes {
		if !strings.HasPrefix(code, commandCodePrefix) || !strings.Contains(lines, "\n/approve "+code+"\n") {
			return false, nil
		}
	}
	raw, err := json.Marshal(codes)
	if err != nil {
		return false, err
	}
	var count int
	err = m.db.QueryRowContext(ctx, `SELECT count(*) FROM harness_channel_confirmations
WHERE code IN (SELECT value FROM json_each(?)) AND scope=? AND session_id=? AND policy_revision=?
 AND expires_ms>? AND used=0 AND decision=''`, string(raw), d.scope(), session, d.Revision, time.Now().UnixMilli()).Scan(&count)
	return count == len(codes) && count != 0, err
}

func commandDecision(text string) (verb, code string, ok bool) {
	words := strings.Fields(text)
	if len(words) != 2 || (words[0] != "/approve" && words[0] != "/deny") || !strings.HasPrefix(words[1], commandCodePrefix) {
		return "", "", false
	}
	return words[0], words[1], true
}

// Bind a standalone approval to an already delivered offer at inbox admission.
// Queued messages and redeliveries must never pick up a later checkpoint's code.
func bindApprovalShortcut(ctx context.Context, tx *sql.Tx, d Dispatch, text string, createdMS int64) (string, error) {
	command := strings.TrimSpace(text)
	if verb, code, ok := commandDecision(command); ok {
		var delivered bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_channel_messages
WHERE instance=? AND account=? AND conversation=? AND sender=? AND workspace=? AND `+containsCommandOfferSQL+`
 AND status='sent' AND confirmation_sent_ms>0 AND (?=0 OR confirmation_sent_ms<=?))`,
			d.Instance, d.Account, d.Conversation, d.Sender, d.Workspace, code, createdMS, createdMS).Scan(&delivered)
		if err != nil || !delivered {
			return verb, err // never rebind this queued message to a later offer
		}
		return command, nil
	}
	if command != "/approve" && command != "/deny" {
		return text, nil
	}
	var code string
	err := tx.QueryRowContext(ctx, `SELECT c.code FROM harness_channel_threads t
JOIN harness_channel_messages m USING(instance,account,conversation,sender,workspace,session_id)
JOIN harness_channel_confirmations c ON c.code=m.offered_confirmation
WHERE t.instance=? AND t.account=? AND t.conversation=? AND t.sender=? AND t.workspace=?
 AND m.status='sent' AND m.confirmation_sent_ms>0 AND (?=0 OR m.confirmation_sent_ms<=?) AND c.code NOT LIKE 'C-%'
 AND c.scope=? AND c.session_id=t.session_id AND c.policy_revision=? AND c.used=0 AND c.decision='' AND c.expires_ms>?
ORDER BY m.confirmation_sent_ms DESC,m.rowid DESC LIMIT 1`,
		d.Instance, d.Account, d.Conversation, d.Sender, d.Workspace, createdMS, createdMS,
		d.scope(), d.Revision, time.Now().UnixMilli()).Scan(&code)
	if errors.Is(err, sql.ErrNoRows) {
		return command, nil
	}
	if err != nil {
		return "", err
	}
	return command + " " + code, nil
}

func (m *Manager) checkDispatch(d Dispatch) (*instance, error) {
	i, err := m.get(d.Instance)
	if err != nil {
		return nil, err
	}
	i.mu.Lock()
	if !i.cfg.Enabled || i.auth.Account != d.Account || i.auth.Owner != d.Sender || i.cfg.Workspace != d.Workspace || len(i.auth.Secret) == 0 || i.revision != d.Revision {
		i.mu.Unlock()
		return nil, userError("渠道授权已变化，请重新发送 /status")
	}
	return i, nil // caller releases mu after its transaction
}

func (m *Manager) HasDecision(ctx context.Context, d Dispatch, state harness.ExecutionState, p harness.ExecutionInteraction) (bool, error) {
	var decided bool
	err := m.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_channel_confirmations WHERE scope=? AND session_id=? AND run_id=? AND execution_version=? AND intent_id=? AND intent_version=? AND digest=? AND config_version=? AND policy_revision=? AND expires_ms>? AND used=0 AND decision IN ('allow_once','reject_once'))`, d.scope(), state.SessionID, state.RunID, state.Version, p.ID, p.Version, p.ArgumentsDigest, p.ConfigVersion, d.Revision, time.Now().UnixMilli()).Scan(&decided)
	return decided, err
}

func (m *Manager) Confirmation(ctx context.Context, d Dispatch, state harness.ExecutionState, p harness.ExecutionInteraction) (string, error) {
	i, err := m.checkDispatch(d)
	if err != nil {
		return "", err
	}
	defer i.mu.Unlock()
	var code string
	now := time.Now().UnixMilli()
	if IsCommandTool(p.ToolName) && !i.commandReviewEnabled() {
		return "", harness.ErrPermissionDenied
	}
	decided, err := m.HasDecision(ctx, d, state, p)
	if err != nil {
		return "", err
	}
	if decided {
		return "", nil
	}
	err = m.db.QueryRowContext(ctx, `SELECT code FROM harness_channel_confirmations WHERE scope=? AND session_id=? AND run_id=? AND execution_version=? AND intent_id=? AND intent_version=? AND digest=? AND config_version=? AND policy_revision=? AND expires_ms>? AND used=0 AND decision=''`, d.scope(), state.SessionID, state.RunID, state.Version, p.ID, p.Version, p.ArgumentsDigest, p.ConfigVersion, d.Revision, now).Scan(&code)
	if err == nil {
		return code, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	code = rand.Text()[:12]
	if IsCommandTool(p.ToolName) {
		code = commandCodePrefix + code
	}
	_, err = m.db.ExecContext(ctx, `INSERT INTO harness_channel_confirmations(code,scope,session_id,run_id,execution_version,intent_id,intent_version,digest,config_version,policy_revision,expires_ms) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, code, d.scope(), state.SessionID, state.RunID, state.Version, p.ID, p.Version, p.ArgumentsDigest, p.ConfigVersion, d.Revision, time.Now().Add(10*time.Minute).UnixMilli())
	return code, err
}
func (m *Manager) Decide(ctx context.Context, d Dispatch, state harness.ExecutionState, code string, decision harness.PermissionDecision) error {
	if decision != harness.AllowOnce && decision != harness.RejectOnce {
		return harness.ErrInvalidInput
	}
	i, err := m.checkDispatch(d)
	if err != nil {
		return err
	}
	defer i.mu.Unlock()
	if strings.HasPrefix(code, commandCodePrefix) {
		var delivered bool
		err := m.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_channel_messages WHERE instance=? AND account=? AND conversation=? AND sender=? AND workspace=? AND session_id=? AND `+containsCommandOfferSQL+` AND status='sent' AND confirmation_sent_ms>0)`, d.Instance, d.Account, d.Conversation, d.Sender, d.Workspace, state.SessionID, code).Scan(&delivered)
		if err != nil {
			return err
		}
		if !delivered || !i.commandReviewEnabled() {
			return userError("命令审批不可用或确认码未送达，请发送 /status 查看。")
		}
	}
	r, err := m.db.ExecContext(ctx, `UPDATE harness_channel_confirmations SET decision=? WHERE code=? AND scope=? AND session_id=? AND run_id=? AND execution_version=? AND policy_revision=? AND used=0 AND decision='' AND expires_ms>?`, decision, code, d.scope(), state.SessionID, state.RunID, state.Version, d.Revision, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n != 1 {
		return userError("确认码无效、已使用或已过期。请发送 /status 获取当前任务确认码。")
	}
	return err
}

// TakeDecisions consumes only a complete matching set before any resume effect.
// A crash never reuses confirmation authority; /status can issue fresh codes.
func (m *Manager) TakeDecisions(ctx context.Context, d Dispatch, state harness.ExecutionState, required []harness.ExecutionInteraction) (map[string]harness.PermissionDecision, bool, error) {
	i, err := m.checkDispatch(d)
	if err != nil {
		return nil, false, err
	}
	defer i.mu.Unlock()
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	result := map[string]harness.PermissionDecision{}
	codes := []string{}
	for _, p := range required {
		if IsCommandTool(p.ToolName) && !i.commandReviewEnabled() {
			return nil, false, nil
		}
		var code string
		var decision harness.PermissionDecision
		err = tx.QueryRowContext(ctx, `SELECT code,decision FROM harness_channel_confirmations WHERE scope=? AND session_id=? AND run_id=? AND execution_version=? AND intent_id=? AND intent_version=? AND digest=? AND config_version=? AND policy_revision=? AND expires_ms>? AND used=0 AND decision IN ('allow_once','reject_once') ORDER BY rowid DESC LIMIT 1`, d.scope(), state.SessionID, state.RunID, state.Version, p.ID, p.Version, p.ArgumentsDigest, p.ConfigVersion, d.Revision, time.Now().UnixMilli()).Scan(&code, &decision)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if IsCommandTool(p.ToolName) != strings.HasPrefix(code, commandCodePrefix) {
			return nil, false, harness.ErrExecutionConflict
		}
		result[p.ID] = decision
		codes = append(codes, code)
	}
	for _, code := range codes {
		if _, err = tx.ExecContext(ctx, `UPDATE harness_channel_confirmations SET used=1 WHERE code=? AND used=0`, code); err != nil {
			return nil, false, err
		}
	}
	err = tx.Commit()
	return result, err == nil, err
}
