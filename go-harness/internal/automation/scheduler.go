// Package automation owns calendar admission, never execution or tool policy.
package automation

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/robfig/cron/v3"
)

type Spec struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Workspace    string    `json:"workspace"`
	Prompt       string    `json:"prompt"`
	Kind         string    `json:"kind"`
	At           time.Time `json:"at,omitempty"`
	EverySeconds int64     `json:"every_seconds,omitempty"`
	Cron         string    `json:"cron,omitempty"`
	Timezone     string    `json:"timezone"`
	Approval     string    `json:"approval"`
	// NotifyWeChat is accepted on input for older clients only. Create and the
	// startup migration rewrite it to Notify; nothing downstream reads it.
	NotifyWeChat string              `json:"notify_wechat,omitempty"`
	Notify       *NotificationTarget `json:"notify,omitempty"`
	Source       *Source             `json:"source,omitempty"`
	// ReuseSession continues the latest completed occurrence's session so a
	// recurring task keeps its context instead of creating a session per run.
	ReuseSession bool `json:"reuse_session,omitempty"`
	// PauseAfterFailures pauses a recurring task after this many consecutive
	// unsuccessful scheduled occurrences. 0 selects DefaultPauseAfterFailures.
	PauseAfterFailures int `json:"pause_after_failures,omitempty"`
	// MisfireGraceSeconds skips an occurrence that is claimed later than this
	// after its due time. 0 selects the default (1h recurring, unlimited once);
	// -1 never skips.
	MisfireGraceSeconds int64 `json:"misfire_grace_seconds,omitempty"`
}
type NotificationTarget struct {
	Channel      string `json:"channel"`
	Account      string `json:"account"`
	Conversation string `json:"conversation"`
	Sender       string `json:"sender"`
	ReplyTo      string `json:"reply_to,omitempty"`
	// When selects which outcomes are pushed: always (default), failure, or
	// changed (failures plus completed results whose text differs from the
	// previous completed occurrence).
	When string `json:"when,omitempty"`
}
type Schedule struct {
	Spec         Spec      `json:"spec"`
	Paused       bool      `json:"paused"`
	Next         time.Time `json:"next"`
	Revision     int64     `json:"revision"`
	PauseReason  string    `json:"pause_reason"`
	NextLocal    string    `json:"next_local"`
	Active       bool      `json:"active"`
	Failures     int       `json:"consecutive_failures"`
	RunRequested bool      `json:"run_requested"`
	// Invalid reports a stored definition that cannot be decoded; only the
	// id, revision and pause fields are meaningful and only Delete succeeds.
	Invalid bool        `json:"invalid_spec,omitempty"`
	Last    *Occurrence `json:"last,omitempty"`
}
type Outcome struct {
	// Channel-only identity of a run actually started or explicitly resumed.
	RunID        string `json:"-"`
	WaitForTasks bool   `json:"-"`
	// ConfirmationCode is host-only delivery metadata. A reply can offer
	// one non-command shortcut or a space-separated list of explicit C- codes.
	ConfirmationCode string             `json:"-"`
	SessionID        string             `json:"session_id"`
	Status           string             `json:"status"`
	Text             string             `json:"text"`
	Attachments      []harness.AssetRef `json:"attachments,omitempty"`
	// Attention is a host-authored, credential-free channel recovery notice.
	Attention string `json:"attention,omitempty"`
}
type Occurrence struct {
	ID         string    `json:"id"`
	ScheduleID string    `json:"schedule_id"`
	Due        time.Time `json:"due"`
	Outcome    Outcome   `json:"outcome"`
	Read       bool      `json:"read"`
	// Trigger is "manual" for an explicit run-now request, else scheduled.
	Trigger string `json:"trigger,omitempty"`
	// Notification is the delivery state, or a scheduler-side decision:
	// "suppressed" (filtered by notify.when) or "enqueue_failed".
	Notification string `json:"notification,omitempty"`
}
type Runner func(context.Context, Spec, func(string) error) (Outcome, error)

const (
	DefaultPauseAfterFailures = 3
	DefaultMaxConcurrent      = 3
	defaultMisfireGrace       = time.Hour
	occurrenceRetention       = 90 * 24 * time.Hour
	occurrencesPerSchedule    = 100
	requestTombstoneRetention = 30 * 24 * time.Hour
	maintenanceInterval       = time.Hour
	errorReportWindow         = time.Hour
)

type Scheduler struct {
	DefaultApproval harness.PermissionMode
	db              *sql.DB
	run             Runner
	cancel          context.CancelFunc
	done            chan struct{}
	once            sync.Once
	mu              sync.Mutex
	claimMu         sync.Mutex
	workers         sync.WaitGroup
	// slots bounds concurrently executing occurrences across all schedules.
	slots chan struct{}
	// busy reserves the workspace of every claimed occurrence in this process,
	// preserving the historical one-writer-per-workspace behavior. Claim skips
	// reserved workspaces, so queued work never holds a slot while it waits.
	workspaceMu sync.Mutex
	busy        map[string]int
	lastError   string
	lastErrorAt time.Time
	NotifyTx    func(context.Context, *sql.Tx, Spec, Occurrence) error
	// Maintenance runs with the hourly retention pass for host-owned tables.
	Maintenance func(context.Context, time.Time) error
}

