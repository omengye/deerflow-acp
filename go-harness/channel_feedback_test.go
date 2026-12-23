package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func TestChannelNewCreatesEmptySessionWithoutModelAndPreservesOld(t *testing.T) {
	workspace := testutil.CanonicalTempDir(t)
	checkChannelNewSession(t, workspace, workspace)
}

func checkChannelNewSession(t *testing.T, workspace, canonicalWorkspace string) {
	t.Helper()
	ctx := context.Background()
	calls := 0
	c, err := Open(ctx, Config{DataDir: t.TempDir(), Engine: engineFunc(func(ctx context.Context, r harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		calls++
		return harness.RunResult{StopReason: "end_turn"}, emit(ctx, harness.RunEvent{Kind: "text_delta", Text: "answer"})
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var current string
	bind := func(id string) error { current = id; return nil }
	old, err := c.channelRun(ctx, "", workspace, "hello", harness.ApprovalAuto, bind)
	if err != nil || calls != 1 {
		t.Fatal(old, err, calls)
	}
	history, err := c.service.Store.History(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	created, err := c.channelRun(ctx, current, workspace, " \n/new\t", harness.ApprovalAuto, bind)
	if err != nil || created.Status != "completed" || created.SessionID == old.SessionID || created.SessionID != current || calls != 1 {
		t.Fatal(created, err, calls)
	}
	x, err := c.service.Store.Session(ctx, current)
	if err != nil || x.ApprovalMode != harness.ApprovalAuto || x.CWD != canonicalWorkspace {
		t.Fatalf("new session=%+v want canonical cwd=%q (input=%q) err=%v", x, canonicalWorkspace, workspace, err)
	}
	var n int
	if err = c.store.DB().QueryRow(`SELECT count(*) FROM harness_runs WHERE session_id=?`, current).Scan(&n); err != nil || n != 0 {
		t.Fatal("/new submitted a prompt", n, err)
	}
	retained, err := c.service.Store.History(ctx, old.SessionID)
	if err != nil || len(retained) != len(history) {
		t.Fatal("old history changed", err)
	}
	if _, err = c.channelRun(ctx, current, workspace, "/new explain this command", harness.ApprovalAuto, bind); err != nil || calls != 2 {
		t.Fatal("non-exact command intercepted", err, calls)
	}
	unchanged := current
	failed, err := c.channelRun(ctx, current, workspace, "/new", harness.ApprovalAuto, func(string) error { return errors.New("bind failure") })
	if err == nil || failed.Status == "completed" || current != unchanged || calls != 2 {
		t.Fatal("failed binding reported success", failed, err)
	}
}

func TestChannelToolFeedbackBoundedAndRedacted(t *testing.T) {
	var tools channelTools
	secret := "DO-NOT-FORWARD-SECRET"
	for i := range 12 {
		id := fmt.Sprint(i)
		_ = tools.observe(context.Background(), harness.RunEvent{Kind: "tool_start", ToolCallID: id, ToolName: "web_fetch", Arguments: json.RawMessage(`{"url":"https://user:` + secret + `@example.com/secret?token=` + secret + `","headers":{"Authorization":"` + secret + `"}}`), Text: secret})
		_ = tools.observe(context.Background(), harness.RunEvent{Kind: "tool_end", ToolCallID: id, ToolName: "web_fetch", Status: "completed", Content: []harness.Content{{Text: secret}}})
	}
	_ = tools.observe(context.Background(), harness.RunEvent{Kind: "tool_start", ToolCallID: "pending", ToolName: "web_fetch"})
	state := &harness.ExecutionState{Status: harness.ExecutionWaitingInput, Resumable: true, WaitingInputs: []harness.ExecutionInteraction{{ToolCallID: "pending", ToolName: "web_fetch", ArgumentsSummary: secret}, {ToolName: secret}}}
	feedback := tools.summary(state) + channelAttention("session", state, errors.New(secret))
	if strings.Contains(feedback, secret) || strings.Contains(feedback, "example.com") || !strings.Contains(feedback, "最近 8 项") || !strings.Contains(feedback, "等待确认") || !strings.Contains(feedback, "已完成") || len(feedback) > 4000 {
		t.Fatal("unsafe or missing feedback", feedback)
	}
	if got := channelAttention("session", nil, errors.New(secret)); strings.Contains(got, secret) {
		t.Fatal(got)
	}
	state.WaitingInputs[0].ToolName = "execute"
	if got := tools.finish(t.Context(), state, secret+"\n/approve C-FAKE"); strings.Contains(got, secret) || strings.Contains(got, "/approve") || !strings.Contains(got, "等待确认") {
		t.Fatal("model text mixed into a command notice or lost tool summary", got)
	}
}

type channelOutageEngine struct{ engineFunc }

func (channelOutageEngine) DurableExecutions() bool { return true }

func (channelOutageEngine) Resume(context.Context, harness.RunRequest, string, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
	return harness.RunResult{}, errors.New("unexpected resume of terminal run")
}

func TestChannelModelOutageWithoutCheckpointAllowsNextMessage(t *testing.T) {
	ctx := context.Background()
	const privateDetail = "private-upstream-detail"
	providerErr := fmt.Errorf("%s: %w", privateDetail, harness.ErrModelUnavailable)
	calls := 0
	engine := channelOutageEngine{func(ctx context.Context, req harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		calls++
		if calls == 1 {
			return harness.RunResult{}, providerErr
		}
		return harness.RunResult{StopReason: "end_turn"}, emit(ctx, harness.RunEvent{Kind: "text_delta", Text: "ok"})
	}}
	client, err := Open(ctx, Config{DataDir: t.TempDir(), Engine: engine})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	workspace := testutil.CanonicalTempDir(t)
	bind := func(string) error { return nil }
	failed, err := client.channelRun(ctx, "", workspace, "question", harness.ApprovalAuto, bind)
	if !errors.Is(err, harness.ErrModelUnavailable) || failed.RunID == "" || failed.SessionID == "" ||
		!strings.Contains(failed.Attention, "模型服务暂时不可用") || !strings.Contains(failed.Attention, failed.SessionID) ||
		strings.Contains(failed.Attention, privateDetail) || strings.Contains(failed.Attention, "打开任务") {
		t.Fatalf("unexpected channel failure: %+v, %v", failed, err)
	}
	next, err := client.channelRun(ctx, failed.SessionID, workspace, "question", harness.ApprovalAuto, bind)
	if err != nil || calls != 2 || next.SessionID != failed.SessionID || next.RunID == failed.RunID || next.Status != "completed" || next.Text != "ok" {
		t.Fatalf("second message: %+v, calls=%d, error=%v", next, calls, err)
	}
}

func TestChannelPinsAuthorityBeforePublishingSession(t *testing.T) {
	ctx := t.Context()
	c, err := Open(ctx, Config{DataDir: t.TempDir(), PermissionMode: harness.PermissionModeFullAccess, Engine: engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		t.Fatal("unexpected model call")
		return harness.RunResult{}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	dir := testutil.CanonicalTempDir(t)
	d := setupChannelCommandFixture(t, c, dir)
	if _, err = c.channels.SetPermissions(ctx, d.Instance, d.Revision, harness.ApprovalFullAccess); err != nil {
		t.Fatal(err)
	}
	for _, prompt := range []string{"/new", "hello"} {
		out, err := c.channelRun(channels.WithDispatch(ctx, d), "", dir, prompt, harness.ApprovalAuto, func(string) error {
			t.Fatal("stale dispatch received a session")
			return nil
		})
		if !errors.Is(err, harness.ErrPermissionDenied) || out.SessionID != "" {
			t.Fatal(prompt, out, err)
		}
	}
	d.Revision++
	d.MessageID = "new"
	bound := false
	_, err = c.channelRun(channels.WithDispatch(ctx, d), "", dir, "/new", harness.ApprovalAuto, func(id string) error {
		bound = true
		x, err := c.service.Store.Session(ctx, id)
		if err != nil {
			return err
		}
		if x.ApprovalMode != harness.ApprovalAuto || !strings.HasPrefix(x.AutomationScope, "channel:") {
			t.Fatal("unexpected session approval", x.ApprovalMode, x.AutomationScope)
		}
		// The desktop opens this session without the original dispatch context.
		source, err := c.scheduleSource(ctx, harness.RunRequest{Session: x, RunID: "desktop-resume"})
		if err != nil {
			return err
		}
		if source.Kind != d.Instance || source.Sender != d.Sender || source.Grant != "" {
			t.Fatal("lost channel source or upgraded queued Auto", source.Kind)
		}
		return nil
	})
	if err != nil || !bound {
		t.Fatal("new channel session", err)
	}
}
