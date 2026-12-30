// Package channels owns trusted plugin lifecycles and durable channel admission.
package channels

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
	"github.com/omengye/deerflow-acp/go-harness/internal/wechat"
)

type Config struct {
	CommandReview bool              `json:"command_review,omitempty"`
	Enabled       bool              `json:"enabled"`
	Workspace     string            `json:"workspace"`
	Options       map[string]string `json:"options,omitempty"`
	Approval      string            `json:"approval,omitempty"`
	FullAccess    *FullAccessGrant  `json:"full_access,omitempty"`
	// Feishu compares the platform's message creation time with this durable
	// boundary so a redelivery cannot cross a binding or workspace change.
	ActiveSinceMS int64 `json:"active_since_ms,omitempty"`
	// BindingEpoch tracks durable binding/workspace authorization changes for
	// scheduled notifications without advancing on simple enable/disable toggles.
	BindingEpoch int64 `json:"binding_epoch,omitempty"`
	// Legacy policy is preserved on migration, but never editable by plugins.
	LegacyAllowed []string `json:"legacy_allowed,omitempty"`
}

func (c Config) bindingEpoch() int64 {
	if c.BindingEpoch > 0 {
		return c.BindingEpoch
	}
	return c.ActiveSinceMS
}

type Runner func(context.Context, string, string, string, string, func(string) error) (automation.Outcome, error)
type instance struct {
	op              sync.Mutex
	mu              sync.Mutex
	id              string
	manifest        Manifest
	cfg             Config
	revision        int64
	auth            channelproto.Auth
	cursor          string
	proc            transport
	cancel          context.CancelFunc
	done            chan struct{}
	login           string
	pairCode        string
	pairExpires     time.Time
	connected       bool
	lastSuccess     time.Time
	lastError       string
	active          *activeDispatch
	poller          *channelPoller
	wake            chan struct{}
	clockOffsetMS   int64
	clockCalibrated bool
}

func (m *Manager) updateClockOffsetLocked(i *instance, serverTimeMS int64) {
	if serverTimeMS > 0 {
		i.clockOffsetMS = serverTimeMS - time.Now().UnixMilli()
		i.clockCalibrated = true
	}
}

func feishuNowMS(i *instance) int64 {
	return time.Now().UnixMilli() + i.clockOffsetMS
}

type Manager struct {
	db     *sql.DB
	run    Runner
	mu     sync.Mutex
	items  map[string]*instance
	closed bool
	start  func(context.Context, Manifest) (transport, channelproto.Descriptor, error)
	// ResolveAttachment authorizes a durable asset for this session/workspace and
	// returns its verified local snapshot. Set before starting workers.
	ResolveAttachment func(context.Context, string, string, harness.AssetRef) (string, error)
	// Continue inspects an already accepted run. A nil outcome is still pending.
	Continue func(context.Context, Dispatch, TaskWait) (*automation.Outcome, error)
	// ResolveBotTarget optionally maps an authenticated private owner chat onto
	// the Bot home topic instead of an isolated channel thread.
	ResolveBotTarget func(context.Context, string, string, string) (BotTarget, error)
	// BotBindingStatus optionally returns read-only Bot bridge status metadata
	// for channel.status responses.
	BotBindingStatus func(context.Context, string, string, string) map[string]any
}

