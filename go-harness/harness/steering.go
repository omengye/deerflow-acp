package harness

import (
	"context"
	"time"
)

type SteeringRequest struct {
	RunID           string `json:"runId"`
	ExpectedVersion int64  `json:"expectedVersion"`
	RequestID       string `json:"requestId"`
	Text            string `json:"text"`
	ProgressReplies bool   `json:"progressReplies,omitempty"`
}

// Applied means the instruction entered the next root model decision input.
// It is not permission to execute a tool and never targets an active child.
type SteeringRecord struct {
	Sequence      int64          `json:"sequence"`
	RequestID     string         `json:"requestId"`
	SessionID     string         `json:"sessionId"`
	RunID         string         `json:"runId"`
	Text          string         `json:"text"`
	Status        string         `json:"status"`
	Reason        string         `json:"reason,omitempty"`
	Reply         *ProgressReply `json:"reply,omitempty"`
	QueueFollowup bool           `json:"queueFollowup,omitempty"`
	CreatedAt     time.Time      `json:"createdAt"`
	UpdatedAt     time.Time      `json:"updatedAt"`
}

type ProgressReply struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	Kind string `json:"kind,omitempty"`
}

type SteeringList struct {
	SessionID string           `json:"sessionId"`
	RunID     string           `json:"runId"`
	Items     []SteeringRecord `json:"items"`
}

// BackgroundSteeringRequest targets a running native background task in the
// caller's attached root session.
type BackgroundSteeringRequest struct {
	TaskID          string `json:"taskId"`
	ExpectedVersion int64  `json:"expectedVersion,omitempty"`
	RequestID       string `json:"requestId"`
	Text            string `json:"text"`
}

type BackgroundSteeringRecord struct {
	Sequence     int64     `json:"sequence"`
	RequestID    string    `json:"requestId"`
	SessionID    string    `json:"sessionId"`
	RootBudgetID string    `json:"rootBudgetId,omitempty"`
	TaskID       string    `json:"taskId"`
	Text         string    `json:"text"`
	Status       string    `json:"status"`
	Reason       string    `json:"reason,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

type BackgroundSteeringController interface {
	SteerBackgroundTask(context.Context, TaskActor, BackgroundSteeringRequest) (BackgroundSteeringRecord, error)
}