func workspaceKey(workspace string) string {
	clean := filepath.Clean(workspace)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func (s *Scheduler) workspaceBusy(workspace string) bool {
	s.workspaceMu.Lock()
	defer s.workspaceMu.Unlock()
	return s.busy[workspaceKey(workspace)] > 0
}

func (s *Scheduler) reserveWorkspace(workspace string) {
	s.workspaceMu.Lock()
	defer s.workspaceMu.Unlock()
	if s.busy == nil {
		s.busy = map[string]int{}
	}
	s.busy[workspaceKey(workspace)]++
}

func (s *Scheduler) releaseWorkspace(workspace string) {
	s.workspaceMu.Lock()
	defer s.workspaceMu.Unlock()
	key := workspaceKey(workspace)
	if s.busy[key]--; s.busy[key] <= 0 {
		delete(s.busy, key)
	}
}

type previousSessionKey struct{}

// PreviousSession is the session a ReuseSession occurrence should continue.
func PreviousSession(ctx context.Context) string {
	v, _ := ctx.Value(previousSessionKey{}).(string)
	return v
}

func New(ctx context.Context, db *sql.DB, run Runner) (*Scheduler, error) {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS harness_schedules(id TEXT PRIMARY KEY,spec BLOB NOT NULL,paused INTEGER NOT NULL,next_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS harness_schedule_occurrences(id TEXT PRIMARY KEY,schedule_id TEXT NOT NULL,due_ms INTEGER NOT NULL,status TEXT NOT NULL,session_id TEXT NOT NULL DEFAULT '',text TEXT NOT NULL DEFAULT '',is_read INTEGER NOT NULL DEFAULT 0,UNIQUE(schedule_id,due_ms));
CREATE INDEX IF NOT EXISTS harness_schedule_due ON harness_schedules(paused,next_ms);`)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = migrateSchedules(ctx, tx); err != nil {
		return nil, err
	}
	if err = migrateLegacyNotify(ctx, tx); err != nil {
		return nil, err
	}
	if err = recoverInterrupted(ctx, tx); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &Scheduler{db: db, run: run, slots: make(chan struct{}, DefaultMaxConcurrent)}, nil
}

// migrateLegacyNotify rewrites notify_wechat into the generic target. The
// account stays empty; WeChat delivery binds the currently logged-in account,
// exactly as the legacy field did. Meaning is unchanged, so revision is kept.
func migrateLegacyNotify(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,spec FROM harness_schedules WHERE instr(spec,'"notify_wechat"')>0`)
	if err != nil {
		return err
	}
	updates := map[string][]byte{}
	for rows.Next() {
		var id string
		var raw []byte
		if err = rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		var spec Spec
		if json.Unmarshal(raw, &spec) != nil || spec.NotifyWeChat == "" {
			continue
		}
		spec.Notify, spec.NotifyWeChat = spec.target(), ""
		if updates[id], err = json.Marshal(spec); err != nil {
			rows.Close()
			return err
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for id, body := range updates {
		if _, err = tx.ExecContext(ctx, `UPDATE harness_schedules SET spec=? WHERE id=?`, body, id); err != nil {
			return err
		}
	}
	return nil
}

// recoverInterrupted never replays an occurrence whose effects are uncertain.
// A recurring task keeps its calendar; the interruption counts as a failure.
// One-time tasks and manual runs keep the historical explicit-review pause.
func recoverInterrupted(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT s.id,s.spec,s.failures,o.trigger FROM harness_schedules s JOIN harness_schedule_occurrences o ON o.schedule_id=s.id WHERE o.status='running'`)
	if err != nil {
		return err
	}
	type interrupted struct {
		id, trigger string
		spec        Spec
		failures    int
		valid       bool
	}
	var items []interrupted
	for rows.Next() {
		var v interrupted
		var raw []byte
		if err = rows.Scan(&v.id, &raw, &v.failures, &v.trigger); err != nil {
			rows.Close()
			return err
		}
		v.valid = json.Unmarshal(raw, &v.spec) == nil
		items = append(items, v)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, v := range items {
		switch {
		case v.trigger == "manual":
			// Manual runs never change the calendar or failure streak.
		case !v.valid || v.spec.Kind == "once":
			if _, err = tx.ExecContext(ctx, `UPDATE harness_schedules SET paused=1,pause_reason='interrupted',revision=revision+1 WHERE id=?`, v.id); err != nil {
				return err
			}
		case v.failures+1 >= v.spec.failureThreshold():
			if _, err = tx.ExecContext(ctx, `UPDATE harness_schedules SET failures=failures+1,paused=1,pause_reason='interrupted',revision=revision+1 WHERE id=?`, v.id); err != nil {
				return err
			}
		default:
			if _, err = tx.ExecContext(ctx, `UPDATE harness_schedules SET failures=failures+1,revision=revision+1 WHERE id=?`, v.id); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE harness_schedule_occurrences SET status='unknown',text='Daemon stopped before terminal receipt; review the linked session. This occurrence will not be replayed.' WHERE status='running'`)
	return err
}

func (s Spec) failureThreshold() int {
	if s.Kind == "once" {
		return 1
	}
	if s.PauseAfterFailures > 0 {
		return s.PauseAfterFailures
	}
	return DefaultPauseAfterFailures
}

func (s Spec) misfireGrace() time.Duration {
	switch {
	case s.MisfireGraceSeconds < 0:
		return 0
	case s.MisfireGraceSeconds > 0:
		return time.Duration(s.MisfireGraceSeconds) * time.Second
	case s.Kind == "once":
		return 0
	default:
		return defaultMisfireGrace
	}
}

// target returns the notification destination, upgrading the legacy field.
func (s Spec) target() *NotificationTarget {
	if s.Notify != nil {
		return s.Notify
	}
	if s.NotifyWeChat != "" {
		return &NotificationTarget{Channel: "wechat", Conversation: s.NotifyWeChat, Sender: s.NotifyWeChat}
	}
	return nil
}

// nextAfterDue advances a recurrence after a claimed due time. Intervals stay
// aligned to their original grid instead of drifting by dispatch latency.
func (s Spec) nextAfterDue(due, now time.Time) (time.Time, error) {
	switch s.Kind {
	case "once":
		return time.Time{}, nil
	case "interval":
		if _, err := s.Next(now); err != nil {
			return time.Time{}, err
		}
		step := time.Duration(s.EverySeconds) * time.Second
		if due.IsZero() || due.After(now) {
			return now.Add(step).UTC(), nil
		}
		return due.Add((now.Sub(due)/step + 1) * step).UTC(), nil
	default:
		return s.Next(now)
	}
}

func (s Spec) Next(after time.Time) (time.Time, error) {
	if s.Timezone == "" {
		s.Timezone = DefaultTimezone()
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return time.Time{}, errors.New("invalid schedule timezone")
	}
	switch s.Kind {
	case "once":
		if s.Cron != "" || s.EverySeconds != 0 {
			return time.Time{}, errors.New("once accepts only at")
		}
		if s.At.IsZero() {
			return time.Time{}, errors.New("once requires an RFC3339 at timestamp")
		}
		if !s.At.After(after) {
			return time.Time{}, nil
		}
		return s.At.UTC(), nil
	case "interval":
		if s.Cron != "" || !s.At.IsZero() {
			return time.Time{}, errors.New("interval accepts only every_seconds")
		}
		if s.EverySeconds < 60 || s.EverySeconds > 31536000 {
			return time.Time{}, errors.New("every_seconds must be 60..31536000")
		}
		return after.Add(time.Duration(s.EverySeconds) * time.Second).UTC(), nil
	case "cron":
		if s.EverySeconds != 0 || !s.At.IsZero() {
			return time.Time{}, errors.New("cron accepts only cron and timezone")
		}
		if strings.Contains(s.Cron, "TZ=") || len(s.Cron) > 128 {
			return time.Time{}, errors.New("use the timezone field, not a cron TZ prefix")
		}
		p := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
		expr, err := p.Parse(s.Cron)
		if err != nil {
			return time.Time{}, err
		}
		next := expr.Next(after.In(loc))
		if next.IsZero() {
			return next, errors.New("cron has no upcoming occurrence")
		}
		return next.UTC(), nil
	default:
		return time.Time{}, errors.New("kind must be once, interval or cron")
	}
}

func (s *Scheduler) Create(ctx context.Context, spec Spec) (Schedule, error) {
	return s.create(ctx, spec, "")
}

func (s *Scheduler) CreateIdempotent(ctx context.Context, spec Spec, key string) (Schedule, error) {
	if key == "" || len(key) > 512 {
		return Schedule{}, ErrInvalid
	}
	return s.create(ctx, spec, key)
}

// validateSpec checks every non-timing field. Timing is validated by Next.
func validateSpec(spec *Spec) error {
	if spec.Notify != nil && spec.NotifyWeChat != "" {
		return fmt.Errorf("%w: choose notify or notify_wechat, not both", ErrInvalid)
	}
	if spec.NotifyWeChat != "" {
		if len(spec.NotifyWeChat) > 512 {
			return fmt.Errorf("%w: invalid channel notification target", ErrInvalid)
		}
		// Upgrade the legacy field once at admission. The channel layer binds
		// the current WeChat account when the account is left empty.
		spec.Notify = spec.target()
		spec.NotifyWeChat = ""
	} else if spec.Notify != nil {
		account := spec.Notify.Account
		if account == "" && spec.Notify.Channel == "wechat" {
			// Upgraded legacy WeChat targets bind the current account at delivery.
			account = "legacy"
		}
		for _, v := range []string{spec.Notify.Channel, account, spec.Notify.Conversation, spec.Notify.Sender} {
			if v == "" || len(v) > 512 {
				return fmt.Errorf("%w: invalid channel notification target", ErrInvalid)
			}
		}
	}
	if spec.Notify != nil {
		switch spec.Notify.When {
		case "", "always", "failure", "changed":
		default:
			return fmt.Errorf("%w: notify.when must be always, failure or changed", ErrInvalid)
		}
	}
	if strings.TrimSpace(spec.Name) == "" || len(spec.Name) > 200 || !utf8.ValidString(spec.Name+spec.Prompt) || !filepath.IsAbs(spec.Workspace) || strings.TrimSpace(spec.Prompt) == "" || len(spec.Prompt) > 16384 {
		return fmt.Errorf("%w: name, absolute workspace and prompt are required", ErrInvalid)
	}
	if spec.Approval == "" {
		spec.Approval = harness.ApprovalAuto
	}
	if !harness.ValidApproval(spec.Approval) {
		return fmt.Errorf("%w: invalid approval mode", ErrInvalid)
	}
	if spec.PauseAfterFailures < 0 || spec.PauseAfterFailures > 100 {
		return fmt.Errorf("%w: pause_after_failures must be 0..100", ErrInvalid)
	}
	if spec.MisfireGraceSeconds < -1 || spec.MisfireGraceSeconds > 31536000 {
		return fmt.Errorf("%w: misfire_grace_seconds must be -1..31536000", ErrInvalid)
	}
	if spec.Timezone == "" {
		spec.Timezone = DefaultTimezone()
	}
	return nil
}

func (s *Scheduler) create(ctx context.Context, spec Spec, key string) (Schedule, error) {
	if spec.ID != "" {
		return Schedule{}, fmt.Errorf("%w: name, absolute workspace and prompt are required", ErrInvalid)
	}
	if spec.Approval == "" {
		spec.Approval = s.DefaultApproval.DefaultApproval()
	}
	if err := validateSpec(&spec); err != nil {
		return Schedule{}, err
	}
	canonical := spec
	if spec.Source != nil {
		source := *spec.Source
		source.SessionID = "" // Message identity survives reconnect or a new session.
		canonical.Source = &source
	}
	fingerprint, err := json.Marshal(canonical)
	if err != nil {
		return Schedule{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Schedule{}, err
	}
	defer tx.Rollback()
	if key != "" {
		var id string
		var previous []byte
		err = tx.QueryRowContext(ctx, `SELECT schedule_id,spec FROM harness_schedule_requests WHERE request_key=?`, key).Scan(&id, &previous)
		if err == nil {
			if string(previous) != string(fingerprint) {
				return Schedule{}, fmt.Errorf("%w: request_id already used with different parameters", ErrConflict)
			}
			return scanSchedule(tx.QueryRowContext(ctx, scheduleSelect+` WHERE s.id=?`, id))
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Schedule{}, err
		}
	}
	next, err := spec.Next(time.Now())
	if err != nil {
		return Schedule{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if next.IsZero() {
		return Schedule{}, fmt.Errorf("%w: once timestamp must be in the future", ErrInvalid)
	}
	spec.ID = rand.Text()
	body, err := json.Marshal(spec)
	if err != nil {
		return Schedule{}, err
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_schedules`).Scan(&count); err != nil {
		return Schedule{}, err
	}
	if count >= 200 {
		return Schedule{}, fmt.Errorf("%w: schedule limit of 200 reached; delete an unused schedule", ErrInvalid)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO harness_schedules(id,spec,paused,next_ms) VALUES(?,?,0,?)`, spec.ID, body, next.UnixMilli())
	if err == nil && key != "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO harness_schedule_requests(request_key,schedule_id,spec,created_ms) VALUES(?,?,?,?)`, key, spec.ID, fingerprint, time.Now().UnixMilli())
	}
	if err == nil {
		err = tx.Commit()
	}
	return Schedule{Spec: spec, Next: next, Revision: 1, NextLocal: localTime(next, spec.Timezone)}, err
}

func (s *Scheduler) List(ctx context.Context) ([]Schedule, error) {
	rows, err := s.db.QueryContext(ctx, scheduleSelect+` ORDER BY s.paused,s.next_ms,s.id LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Schedule{}
	for rows.Next() {
		v, err := scanSchedule(rows)
		if err != nil && !errors.Is(err, ErrCorrupt) {
			return nil, err
		}
		// One unreadable task must not hide every other task.
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Scheduler) SetPaused(ctx context.Context, id string, paused bool, revision int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	v, err := checkedSchedule(ctx, tx, id, revision)
	if err != nil {
		return err
	}
	if paused {
		if v.Paused {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE harness_schedules SET paused=1,pause_reason='manual',revision=revision+1 WHERE id=?`, id); err != nil {
			return err
		}
		return tx.Commit()
	}
	if v.Active {
		return ErrBusy
	}
	if !v.Paused {
		return nil
	}
	if v.Spec.Kind == "once" && v.Next.IsZero() {
		return fmt.Errorf("%w: ended once schedules require an explicit future reschedule", ErrInvalid)
	}
	next, err := v.Spec.Next(time.Now())
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if next.IsZero() {
		return fmt.Errorf("%w: expired once schedules require a new future time", ErrInvalid)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE harness_schedules SET paused=0,next_ms=?,pause_reason='',revision=revision+1 WHERE id=?`, next.UnixMilli(), id); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Scheduler) Delete(ctx context.Context, id string, revision int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A corrupt definition is still deletable: revision and the running check
	// come from columns, not from the unreadable spec.
	v, err := checkedSchedule(ctx, tx, id, revision)
	if err != nil && !errors.Is(err, ErrCorrupt) {
		return err
	}
	if v.Active {
		return ErrBusy
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM harness_schedules WHERE id=?`, id); err != nil {
		return err
	}
	// The request_id tombstone keeps replays from recreating the task for
	// requestTombstoneRetention after the deletion, not after creation.
	if _, err = tx.ExecContext(ctx, `UPDATE harness_schedule_requests SET deleted_ms=? WHERE schedule_id=?`, time.Now().UnixMilli(), id); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Scheduler) History(ctx context.Context, id string) ([]Occurrence, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,schedule_id,due_ms,status,session_id,text,is_read,trigger,notify_state FROM harness_schedule_occurrences WHERE (?='' OR schedule_id=?) ORDER BY due_ms DESC,id DESC LIMIT 100`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Occurrence{}
	for rows.Next() {
		var v Occurrence
		var ms int64
		if err = rows.Scan(&v.ID, &v.ScheduleID, &ms, &v.Outcome.Status, &v.Outcome.SessionID, &v.Outcome.Text, &v.Read, &v.Trigger, &v.Notification); err != nil {
			return nil, err
		}
		v.Due = time.UnixMilli(ms).UTC()
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Scheduler) Acknowledge(ctx context.Context, id string) error {
	r, err := s.db.ExecContext(ctx, `UPDATE harness_schedule_occurrences SET is_read=1 WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n != 1 {
		return sql.ErrNoRows
	}
	return err
}

// RunNow requests one manual occurrence, even for a paused or ended task. It
// never changes the calendar, the pause state or the failure streak.
func (s *Scheduler) RunNow(ctx context.Context, id string, revision int64) (Schedule, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Schedule{}, err
	}
	defer tx.Rollback()
	v, err := checkedSchedule(ctx, tx, id, revision)
	if err != nil {
		return Schedule{}, err
	}
	if v.Active {
		return Schedule{}, ErrBusy
	}
	if !v.RunRequested {
		if _, err = tx.ExecContext(ctx, `UPDATE harness_schedules SET run_requested=1,revision=revision+1 WHERE id=?`, id); err != nil {
			return Schedule{}, err
		}
	}
	if v, err = scanSchedule(tx.QueryRowContext(ctx, scheduleSelect+` WHERE s.id=?`, id)); err != nil {
		return Schedule{}, err
	}
	return v, tx.Commit()
}

// Patch edits task content without touching timing, identity or source.
type Patch struct {
	Name                *string             `json:"name,omitempty"`
	Prompt              *string             `json:"prompt,omitempty"`
	Approval            *string             `json:"approval,omitempty"`
	Notify              *NotificationTarget `json:"notify,omitempty"`
	ClearNotify         bool                `json:"clear_notify,omitempty"`
	NotifyWhen          *string             `json:"notify_when,omitempty"`
	ReuseSession        *bool               `json:"reuse_session,omitempty"`
	PauseAfterFailures  *int                `json:"pause_after_failures,omitempty"`
	MisfireGraceSeconds *int64              `json:"misfire_grace_seconds,omitempty"`
}

func (p Patch) Empty() bool {
	return p.Name == nil && p.Prompt == nil && p.Approval == nil && p.Notify == nil && !p.ClearNotify && p.NotifyWhen == nil && p.ReuseSession == nil && p.PauseAfterFailures == nil && p.MisfireGraceSeconds == nil
}

func (s *Scheduler) Update(ctx context.Context, id string, revision int64, patch Patch) (Schedule, error) {
	if patch.Empty() || patch.ClearNotify && (patch.Notify != nil || patch.NotifyWhen != nil) {
		return Schedule{}, fmt.Errorf("%w: choose at least one field to change", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Schedule{}, err
	}
	defer tx.Rollback()
	v, err := checkedSchedule(ctx, tx, id, revision)
	if err != nil {
		return Schedule{}, err
	}
	if v.Active {
		return Schedule{}, ErrBusy
	}
	spec := v.Spec
	if patch.Name != nil {
		spec.Name = *patch.Name
	}
	if patch.Prompt != nil {
		spec.Prompt = *patch.Prompt
	}
	if patch.Approval != nil {
		spec.Approval = *patch.Approval
		if spec.Approval == "" {
			return Schedule{}, fmt.Errorf("%w: invalid approval mode", ErrInvalid)
		}
	}
	if patch.ClearNotify {
		spec.Notify, spec.NotifyWeChat = nil, ""
	}
	if patch.Notify != nil {
		target := *patch.Notify
		spec.Notify, spec.NotifyWeChat = &target, ""
	}
	if patch.NotifyWhen != nil {
		if spec.target() == nil {
			return Schedule{}, fmt.Errorf("%w: notify_when requires a notification target", ErrInvalid)
		}
		target := *spec.target()
		target.When = *patch.NotifyWhen
		spec.Notify, spec.NotifyWeChat = &target, ""
	}
	if patch.ReuseSession != nil {
		spec.ReuseSession = *patch.ReuseSession
	}
	if patch.PauseAfterFailures != nil {
		spec.PauseAfterFailures = *patch.PauseAfterFailures
	}
	if patch.MisfireGraceSeconds != nil {
		spec.MisfireGraceSeconds = *patch.MisfireGraceSeconds
	}
	if err = validateSpec(&spec); err != nil {
		return Schedule{}, err
	}
	body, err := json.Marshal(spec)
	if err != nil {
		return Schedule{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE harness_schedules SET spec=?,revision=revision+1 WHERE id=?`, body, id); err != nil {
		return Schedule{}, err
	}
	if v, err = scanSchedule(tx.QueryRowContext(ctx, scheduleSelect+` WHERE s.id=?`, id)); err != nil {
		return Schedule{}, err
	}
	return v, tx.Commit()
}

// Start runs the calendar loop. A failing tick is recorded and retried on the
// next second; it never stops the loop. Occurrences run on bounded workers so
// one long task cannot delay every other due task.
func (s *Scheduler) Start(ctx context.Context) {
	ctx, s.cancel = context.WithCancel(ctx)
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		defer s.workers.Wait()
		timer := time.NewTicker(time.Second)
		defer timer.Stop()
		lastMaintenance := time.Time{}
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-timer.C:
				_ = s.dispatch(ctx, now)
				if now.Sub(lastMaintenance) >= maintenanceInterval {
					lastMaintenance = now
					if err := s.Prune(ctx, now); err != nil && ctx.Err() == nil {
						s.noteError(fmt.Errorf("schedule retention: %w", err))
					}
				}
			}
		}
	}()
}

// dispatch claims due work while a worker slot is free.
func (s *Scheduler) dispatch(ctx context.Context, now time.Time) error {
	for ctx.Err() == nil {
		select {
		case s.slots <- struct{}{}:
		default:
			return nil
		}
		c, progressed, err := s.claim(ctx, now)
		if err != nil || c == nil {
			<-s.slots
			if err != nil {
				if ctx.Err() == nil {
					s.noteError(err)
				}
				return err
			}
			if progressed {
				continue
			}
			return nil
		}
		s.workers.Add(1)
		go func() {
			defer s.workers.Done()
			defer func() { <-s.slots }()
			if err := s.execute(ctx, c); err != nil && ctx.Err() == nil {
				s.noteError(err)
			}
		}()
	}
	return ctx.Err()
}

func (s *Scheduler) noteError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastError, s.lastErrorAt = err.Error(), time.Now().UTC()
}

func (s *Scheduler) Status() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := s.done != nil
	if running {
		select {
		case <-s.done:
			running = false
		default:
		}
	}
	// Errors are reported for an hour; durable task problems live in
	// pause_reason and occurrence history, not in this transient field.
	lastError := s.lastError
	if time.Since(s.lastErrorAt) > errorReportWindow {
		lastError = ""
	}
	status := map[string]any{"error": lastError, "running": running, "reschedule_version": 1, "update_version": 1, "desktop_notify_version": 1, "active_runs": len(s.slots), "max_concurrent": cap(s.slots), "default_timezone": DefaultTimezone(), "notifications": "durable unread occurrences; optional channel delivery"}
	if lastError != "" {
		status["error_at"] = s.lastErrorAt.Format(time.RFC3339)
	}
	return status
}
func (s *Scheduler) Close() {
	s.once.Do(func() {
		if s.cancel != nil {
			s.cancel()
			<-s.done
		}
	})
}
func (s *Scheduler) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
}

// Tick synchronously claims every due schedule at now, runs the claimed
// occurrences concurrently and waits for them. Start uses the same claim and
// execute steps without waiting.
func (s *Scheduler) Tick(ctx context.Context, now time.Time) error {
	var mu sync.Mutex
	var errs []error
	// Each round claims everything whose workspace is free; work skipped for
	// a busy workspace is claimed in the next round, after the round drains.
	for failed := false; ctx.Err() == nil && !failed; {
		var wg sync.WaitGroup
		started := 0
		for ctx.Err() == nil {
			c, progressed, err := s.claim(ctx, now)
			if err != nil {
				errs, failed = append(errs, err), true
				break
			}
			if c == nil {
				if progressed {
					continue
				}
				break
			}
			started++
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := s.execute(ctx, c); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if started == 0 {
			break
		}
	}
	return errors.Join(errs...)
}

type claimed struct {
	id, occurrence string
	spec           Spec
	due            time.Time
	manual         bool
	previous       string
}

// claim commits one occurrence admission and the calendar advance before any
// execution. Missed occurrences coalesce to one; occurrences later than the
// misfire grace are recorded as skipped. progressed reports that a schedule
// was handled without producing work (skipped or quarantined).
func (s *Scheduler) claim(ctx context.Context, now time.Time) (c *claimed, progressed bool, err error) {
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	nowMS := now.UnixMilli()
	type candidate struct {
		id               string
		raw              []byte
		nextMS           int64
		paused, deferred bool
	}
	var candidates []candidate
	// run_requested is durable: 0 = none, 1 = pending, 2 = already yielded
	// to one calendar fire. A slow recurring task cannot keep jumping the queue.
	rows, err := tx.QueryContext(ctx, `SELECT id,spec,next_ms,paused,run_requested=2 FROM harness_schedules s
WHERE ((paused=0 AND next_ms>0 AND next_ms<=?) OR run_requested<>0)
AND NOT EXISTS(SELECT 1 FROM harness_schedule_occurrences o WHERE o.schedule_id=s.id AND o.status='running')
ORDER BY run_requested DESC,next_ms,id LIMIT 200`, nowMS)
	if err != nil {
		return nil, false, err
	}
	for rows.Next() {
		var v candidate
		if err = rows.Scan(&v.id, &v.raw, &v.nextMS, &v.paused, &v.deferred); err != nil {
			rows.Close()
			return nil, false, err
		}
		candidates = append(candidates, v)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, false, err
	}
	for _, v := range candidates {
		c, progressed, err = s.claimCandidate(ctx, tx, now, v.id, v.raw, v.nextMS, v.paused, v.deferred)
		if c != nil || progressed || err != nil {
			return c, progressed, err
		}
	}
	return nil, false, nil
}

// claimCandidate admits one due or requested schedule. It returns nothing
// when the schedule's workspace is reserved by a running occurrence.
func (s *Scheduler) claimCandidate(ctx context.Context, tx *sql.Tx, now time.Time, id string, raw []byte, nextMS int64, paused, deferred bool) (c *claimed, progressed bool, err error) {
	nowMS := now.UnixMilli()
	c = &claimed{id: id}
	quarantine := func(cause error) (*claimed, bool, error) {
		// One unreadable task must not block the calendar of every other task.
		if _, err := tx.ExecContext(ctx, `UPDATE harness_schedules SET paused=1,pause_reason='invalid_spec',run_requested=0,revision=revision+1 WHERE id=?`, c.id); err != nil {
			return nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		s.noteError(fmt.Errorf("schedule %s paused: %v", c.id, cause))
		return nil, true, nil
	}
	if err = json.Unmarshal(raw, &c.spec); err != nil {
		return quarantine(err)
	}
	c.occurrence = rand.Text()
	if !deferred && !paused && nextMS > 0 && nextMS <= nowMS {
		c.due = time.UnixMilli(nextMS)
		next, err := c.spec.nextAfterDue(c.due, now)
		if err != nil {
			return quarantine(err)
		}
		advanced := int64(0)
		if !next.IsZero() {
			advanced = next.UnixMilli()
		}
		grace := c.spec.misfireGrace()
		skipped := grace > 0 && now.Sub(c.due) > grace
		if skipped {
			text := fmt.Sprintf("错过计划时间 %s 超过宽限期 %s，本次已跳过，不会补跑。", localTime(c.due, c.spec.Timezone), grace)
			if _, err = tx.ExecContext(ctx, `INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status,text) VALUES(?,?,?,'skipped',?)`, c.occurrence, c.id, nextMS, text); err != nil {
				return nil, false, err
			}
		} else {
			if s.workspaceBusy(c.spec.Workspace) {
				return nil, false, nil
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status) VALUES(?,?,?,'running')`, c.occurrence, c.id, nextMS); err != nil {
				return nil, false, err
			}
		}
		// Advance the calendar and give any pending request the next turn
		// atomically, including across a restart during this occurrence.
		if _, err = tx.ExecContext(ctx, `UPDATE harness_schedules SET next_ms=?,paused=?,pause_reason=CASE WHEN ?=0 THEN 'exhausted' ELSE '' END,
run_requested=CASE WHEN run_requested=1 THEN 2 ELSE run_requested END,revision=revision+1 WHERE id=?`, advanced, advanced == 0, advanced, c.id); err != nil {
			return nil, false, err
		}
		if skipped {
			return nil, true, tx.Commit()
		}
	} else {
		if s.workspaceBusy(c.spec.Workspace) {
			return nil, false, nil
		}
		c.manual = true
		var latest int64
		if err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(due_ms),0) FROM harness_schedule_occurrences WHERE schedule_id=?`, c.id).Scan(&latest); err != nil {
			return nil, false, err
		}
		dueMS := max(nowMS, latest+1)
		// Leave the unique (schedule_id, due_ms) slot for the calendar
		// occurrence even when this manual turn lands on its exact millisecond.
		if dueMS == nextMS {
			dueMS++
		}
		c.due = time.UnixMilli(dueMS)
		if _, err = tx.ExecContext(ctx, `INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status,trigger) VALUES(?,?,?,'running','manual')`, c.occurrence, c.id, dueMS); err != nil {
			return nil, false, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE harness_schedules SET run_requested=0,revision=revision+1 WHERE id=?`, c.id); err != nil {
			return nil, false, err
		}
	}
	if c.spec.ReuseSession {
		err = tx.QueryRowContext(ctx, `SELECT session_id FROM harness_schedule_occurrences WHERE schedule_id=? AND status='completed' AND session_id<>'' ORDER BY due_ms DESC,rowid DESC LIMIT 1`, c.id).Scan(&c.previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, false, err
	}
	// claimMu is held, so no other claim can observe the workspace as free
	// between this commit and the reservation.
	s.reserveWorkspace(c.spec.Workspace)
	return c, false, nil
}