func New(ctx context.Context, db *sql.DB, run Runner) (*Manager, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS harness_channels(id TEXT PRIMARY KEY,manifest BLOB NOT NULL,config BLOB NOT NULL,revision INTEGER NOT NULL,auth BLOB,cursor TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS harness_channel_messages(instance TEXT NOT NULL,account TEXT NOT NULL,id TEXT NOT NULL,conversation TEXT NOT NULL,sender TEXT NOT NULL,context TEXT NOT NULL,text TEXT NOT NULL,status TEXT NOT NULL,reply TEXT NOT NULL DEFAULT '',session_id TEXT NOT NULL DEFAULT '',client_id TEXT NOT NULL,workspace TEXT NOT NULL,created_ms INTEGER NOT NULL,history_deleted INTEGER NOT NULL DEFAULT 0,binding_since_ms INTEGER NOT NULL DEFAULT 0,offered_confirmation TEXT NOT NULL DEFAULT '',confirmation_sent_ms INTEGER NOT NULL DEFAULT 0,attachments TEXT NOT NULL DEFAULT '',PRIMARY KEY(instance,account,id));
CREATE INDEX IF NOT EXISTS harness_channel_pending ON harness_channel_messages(instance,status,created_ms);
CREATE INDEX IF NOT EXISTS harness_channel_message_id ON harness_channel_messages(id);
CREATE INDEX IF NOT EXISTS harness_channel_session_messages ON harness_channel_messages(instance,account,session_id,created_ms);
CREATE TABLE IF NOT EXISTS harness_channel_runs(instance TEXT NOT NULL,account TEXT NOT NULL,id TEXT NOT NULL,session_id TEXT NOT NULL,run_id TEXT NOT NULL,next_check_ms INTEGER NOT NULL DEFAULT 0,notice TEXT NOT NULL DEFAULT '',stop_requested INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(instance,account,id));
CREATE INDEX IF NOT EXISTS harness_channel_run_id ON harness_channel_runs(run_id);
CREATE TABLE IF NOT EXISTS harness_channel_images(instance TEXT NOT NULL,account TEXT NOT NULL,id TEXT NOT NULL,position INTEGER NOT NULL,asset BLOB NOT NULL,status TEXT NOT NULL DEFAULT 'pending',PRIMARY KEY(instance,account,id,position));
CREATE TABLE IF NOT EXISTS harness_channel_threads(instance TEXT NOT NULL,account TEXT NOT NULL,conversation TEXT NOT NULL,sender TEXT NOT NULL,workspace TEXT NOT NULL,session_id TEXT NOT NULL,PRIMARY KEY(instance,account,conversation,sender,workspace));
CREATE TABLE IF NOT EXISTS harness_channel_admissions(instance TEXT NOT NULL,account TEXT NOT NULL,id TEXT NOT NULL,approval TEXT NOT NULL,PRIMARY KEY(instance,account,id));
CREATE TABLE IF NOT EXISTS harness_channel_receipts(instance TEXT NOT NULL,account TEXT NOT NULL,id TEXT NOT NULL,client_id TEXT NOT NULL,status TEXT NOT NULL,PRIMARY KEY(instance,account,id));
CREATE INDEX IF NOT EXISTS harness_channel_receipts_pending ON harness_channel_receipts(instance,account,status);
CREATE TABLE IF NOT EXISTS harness_channel_confirmations(code TEXT PRIMARY KEY,scope TEXT NOT NULL,session_id TEXT NOT NULL,run_id TEXT NOT NULL,execution_version INTEGER NOT NULL,intent_id TEXT NOT NULL,intent_version INTEGER NOT NULL,digest TEXT NOT NULL,config_version INTEGER NOT NULL,policy_revision INTEGER NOT NULL,expires_ms INTEGER NOT NULL,decision TEXT NOT NULL DEFAULT '',used INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS harness_channel_policy_audit(id INTEGER PRIMARY KEY,instance TEXT NOT NULL,account TEXT NOT NULL,owner TEXT NOT NULL,workspace TEXT NOT NULL,approval TEXT NOT NULL,source TEXT NOT NULL,revision INTEGER NOT NULL,created_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS harness_channel_feishu_receivers(instance TEXT PRIMARY KEY,account TEXT NOT NULL UNIQUE);
UPDATE harness_channel_images SET status='unknown' WHERE status='sending';`)
	if err != nil {
		return nil, err
	}
	var historyFlag, bindingStamp, confirmationOffer bool
	if err = tx.QueryRowContext(ctx, `SELECT MAX(name='history_deleted'), MAX(name='binding_since_ms'), MAX(name='offered_confirmation') FROM pragma_table_info('harness_channel_messages')`).Scan(&historyFlag, &bindingStamp, &confirmationOffer); err != nil {
		return nil, err
	}
	if !historyFlag {
		if _, err = tx.ExecContext(ctx, `ALTER TABLE harness_channel_messages ADD COLUMN history_deleted INTEGER NOT NULL DEFAULT 0`); err != nil {
			return nil, err
		}
	}
	if !bindingStamp {
		if _, err = tx.ExecContext(ctx, `ALTER TABLE harness_channel_messages ADD COLUMN binding_since_ms INTEGER NOT NULL DEFAULT 0`); err != nil {
			return nil, err
		}
	}
	if !confirmationOffer {
		if _, err = tx.ExecContext(ctx, `ALTER TABLE harness_channel_messages ADD COLUMN offered_confirmation TEXT NOT NULL DEFAULT '';
ALTER TABLE harness_channel_messages ADD COLUMN confirmation_sent_ms INTEGER NOT NULL DEFAULT 0`); err != nil {
			return nil, err
		}
	}
	var retryColumns, attachmentColumn bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('harness_channel_messages') WHERE name='retry_at_ms'), EXISTS(SELECT 1 FROM pragma_table_info('harness_channel_messages') WHERE name='attachments')`).Scan(&retryColumns, &attachmentColumn); err != nil {
		return nil, err
	}
	if !retryColumns {
		// Scheduled notifications that a provider explicitly refused for rate
		// limiting are known to be unsent and may be retried with backoff.
		if _, err = tx.ExecContext(ctx, `ALTER TABLE harness_channel_messages ADD COLUMN delivery_attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE harness_channel_messages ADD COLUMN retry_at_ms INTEGER NOT NULL DEFAULT 0`); err != nil {
			return nil, err
		}
	}
	if !attachmentColumn {
		if _, err = tx.ExecContext(ctx, `ALTER TABLE harness_channel_messages ADD COLUMN attachments TEXT NOT NULL DEFAULT ''`); err != nil {
			return nil, err
		}
	}
	if err = migrateMessageKind(ctx, tx); err != nil {
		return nil, err
	}
	if err = migrateBotBridged(ctx, tx); err != nil {
		return nil, err
	}
	if err = migrateOutbox(ctx, tx); err != nil {
		return nil, err
	}
	// Worker-owned sends interrupted by shutdown are ambiguous. Pull sends are
	// owned by an external adapter that may still acknowledge them.
	if _, err = tx.ExecContext(ctx, `UPDATE harness_channel_messages AS m SET status='waiting_task' WHERE status='running' AND EXISTS(SELECT 1 FROM harness_channel_runs r WHERE r.instance=m.instance AND r.account=m.account AND r.id=m.id AND r.session_id=m.session_id);
UPDATE harness_channel_messages SET status='unknown' WHERE status IN ('running','sending') AND delivery_mode=''`); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	m := &Manager{db: db, run: run, items: map[string]*instance{}, start: startProcess}
	rows, err := db.QueryContext(ctx, `SELECT id,manifest,config,revision,auth,cursor FROM harness_channels`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		i := &instance{}
		var manifest, cfg, auth []byte
		if err = rows.Scan(&i.id, &manifest, &cfg, &i.revision, &auth, &i.cursor); err != nil {
			return nil, err
		}
		if json.Unmarshal(manifest, &i.manifest) != nil || json.Unmarshal(cfg, &i.cfg) != nil {
			return nil, userError("invalid stored channel configuration")
		}
		if len(auth) > 0 {
			plain, e := openCredentials(auth)
			if e != nil || json.Unmarshal(plain, &i.auth) != nil {
				i.lastError = "Credentials unavailable; sign in again"
				i.auth = channelproto.Auth{}
			}
		}
		m.items[i.id] = i
	}
	return m, rows.Err()
}
func (m *Manager) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	for _, i := range m.items {
		m.startWorker(i)
	}
}
func (m *Manager) Stop() {
	m.mu.Lock()
	m.closed = true
	items := make([]*instance, 0, len(m.items))
	for _, i := range m.items {
		items = append(items, i)
	}
	m.mu.Unlock()
	for _, i := range items {
		i.op.Lock()
		i.mu.Lock()
		if i.cancel != nil {
			i.cancel()
		}
		i.mu.Unlock()
		i.op.Unlock()
	}
}
func (m *Manager) Close() {
	m.Stop()
	for _, i := range m.instances() {
		i.op.Lock()
		m.stopWorker(i)
		i.op.Unlock()
	}
}
func (m *Manager) instances() []*instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*instance, 0, len(m.items))
	for _, i := range m.items {
		out = append(out, i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].id < out[b].id })
	return out
}
func (m *Manager) get(id string) (*instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, userError("channels stopped")
	}
	i := m.items[id]
	if i == nil {
		return nil, userError("channel not installed")
	}
	return i, nil
}
func (m *Manager) available() bool { m.mu.Lock(); defer m.mu.Unlock(); return !m.closed }

