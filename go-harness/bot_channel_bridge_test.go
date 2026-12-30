package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

func TestBotChannelBridgeIdleHandoffBusyAndIntersection(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()

	var mu sync.Mutex
	var observedApprovals []string
	blockTurn := make(chan struct{})
	turnStarted := make(chan struct{}, 1)
	var shouldBlock bool

	engine := engineFunc(func(runCtx context.Context, req harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		mu.Lock()
		observedApprovals = append(observedApprovals, req.Session.ApprovalMode)
		blocking := shouldBlock
		mu.Unlock()
		if blocking {
			select {
			case turnStarted <- struct{}{}:
			default:
			}
			select {
			case <-blockTurn:
			case <-runCtx.Done():
				return harness.RunResult{StopReason: "cancelled"}, runCtx.Err()
			}
		}
		_ = emit(runCtx, harness.RunEvent{SessionID: req.Session.ID, RunID: req.RunID, Kind: "text_delta", Text: "bot-reply:" + req.Input[0].Text})
		return harness.RunResult{StopReason: "end_turn"}, nil
	})

	c, err := Open(ctx, Config{DataDir: t.TempDir(), Engine: engine})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	// 1. Create Bot topic with full_access on desktop.
	newReq := localManagementFields("personal.topic.new", map[string]string{
		"cwd":           workDir,
		"approval_mode": harness.ApprovalFullAccess,
	})
	newReq.Fields["expected_revision"] = json.RawMessage("0")
	homeVal, err := c.ManageLocal(ctx, newReq)
	if err != nil {
		t.Fatal(err)
	}
	home := homeVal.(hr.PersonalHome)
	botSessionID := home.MainSessionID

	// 2. Unpaired channel cannot be bound to Bot.
	bindReq := localManagementFields("personal.channel.bind", map[string]string{"instance": "feishu"})
	bindReq.Fields["expected_revision"] = json.RawMessage("1")
	if _, err := c.ManageLocal(ctx, bindReq); err == nil {
		t.Fatal("expected unpaired channel bind to fail")
	}

	// 3. Seed an explicit Bot channel binding directly and verify resolution.
	if _, err := c.service.Store.UpsertBotChannelBinding(ctx, hr.BotChannelBinding{
		Instance:      "feishu",
		Account:       "acct-1",
		Sender:        "owner-1",
		Enabled:       true,
		PushApprovals: true,
		PushFailures:  true,
		AllowNewTopic: true,
	}, home.Revision); err != nil {
		t.Fatal(err)
	}
	target, err := c.resolveBotChannelTarget(ctx, "feishu", "acct-1", "owner-1")
	if err != nil || !target.Bound || target.SessionID != botSessionID || target.Approval != harness.ApprovalFullAccess {
		t.Fatalf("resolveBotChannelTarget = %+v, err=%v", target, err)
	}
	// Non-owner sender must not resolve to Bot.
	otherTarget, err := c.resolveBotChannelTarget(ctx, "feishu", "acct-1", "stranger")
	if err != nil || otherTarget.Bound {
		t.Fatalf("stranger resolved to bot: %+v %v", otherTarget, err)
	}

	// 4. Desktop attaches idle to the Bot topic. Channel turn must safely
	// hand off idle ownership, enforce intersection approval (ask < full_access),
	// keep desktop approval intact, and leave PersonalHome ready.
	desktopOwner := hr.NewID()
	if _, err := c.service.Load(ctx, desktopOwner, botSessionID, workDir, false, nil); err != nil {
		t.Fatal(err)
	}
	bridgeCtx := channels.WithBotBridge(ctx, target)
	out, err := c.channelRun(bridgeCtx, botSessionID, workDir, "from-feishu", harness.ApprovalAsk, func(id string) error {
		if id != botSessionID {
			t.Fatalf("expected bot session %s, got %s", botSessionID, id)
		}
		return nil
	})
	if err != nil || out.Status != "completed" || !strings.Contains(out.Text, "bot-reply:from-feishu") {
		t.Fatalf("channelRun idle handoff = %+v, err=%v", out, err)
	}
	mu.Lock()
	if len(observedApprovals) != 1 || observedApprovals[0] != harness.ApprovalAsk {
		mu.Unlock()
		t.Fatalf("expected intersected approval ask, got %v", observedApprovals)
	}
	mu.Unlock()

	// Desktop's persisted approval and PersonalHome eligibility must stay intact.
	afterHome, err := c.service.Store.PersonalHome(ctx)
	if err != nil || afterHome.State != "ready" || afterHome.MainSessionID != botSessionID || afterHome.Session.ApprovalMode != harness.ApprovalFullAccess {
		t.Fatalf("PersonalHome corrupted after channel turn: %+v %v", afterHome, err)
	}

	// Desktop can re-attach cleanly after the channel finishes.
	if _, err := c.service.Load(ctx, desktopOwner, botSessionID, workDir, false, nil); err != nil {
		t.Fatalf("desktop re-attach failed: %v", err)
	}

	// 5. While desktop is actively running a foreground turn, channel must NOT
	// steal ownership and must return a friendly busy notice.
	mu.Lock()
	shouldBlock = true
	mu.Unlock()
	desktopDone := make(chan error, 1)
	go func() {
		_, runErr := c.service.Run(ctx, desktopOwner, botSessionID, []harness.Content{{Type: "text", Text: "desktop-work"}}, func(context.Context, harness.RunEvent) error { return nil }, nil)
		desktopDone <- runErr
	}()
	select {
	case <-turnStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("desktop turn did not start")
	}

	busyOut, busyErr := c.channelRun(bridgeCtx, botSessionID, workDir, "im-while-busy", harness.ApprovalAuto, func(string) error { return nil })
	if !errors.Is(busyErr, harness.ErrBusy) || !strings.Contains(busyOut.Attention, "桌面端正在处理") {
		t.Fatalf("expected busy rejection while desktop active: out=%+v err=%v", busyOut, busyErr)
	}
	close(blockTurn)
	if err := <-desktopDone; err != nil {
		t.Fatalf("desktop turn failed: %v", err)
	}
	mu.Lock()
	shouldBlock = false
	mu.Unlock()

	// 6. /new from bound channel advances PersonalHome when allow_new_topic=true,
	// and is refused when allow_new_topic=false.
	denyTarget := target
	denyTarget.AllowNewTopic = false
	denyOut, err := c.channelRun(channels.WithBotBridge(ctx, denyTarget), botSessionID, workDir, "/new", harness.ApprovalAuto, func(string) error { return nil })
	if err != nil || denyOut.SessionID != botSessionID || !strings.Contains(denyOut.Text, "不允许") {
		t.Fatalf("expected /new refusal when allow_new_topic=false: %+v %v", denyOut, err)
	}
	var boundNewID string
	newOut, err := c.channelRun(bridgeCtx, botSessionID, workDir, "/new", harness.ApprovalAuto, func(id string) error {
		boundNewID = id
		return nil
	})
	if err != nil || boundNewID == "" || boundNewID == botSessionID || newOut.SessionID != boundNewID {
		t.Fatalf("expected /new to create new bot topic: %+v %v", newOut, err)
	}
	switchedHome, err := c.service.Store.PersonalHome(ctx)
	if err != nil || switchedHome.MainSessionID != boundNewID || len(switchedHome.PastSessions) != 1 || switchedHome.PastSessions[0].SessionID != botSessionID {
		t.Fatalf("PersonalHome after /new = %+v, err=%v", switchedHome, err)
	}

	// 7. Alert dedupe: non-Bot session produces 0 alerts; Bot session alerts
	// respect push flags (no paired live channel transport needed to verify scope).
	if n, err := c.NotifyBotChannelAlert(ctx, "failure", "non-bot-session", "task-1", 1, "boom"); err != nil || n != 0 {
		t.Fatalf("non-bot alert should be ignored: n=%d err=%v", n, err)
	}
}
