// Package task describes the durable task and outbox records in the host's
// SQLite store. It has no runner, worker pool or native session dependency.
package task

import (
	"errors"
	"time"
)

var (
	ErrNotFound                    = errors.New("background task not found")
	ErrAlreadyExists               = errors.New("background task already exists")
	ErrAlreadyTerminal             = errors.New("background task is terminal")
	ErrVersionConflict             = errors.New("background task version conflict")
	ErrLeaseLost                   = errors.New("background task lease lost")
	ErrIllegalTransition           = errors.New("invalid background task transition")
	ErrInvalidCursor               = errors.New("invalid background task cursor")
	ErrTaskEventIDConflict         = errors.New("background progress event identity conflict")
	ErrNotificationEventIDConflict = errors.New("background notification identity conflict")
	ErrNotificationUnavailable     = errors.New("background notification has no recipient")
	ErrInvalidExecutionResult      = errors.New("invalid background task result")
	ErrCloseDeadlineRequired       = errors.New("closing background workers requires a deadline")
	ErrDrainCheckpointUnavailable  = errors.New("background drain has no safe checkpoint")
)

type Status string

const (
	StatusPending      Status = "pending"
	StatusRunning      Status = "running"
	StatusWaitingInput Status = "waiting_input"
	StatusSuspended    Status = "suspended"
	StatusCompleted    Status = "completed"
	StatusFailed       Status = "failed"
	StatusCanceled     Status = "canceled"
)

type LeaseExpiryPolicy string

const (
	LeaseExpiryRetry LeaseExpiryPolicy = "retry"
	LeaseExpiryFail  LeaseExpiryPolicy = "fail"
)

// Spec field order participates in the existing task intent digest. Preserve
// the original JSON encoding, including the base64 representation of payloads.
type Spec struct {
	ID, ExecutorKey, Kind              string
	Payload                            []byte
	Description, OutputFile, SessionID string
	NotifySession                      bool
}

// Task is the persisted snapshot. The provider owns Version and Attempt, and
// keeps the lease cutoff alongside the snapshot in a separate SQLite column.
type Task struct {
	Spec                           Spec
	LeaseExpiryPolicy              LeaseExpiryPolicy
	Status                         Status
	Checkpoint, ResultData         []byte
	ResultError, OutputFileErr     string
	PendingResume, ContextSnapshot []byte
	Version, Attempt               int64
	CancelRequestedAt              *time.Time
	CancelReason                   string
	CreatedAt, UpdatedAt           time.Time
	DoneAt                         *time.Time
}

type Create struct {
	Spec                        Spec
	LeaseExpiryPolicy           LeaseExpiryPolicy
	Checkpoint, ContextSnapshot []byte
}
type Revision struct {
	TaskID          string
	ExpectedVersion int64
}
type Checkpoint struct {
	TaskID          string
	ExpectedVersion int64
	Checkpoint      []byte
}
type Completion struct {
	TaskID          string
	ExpectedVersion int64
	Data            []byte
}
type Failure struct {
	TaskID          string
	ExpectedVersion int64
	Error           string
}
type Cancellation struct {
	TaskID          string
	ExpectedVersion int64
	Reason          string
}
type Resume struct {
	TaskID                string
	ExpectedVersion       int64
	Data, ContextSnapshot []byte
}
type Release struct {
	TaskID          string
	ExpectedVersion int64
	ContextSnapshot []byte
}
type Wait struct {
	TaskID       string
	AfterVersion int64
}
type Filter struct {
	ExecutorKeys []string
	Cursor       string
	Limit        int
}
type Page struct {
	Tasks      []*Task
	NextCursor string
}

type Progress struct {
	TaskID, EventID string
	Data            []byte
	CreatedAt       time.Time
}
type ProgressWrite struct {
	TaskID, EventID string
	Attempt         int64
	Data            []byte
}
type ProgressReceipt struct {
	Event    *Progress
	Inserted bool
}
type ProgressFilter struct {
	TaskID, Cursor string
	Limit          int
	NewestFirst    bool
}
type ProgressPage struct {
	Events     []*Progress
	NextCursor string
}

type NotificationKind string

const (
	NotificationTaskCreated  NotificationKind = "task_created"
	NotificationWaitingInput NotificationKind = "waiting_input"
	NotificationCompleted    NotificationKind = "completed"
	NotificationFailed       NotificationKind = "failed"
	NotificationCanceled     NotificationKind = "canceled"
)

// Notification bytes are compared on redelivery. Field order is significant.
type Notification struct {
	ID, TaskID, SessionID string
	Version               int64
	Kind                  NotificationKind
	Data                  []byte
	CreatedAt             time.Time
}
type Notice struct {
	EventID string
	Kind    NotificationKind
	Data    []byte
}
type OutboxLease struct {
	Limit         int
	LeaseDuration time.Duration
}
type Receipt []byte
type Delivery struct {
	Record  Notification
	Receipt Receipt
}
type Batch struct {
	Deliveries []Delivery
}

type ControlKind string

const (
	ControlStop    ControlKind = "stop"
	ControlDrain   ControlKind = "drain"
	ControlTimeout ControlKind = "timeout"
)

type ControlRequest struct {
	Kind   ControlKind
	Reason string
}