// Bundled binaries are discovered only beside the host executable, never in cwd/PATH.
func (m *Manager) EnsureBundled(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return m.ensureBundledIn(ctx, filepath.Dir(exe))
}

func (m *Manager) ensureBundledIn(ctx context.Context, dir string) error {
	// Registration of the bundled transport must not make an unrelated desktop
	// startup depend on a plugin process. Validate/handshake on first use instead.
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range []channelproto.Descriptor{wechat.Descriptor(), channelproto.FeishuDescriptor()} {
		if m.items[d.ID] != nil {
			continue
		}
		path := filepath.Join(dir, "deerflow-channel-"+d.ID)
		if runtime.GOOS == "windows" {
			path += ".exe"
		}
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		manifest := Manifest{ID: d.ID, Command: path, SHA256: hex.EncodeToString(h.Sum(nil)), Descriptor: d}
		i := &instance{id: d.ID, manifest: manifest, revision: 1, cfg: Config{Options: map[string]string{}}}
		if err = m.persist(ctx, i); err != nil {
			return err
		}
		m.items[i.id] = i
	}
	return nil
}
func (m *Manager) Install(ctx context.Context, id string, manifest Manifest) (any, error) {
	manifest.Previous = nil
	if !validID(id) {
		return nil, userError("invalid channel instance ID")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, userError("channels stopped")
	}
	if len(m.items) >= 32 {
		return nil, userError("channel instance limit reached")
	}
	if m.items[id] != nil {
		return nil, userError("channel already installed")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, d, err := m.start(ctx, manifest)
	if err != nil {
		return nil, err
	}
	p.Close()
	manifest.Descriptor = d
	i := &instance{id: id, manifest: manifest, revision: 1, cfg: Config{Options: map[string]string{}}}
	if err = m.persist(ctx, i); err != nil {
		return nil, err
	}
	m.items[id] = i
	return map[string]any{"id": id, "descriptor": d}, nil
}
func (m *Manager) persist(ctx context.Context, i *instance) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = m.persistWith(ctx, tx, i); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *Manager) persistWith(ctx context.Context, db *sql.Tx, i *instance) error {
	// A unique reservation in the same transaction covers login, disable,
	// re-enable and credential loss, even for differently named instances.
	if i.manifest.ID == "feishu" {
		if _, err := db.ExecContext(ctx, `DELETE FROM harness_channel_feishu_receivers WHERE instance=?`, i.id); err != nil {
			return err
		}
		if i.cfg.Enabled && len(i.auth.Secret) != 0 {
			result, err := db.ExecContext(ctx, `INSERT INTO harness_channel_feishu_receivers(instance,account) VALUES(?,?) ON CONFLICT(account) DO NOTHING`, i.id, i.auth.Account)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return userError("此飞书应用已由另一个渠道实例接收，请先停用该实例。")
			}
		}
	}
	manifest, err := json.Marshal(i.manifest)
	if err != nil {
		return err
	}
	cfg, err := json.Marshal(i.cfg)
	if err != nil {
		return err
	}
	var auth []byte
	if len(i.auth.Secret) > 0 {
		plain, e := json.Marshal(i.auth)
		if e != nil {
			return e
		}
		auth, err = sealCredentials(plain)
		if err != nil {
			return err
		}
	}
	_, err = db.ExecContext(ctx, `INSERT INTO harness_channels(id,manifest,config,revision,auth,cursor) VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET manifest=excluded.manifest,config=excluded.config,revision=excluded.revision,auth=excluded.auth,cursor=excluded.cursor`, i.id, manifest, cfg, i.revision, auth, i.cursor)
	return err
}
func (m *Manager) List(ctx context.Context) (any, error) {
	out := []any{}
	for _, i := range m.instances() {
		v, err := m.status(ctx, i)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return map[string]any{"channels": out, "protocol": channelproto.Version}, nil
}
func (m *Manager) Status(ctx context.Context, id string) (any, error) {
	i, err := m.get(id)
	if err != nil {
		return nil, err
	}
	return m.status(ctx, i)
}
func (m *Manager) status(ctx context.Context, i *instance) (any, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	var queued, unknown int
	if err := m.db.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN status IN ('queued','ready','waiting_task') THEN 1 END),COUNT(CASE WHEN status='unknown' THEN 1 END) FROM harness_channel_messages WHERE instance=? AND account=? AND delivery_mode=''`, i.id, i.auth.Account).Scan(&queued, &unknown); err != nil {
		return nil, err
	}
	phase := "disabled"
	if i.cfg.Enabled {
		phase = "login_required"
		if len(i.auth.Secret) > 0 {
			phase = "connecting"
			if i.auth.Owner == "" && len(i.cfg.LegacyAllowed) == 0 {
				phase = "binding_required"
			}
			if i.connected && (i.auth.Owner != "" || len(i.cfg.LegacyAllowed) > 0) {
				phase = "connected"
			}
			if i.lastError != "" {
				phase = "error"
			}
		}
	}
	if i.login != "" {
		phase = "login_pending"
	}
	options := map[string]string{}
	for k, v := range i.cfg.Options {
		options[k] = v
	}
	for _, f := range i.manifest.Descriptor.Fields {
		if f.Login {
			continue
		}
		if f.Secret && options[f.Key] != "" {
			options[f.Key] = "__REDACTED__"
		}
	}
	authenticated := len(i.auth.Secret) > 0
	approval := effectiveApproval(i.cfg, i.auth)
	bound := authenticated && (i.auth.Owner != "" || len(i.cfg.LegacyAllowed) > 0)
	status := map[string]any{"id": i.id, "descriptor": i.manifest.Descriptor, "enabled": i.cfg.Enabled, "workspace": i.cfg.Workspace, "options": options, "revision": i.revision, "authenticated": authenticated, "bound": bound, "connected": i.cfg.Enabled && i.connected, "account": i.auth.Account, "owner": i.auth.Owner, "phase": phase, "last_success": i.lastSuccess, "error": i.lastError, "queued": queued, "unknown": unknown, "legacy_policy": len(i.cfg.LegacyAllowed) > 0, "permissions": ApprovalLabel(approval), "approval": approval, "full_access_authorized": fullAccessAuthorized(i.cfg, i.auth)}
	if i.supportsCommandReview() {
		status["command_review"] = i.cfg.CommandReview
	}
	if m.BotBindingStatus != nil && bound && i.auth.Owner != "" {
		if bridge := m.BotBindingStatus(ctx, i.id, i.auth.Account, i.auth.Owner); bridge != nil {
			status["bot_binding"] = bridge
		}
	}
	return status, nil
}
func (m *Manager) Configure(ctx context.Context, id string, revision int64, workspace string, options map[string]string, enabled bool) (any, error) {
	i, err := m.get(id)
	if err != nil {
		return nil, err
	}
	i.op.Lock()
	defer i.op.Unlock()
	if !m.available() {
		return nil, userError("channels stopped")
	}
	if enabled && workspace != "" {
		workspace, err = session.NormalizeWorkspace(workspace)
		if err != nil {
			return nil, userError("choose an existing workspace directory")
		}
	}
	if enabled && workspace == "" {
		return nil, userError("workspace is required")
	}
	i.mu.Lock()
	if revision != i.revision {
		i.mu.Unlock()
		return nil, userError("channel changed; refresh before saving")
	}
	cfg := i.cfg
	descriptor := i.manifest.Descriptor
	oldWorkspace := cfg.Workspace
	i.mu.Unlock()
	if options == nil {
		options = cfg.Options
	}
	if descriptor.IndependentFeedback {
		if err := validateFeedbackOptions(options); err != nil {
			return nil, err
		}
	}
	next := map[string]string{}
	for _, f := range descriptor.Fields {
		if f.Login {
			continue
		}
		v := options[f.Key]
		if v == "__REDACTED__" {
			v = cfg.Options[f.Key]
		}
		if len(v) > 8192 || strings.ContainsRune(v, 0) || enabled && f.Required && v == "" {
			return nil, userError("invalid or missing plugin setting")
		}
		if f.Secret && v != "" {
			return nil, userError("secret plugin settings must use the login flow")
		}
		next[f.Key] = v
	}
	for k := range options {
		found := false
		for _, f := range descriptor.Fields {
			found = found || (k == f.Key && !f.Login)
		}
		if !found {
			return nil, userError("unknown plugin setting")
		}
	}
	m.stopWorker(i)
	i.mu.Lock()
	defer i.mu.Unlock()
	previous := i.cfg
	i.cfg.Enabled = enabled
	i.cfg.Workspace = workspace
	if i.manifest.ID == "feishu" && (oldWorkspace != workspace || !previous.Enabled && enabled) {
		nowMS := feishuNowMS(i) + 1
		if i.clockCalibrated {
			i.cfg.ActiveSinceMS = nowMS
		} else {
			i.cfg.ActiveSinceMS = max(i.cfg.ActiveSinceMS+1, nowMS)
		}
		if oldWorkspace != workspace {
			i.cfg.BindingEpoch = max(i.cfg.bindingEpoch()+1, nowMS)
		}
	}
	if oldWorkspace != workspace {
		resetApproval(&i.cfg)
	}
	i.cfg.Options = next
	i.revision++
	tx, err := m.db.BeginTx(ctx, nil)
	if err == nil {
		err = m.persistWith(ctx, tx, i)
		if err == nil && (!enabled || oldWorkspace != workspace) {
			_, err = tx.ExecContext(ctx, `UPDATE harness_channel_messages SET status='unknown' WHERE instance=? AND delivery_mode='' AND status IN ('queued','ready','running','sending','waiting_task')`, id)
		}
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	if err != nil {
		i.cfg = previous
		i.revision--
		m.startWorkerLocked(i)
		return nil, err
	}
	i.login = ""
	i.pairCode = ""
	i.lastError = ""
	m.startWorkerLocked(i)
	return map[string]any{"saved": true, "revision": i.revision}, nil
}
func (m *Manager) ensureProcess(ctx context.Context, i *instance) error {
	if i.proc != nil {
		return nil
	}
	p, d, err := m.start(ctx, i.manifest)
	if err != nil {
		return err
	}
	i.proc = p
	i.manifest.Descriptor = d
	return nil
}
func (m *Manager) startWorker(i *instance) { i.mu.Lock(); defer i.mu.Unlock(); m.startWorkerLocked(i) }
func (m *Manager) startWorkerLocked(i *instance) {
	if i.cancel != nil || !i.cfg.Enabled || len(i.auth.Secret) == 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	i.cancel = cancel
	i.wake = make(chan struct{}, 1)
	i.done = make(chan struct{})
	done := i.done
	go func() {
		defer close(done)
		defer m.joinActive(i)
		defer m.stopPoller(i)
		for {
			if ctx.Err() != nil {
				return
			}
			err := m.workerStep(ctx, i)
			if ctx.Err() != nil {
				return
			}
			delay := time.Second
			if err != nil {
				m.workerError(i, err)
				delay = 10 * time.Second
			}
			i.mu.Lock()
			wake := i.wake
			i.mu.Unlock()
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-wake:
				timer.Stop()
			case <-timer.C:
			}
		}
	}()
}
func (m *Manager) stopWorker(i *instance) {
	i.mu.Lock()
	cancel, done := i.cancel, i.done
	if cancel != nil {
		cancel()
	}
	i.mu.Unlock()
	if done != nil {
		<-done
	}
	m.stopPoller(i)
	i.mu.Lock()
	defer i.mu.Unlock()
	i.cancel = nil
	i.done = nil
	i.connected = false
	if i.proc != nil {
		i.proc.Close()
		i.proc = nil
	}
}
func (m *Manager) Login(ctx context.Context, id, operation, loginID, verify string) (any, error) {
	return m.LoginWithFields(ctx, id, operation, loginID, verify, nil)
}
func (m *Manager) LoginWithFields(ctx context.Context, id, operation, loginID, verify string, fields map[string]string) (any, error) {
	i, err := m.get(id)
	if err != nil {
		return nil, err
	}
	i.op.Lock()
	defer i.op.Unlock()
	if !m.available() {
		return nil, userError("channels stopped")
	}
	if operation != "login.start" && operation != "login.poll" && operation != "login.cancel" && operation != "logout" {
		return nil, userError("unsupported login operation")
	}
	i.mu.Lock()
	if operation == "login.cancel" && i.login == "" && i.pairCode == "" {
		i.mu.Unlock()
		return map[string]bool{"cancelled": true}, nil
	}
	for key, value := range fields {
		found := false
		for _, f := range i.manifest.Descriptor.Fields {
			found = found || (f.Key == key && f.Login)
		}
		if !found || len(value) > 8192 || strings.ContainsRune(value, 0) {
			i.mu.Unlock()
			return nil, userError("invalid login field")
		}
	}
	if operation == "login.start" {
		for _, f := range i.manifest.Descriptor.Fields {
			if f.Login && f.Required && fields[f.Key] == "" {
				i.mu.Unlock()
				return nil, userError("required login field is missing")
			}
		}
	}
	i.mu.Unlock()
	if operation == "login.start" || operation == "logout" || operation == "login.cancel" {
		m.stopWorker(i)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if operation == "logout" {
		oldAuth, oldCfg, oldCursor := i.auth, i.cfg, i.cursor
		i.auth = channelproto.Auth{}
		i.cursor = ""
		i.login = ""
		i.pairCode = ""
		i.cfg.Enabled = false
		i.cfg.LegacyAllowed = nil
		resetApproval(&i.cfg)
		i.revision++
		tx, e := m.db.BeginTx(ctx, nil)
		if e != nil {
			i.auth, i.cfg, i.cursor = oldAuth, oldCfg, oldCursor
			i.revision--
			return nil, e
		}
		err = m.persistWith(ctx, tx, i)
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE harness_channel_messages SET status='unknown' WHERE instance=? AND delivery_mode='' AND status IN ('queued','ready','running','sending','waiting_task')`, id)
		}
		if err == nil && id == "wechat" {
			var legacy bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_wechat_auth')`).Scan(&legacy)
			if err == nil && legacy {
				_, err = tx.ExecContext(ctx, `DELETE FROM harness_wechat_auth`)
			}
		}
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
		if err != nil {
			i.auth, i.cfg, i.cursor = oldAuth, oldCfg, oldCursor
			i.revision--
			i.lastError = "Logout could not be saved; retry"
		}
		return map[string]bool{"logged_out": true}, err
	}
	if operation == "login.cancel" {
		i.login = ""
		i.pairCode = ""
		m.startWorkerLocked(i)
		return map[string]bool{"cancelled": true}, nil
	}
	if operation == "login.start" {
		i.login = ""
		i.pairCode = ""
		if i.manifest.ID != "feishu" {
			_, err = m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='unknown' WHERE instance=? AND delivery_mode='' AND status IN ('queued','ready','running','sending','waiting_task')`, id)
			if err != nil {
				return nil, err
			}
		}
	}
	if operation == "login.poll" && (loginID == "" || i.login != loginID) {
		return nil, userError("login attempt expired; start again")
	}
	if err = m.ensureProcess(ctx, i); err != nil {
		i.lastError = "Plugin unavailable; check its registered path and checksum"
		m.startWorkerLocked(i)
		return nil, err
	}
	var v channelproto.Login
	if err = i.proc.Call(ctx, operation, map[string]any{"id": loginID, "verify_code": verify, "options": i.cfg.Options, "fields": fields}, &v); err != nil {
		i.proc.Close()
		i.proc = nil
		i.login = ""
		m.startWorkerLocked(i)
		if diagnostic := providerDiagnostic(err); diagnostic != "" {
			i.lastError = diagnostic
			return nil, userError(diagnostic)
		}
		return nil, err
	}
	if operation == "login.start" && v.State != "confirmed" {
		if v.ID == "" || len(v.ID) > 256 || len(v.QR) > 4096 || v.ExpiresIn < 1 || v.ExpiresIn > 600 {
			m.startWorkerLocked(i)
			return nil, userError("invalid login challenge")
		}
		i.login = v.ID
	}
	if len(v.ID) > 256 || len(v.QR) > 4096 || (v.ID != "" && operation == "login.poll" && v.ID != loginID) {
		i.proc.Close()
		i.proc = nil
		i.login = ""
		m.startWorkerLocked(i)
		return nil, userError("invalid login response")
	}
	switch v.State {
	case "pending", "scanned", "verification_required", "confirmed", "expired", "failed":
	default:
		i.proc.Close()
		i.proc = nil
		i.login = ""
		m.startWorkerLocked(i)
		return nil, userError("unsupported login state")
	}
	if v.ID == "" {
		v.ID = i.login
	}
	if v.State == "confirmed" {
		if v.Auth == nil || v.Auth.Account == "" || len(v.Auth.Account) > 512 || len(v.Auth.Owner) > 512 || len(v.Auth.Secret) == 0 || len(v.Auth.Secret) > 32768 {
			return nil, userError("invalid plugin credentials")
		}
		m.updateClockOffsetLocked(i, v.ServerTimeMS)
		previousAuth, previousCfg, previousCursor := i.auth, i.cfg, i.cursor
		i.auth = *v.Auth
		refresh := i.manifest.ID == "feishu" && previousAuth.Account == i.auth.Account && previousAuth.Owner != ""
		if refresh {
			i.auth.Owner = previousAuth.Owner
		} else if i.manifest.ID == "feishu" {
			nowMS := feishuNowMS(i) + 1
			if v.ServerTimeMS > 0 {
				i.cfg.ActiveSinceMS = nowMS
			} else {
				i.cfg.ActiveSinceMS = max(i.cfg.ActiveSinceMS+1, nowMS)
			}
			i.cfg.BindingEpoch = max(i.cfg.bindingEpoch()+1, nowMS)
		}
		if !refresh && !fullAccessAuthorized(i.cfg, i.auth) {
			resetApproval(&i.cfg)
			i.cfg.BindingEpoch = max(i.cfg.bindingEpoch()+1, time.Now().UnixMilli())
		}
		if !refresh {
			i.cursor = ""
			i.cfg.CommandReview = false
		}
		i.login = ""
		i.cfg.LegacyAllowed = nil
		i.revision++
		i.lastError = ""
		tx, e := m.db.BeginTx(ctx, nil)
		if e != nil {
			i.auth, i.cfg, i.cursor = previousAuth, previousCfg, previousCursor
			i.revision--
			m.startWorkerLocked(i)
			return nil, e
		}
		err = m.persistWith(ctx, tx, i)
		if err == nil && !refresh {
			_, err = tx.ExecContext(ctx, `UPDATE harness_channel_messages SET status='unknown' WHERE instance=? AND delivery_mode='' AND status IN ('queued','ready','running','sending','waiting_task')`, id)
		}
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
		if err != nil {
			i.auth, i.cfg, i.cursor = previousAuth, previousCfg, previousCursor
			i.revision--
			m.startWorkerLocked(i)
			return nil, err
		}
		if i.auth.Owner == "" {
			i.newPairCode()
			v.State = "binding_required"
			v.ExpiresIn = 180
		}
		m.startWorkerLocked(i)
	}
	if v.State == "expired" || v.State == "failed" {
		i.login = ""
		m.startWorkerLocked(i)
	}
	// The unredacted Auth response never crosses the host management boundary.
	return map[string]any{"id": v.ID, "state": v.State, "qrcode_content": v.QR, "expires_in": v.ExpiresIn, "account": i.auth.Account, "owner": i.auth.Owner, "pairing_code": i.pairCode}, nil
}

func (i *instance) newPairCode() {
	i.pairCode = rand.Text()
	i.pairExpires = time.Now().Add(3 * time.Minute)
}

// RefreshPair replaces only an unbound application's local challenge. It
// neither opens another WebSocket nor changes the account's admission state.
func (m *Manager) RefreshPair(ctx context.Context, id string) (any, error) {
	i, err := m.get(id)
	if err != nil {
		return nil, err
	}
	i.op.Lock()
	defer i.op.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !m.available() {
		return nil, userError("channels stopped")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.manifest.ID != "feishu" || !i.cfg.Enabled || len(i.auth.Secret) == 0 || i.auth.Owner != "" {
		return nil, userError("请先在未绑定的飞书渠道验证应用凭据。")
	}
	i.newPairCode()
	return map[string]any{"state": "binding_required", "pairing_code": i.pairCode, "account": i.auth.Account, "expires_in": 180}, nil
}