// execute runs one claimed occurrence and persists its terminal receipt. The
// receipt is committed even when notification admission fails; interrupted
// or ambiguous effects are never automatically retried.
func (s *Scheduler) execute(ctx context.Context, c *claimed) error {
	defer s.releaseWorkspace(c.spec.Workspace)
	runCtx := ctx
	if c.previous != "" {
		runCtx = context.WithValue(ctx, previousSessionKey{}, c.previous)
	}
	out, runErr := s.run(runCtx, c.spec, func(session string) error {
		_, e := s.db.ExecContext(ctx, `UPDATE harness_schedule_occurrences SET session_id=? WHERE id=? AND status='running'`, session, c.occurrence)
		return e
	})
	threshold := c.spec.failureThreshold()
	if errors.Is(runErr, harness.ErrPermissionDenied) {
		// A revoked or missing grant cannot recover by retrying on schedule.
		threshold = 1
	}
	if runErr != nil {
		out.Status = "needs_attention"
		out.Text = "Execution stopped; inspect the linked session. " + runErr.Error()
	}
	if out.Status == "" {
		out.Status = "needs_attention"
	}
	if runes := []rune(out.Text); len(out.Text) > 16384 && len(runes) > 4000 {
		out.Text = string(runes[:4000]) + "\n[truncated; inspect session]"
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(persist, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !c.manual {
		if out.Status == "completed" {
			_, err = tx.ExecContext(persist, `UPDATE harness_schedules SET failures=0 WHERE id=?`, c.id)
		} else {
			_, err = tx.ExecContext(persist, `UPDATE harness_schedules SET failures=failures+1,paused=CASE WHEN failures+1>=?1 THEN 1 ELSE paused END,pause_reason=CASE WHEN failures+1>=?1 THEN 'needs_attention' ELSE pause_reason END WHERE id=?2`, threshold, c.id)
		}
		if err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(persist, `UPDATE harness_schedules SET revision=revision+1 WHERE id=?`, c.id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(persist, `UPDATE harness_schedule_occurrences SET status=?,session_id=?,text=? WHERE id=?`, out.Status, out.SessionID, out.Text, c.occurrence); err != nil {
		return fmt.Errorf("persist occurrence: %w", err)
	}
	var notifyErr error
	if target := c.spec.target(); target != nil && s.NotifyTx != nil {
		state := ""
		send, err := s.shouldNotify(persist, tx, c, out, target.When)
		if err != nil {
			return err
		}
		if !send {
			state = "suppressed"
		} else {
			spec := c.spec
			spec.Notify, spec.NotifyWeChat = target, ""
			// The savepoint keeps a failed outbox write from discarding the
			// occurrence receipt or stranding the task as running.
			if _, err = tx.ExecContext(persist, `SAVEPOINT schedule_notify`); err != nil {
				return err
			}
			notifyErr = s.NotifyTx(persist, tx, spec, Occurrence{ID: c.occurrence, ScheduleID: c.id, Due: c.due, Outcome: out, Trigger: map[bool]string{true: "manual"}[c.manual]})
			if notifyErr != nil {
				state = "enqueue_failed"
				if _, err = tx.ExecContext(persist, `ROLLBACK TO schedule_notify`); err != nil {
					return errors.Join(notifyErr, err)
				}
			}
			if _, err = tx.ExecContext(persist, `RELEASE schedule_notify`); err != nil {
				return errors.Join(notifyErr, err)
			}
		}
		if state != "" {
			if _, err = tx.ExecContext(persist, `UPDATE harness_schedule_occurrences SET notify_state=? WHERE id=?`, state, c.occurrence); err != nil {
				return err
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if notifyErr != nil {
		return fmt.Errorf("schedule %s notification not queued: %w", c.id, notifyErr)
	}
	return nil
}

func (s *Scheduler) shouldNotify(ctx context.Context, tx *sql.Tx, c *claimed, out Outcome, when string) (bool, error) {
	switch when {
	case "failure":
		return out.Status != "completed", nil
	case "changed":
		if out.Status != "completed" {
			return true, nil
		}
		var previous string
		err := tx.QueryRowContext(ctx, `SELECT text FROM harness_schedule_occurrences WHERE schedule_id=? AND id<>? AND status='completed' ORDER BY due_ms DESC,rowid DESC LIMIT 1`, c.id, c.occurrence).Scan(&previous)
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return strings.TrimSpace(previous) != strings.TrimSpace(out.Text), nil
	default:
		return true, nil
	}
}

// Prune bounds durable schedule history. It keeps the newest occurrence of
// every existing task, at most occurrencesPerSchedule per task, nothing older
// than occurrenceRetention otherwise, and never a running occurrence. The
// host's Maintenance hook then prunes outbox rows of removed occurrences.
func (s *Scheduler) Prune(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-occurrenceRetention).UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM harness_schedule_occurrences WHERE id IN (
SELECT id FROM (SELECT id,status,due_ms,schedule_id,ROW_NUMBER() OVER (PARTITION BY schedule_id ORDER BY due_ms DESC,rowid DESC) AS rn FROM harness_schedule_occurrences)
WHERE status<>'running' AND (rn>? OR (due_ms<? AND (rn>1 OR schedule_id NOT IN (SELECT id FROM harness_schedules)))))`, occurrencesPerSchedule, cutoff); err != nil {
		return err
	}
	// Deleted-task tombstones keep request_id replays from recreating work.
	// A task removed by any path other than Delete is stamped here, so its
	// retention window starts no earlier than the first pass that sees it.
	if _, err = tx.ExecContext(ctx, `UPDATE harness_schedule_requests SET deleted_ms=? WHERE deleted_ms=0 AND schedule_id NOT IN (SELECT id FROM harness_schedules)`, now.UnixMilli()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM harness_schedule_requests WHERE deleted_ms>0 AND deleted_ms<? AND schedule_id NOT IN (SELECT id FROM harness_schedules)`, now.Add(-requestTombstoneRetention).UnixMilli()); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if s.Maintenance != nil {
		return s.Maintenance(ctx, now)
	}
	return nil
}
