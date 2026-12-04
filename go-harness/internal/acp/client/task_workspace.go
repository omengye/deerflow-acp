package client

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

// TaskBinding is supplied by the task controller after checking ownership.
// TaskID identifies the first task in a conversation, including follow-ups.
// It is never decoded from the model's invoke_acp_agent arguments.
type TaskBinding struct {
	ParentSessionID string
	TaskID          string
	Worktree        bool
	RequireExisting bool
}

type taskBindingKey struct{}

func WithTaskBinding(ctx context.Context, binding TaskBinding) context.Context {
	return context.WithValue(ctx, taskBindingKey{}, binding)
}

func taskBindingFrom(ctx context.Context) (TaskBinding, bool) {
	binding, ok := ctx.Value(taskBindingKey{}).(TaskBinding)
	return binding, ok
}

func identityDigest(id string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
}

func workspaceDigest(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return identityDigest(path)
}

func (b TaskBinding) statePath(root, parent, agent string) (string, error) {
	if b == (TaskBinding{}) {
		return promptStatePath(root, parent, agent)
	}
	if b.ParentSessionID == "" || b.TaskID == "" || len(b.TaskID) > 1024 {
		return "", fmt.Errorf("%w: incomplete external ACP task identity", harness.ErrInvalidInput)
	}
	parentFile, err := promptStatePath(root, b.ParentSessionID, agent)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(parentFile), "tasks", identityDigest(b.TaskID), filepath.Base(parentFile)), nil
}

func (b TaskBinding) workspace(ctx context.Context, root string, parent harness.Session, agent, mode string, resume bool) (string, error) {
	if b.Worktree && mode != "session" {
		return "", errors.New("Git worktrees require the external ACP agent to use the session workspace")
	}
	if mode == "session" {
		cwd, err := session.NormalizeWorkspace(parent.CWD)
		if err != nil {
			return "", fmt.Errorf("external ACP session working directory %q: %w", parent.CWD, err)
		}
		if !session.SameWorkspace(cwd, parent.CWD) {
			return "", fmt.Errorf("external ACP session working directory %q now points to another directory", parent.CWD)
		}
		if b.Worktree {
			return b.gitWorkspace(ctx, root, cwd, agent, resume)
		}
		return cwd, nil
	}
	workspace := filepath.Join(root, "acp-workspaces", identityDigest(parent.ID), agent)
	if b.TaskID != "" {
		workspace = filepath.Join(root, "acp-workspaces", identityDigest(b.ParentSessionID), "tasks", identityDigest(b.TaskID), agent)
	}
	if !resume {
		if err := os.MkdirAll(workspace, 0700); err != nil {
			return "", sessionPersistenceFailure("workspace creation", err)
		}
	}
	return session.NormalizeWorkspace(workspace)
}
