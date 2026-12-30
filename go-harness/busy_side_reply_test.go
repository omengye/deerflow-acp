package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	budgetledger "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

type stubDurableEngine struct{}

func (stubDurableEngine) Run(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
	return harness.RunResult{StopReason: "end_turn"}, nil
}
func (stubDurableEngine) Resume(context.Context, harness.RunRequest, string, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
	return harness.RunResult{StopReason: "end_turn"}, nil
}
func (stubDurableEngine) DurableExecutions() bool { return true }
func (stubDurableEngine) SteeringSupported() bool { return true }

func TestBusySideReplyClassificationAndFallbacks(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()

	c, err := Open(ctx, Config{
		DataDir: t.TempDir(),
		Engine:  stubDurableEngine{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	// Create Bot topic and enable busy_side_reply preference.
	newReq := localManagementFields("personal.topic.new", map[string]string{
		"cwd":           workDir,
		"approval_mode": harness.ApprovalAuto,
	})
	newReq.Fields["expected_revision"] = json.RawMessage("0")
	homeVal, err := c.ManageLocal(ctx, newReq)
	if err != nil {
		t.Fatal(err)
	}
	botID := homeVal.(hr.PersonalHome).MainSessionID

	prefsReq := localManagementRequest("personal.prefs.set")
	prefsReq.Fields["busy_side_reply"] = json.RawMessage("true")
	prefsReq.Fields["expected_revision"] = json.RawMessage("0")
	if _, err := c.ManageLocal(ctx, prefsReq); err != nil {
		t.Fatal(err)
	}

	owner := hr.NewID()
	if _, err := c.service.Load(ctx, owner, botID, workDir, false, nil); err != nil {
		t.Fatal(err)
	}
	// Seed an active foreground execution on botID.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	db := c.store.DB()
	if _, err := db.ExecContext(ctx, `INSERT INTO harness_runs(id,session_id,input_id,status,created_at,updated_at) VALUES('run-1',?,'in-1','running',?,?)`, botID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO harness_inputs(id,run_id,content) VALUES('in-1','run-1','[{"type":"text","text":"build the project"}]')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO harness_executions(run_id,session_id,input_id,status,version,attempt_id,attempt,root_budget_id,config,input_digest,manifest,created_at,updated_at)
 VALUES('run-1',?,'in-1','running',1,'att-1',1,'root-1','{"Model":"main"}','','{}',?,?)`, botID, now, now); err != nil {
		t.Fatal(err)
	}

	// 1. Parser checks.
	if dec, reply, ok := hr.ParseBusyClassification("CHAT\n\"好的，马上告诉你！\""); !ok || dec != hr.BusyDecisionChat || reply != "好的，马上告诉你！" {
		t.Fatalf("ParseBusyClassification CHAT failed: %q %q %v", dec, reply, ok)
	}
	if dec, _, ok := hr.ParseBusyClassification("STEER\n好，改用 B"); !ok || dec != hr.BusyDecisionSteer {
		t.Fatalf("ParseBusyClassification STEER failed: %q %v", dec, ok)
	}
	if dec, reply, ok := hr.ParseBusyClassification("NEW_WORK\n收到，这轮结束后立刻处理。"); !ok || dec != hr.BusyDecisionNewWork || reply == "" {
		t.Fatalf("ParseBusyClassification NEW_WORK failed: %q %q %v", dec, reply, ok)
	}
	if _, _, ok := hr.ParseBusyClassification("nonsense output"); ok {
		t.Fatal("expected unparseable classification to fail")
	}

	// 2. Deterministic progress question does NOT call BusyClassifier.
	calls := 0
	c.service.BusyClassifier = func(_ context.Context, _ hr.BusyClassifyInput) (hr.BusyClassifyResult, error) {
		calls++
		return hr.BusyClassifyResult{Decision: hr.BusyDecisionChat, Reply: "should not run", Called: true}, nil
	}
	_, err = c.service.SubmitSteering(ctx, owner, botID, harness.SteeringRequest{
		RunID: "run-1", ExpectedVersion: 1, RequestID: "req-prog", Text: "进度怎么样了", ProgressReplies: true,
	})
	if err != nil || calls != 0 {
		t.Fatalf("progress question called classifier (%d) or failed: %v", calls, err)
	}

	// 3. CHAT returns answered/side_reply and records daily proactive usage.
	c.service.BusyClassifier = func(_ context.Context, _ hr.BusyClassifyInput) (hr.BusyClassifyResult, error) {
		calls++
		return hr.BusyClassifyResult{
			Decision: hr.BusyDecisionChat,
			Reply:    "这是即时侧答，不会打断主任务。",
			Usage:    harness.Usage{InputTokens: 60, OutputTokens: 40, TotalTokens: 100},
			Called:   true,
		}, nil
	}
	chatRec, err := c.service.SubmitSteering(ctx, owner, botID, harness.SteeringRequest{
		RunID: "run-1", ExpectedVersion: 1, RequestID: "req-chat", Text: "顺便问下 Go 1.24 发布了没", ProgressReplies: true,
	})
	if err != nil || chatRec.Status != "answered" || chatRec.Reply == nil || chatRec.Reply.Kind != "side_reply" || chatRec.QueueFollowup {
		t.Fatalf("CHAT steering = %+v, err=%v", chatRec, err)
	}
	if snap, err := c.budgets.DailyUsage(ctx, "", budgetledger.DailyBucketProactiveAuto); err != nil || snap.SpentTokens != 100 || snap.ModelCalls != 1 {
		t.Fatalf("daily proactive usage = %+v, err=%v", snap, err)
	}

	// 4. STEER falls through to accepted durable steering.
	c.service.BusyClassifier = func(_ context.Context, _ hr.BusyClassifyInput) (hr.BusyClassifyResult, error) {
		return hr.BusyClassifyResult{Decision: hr.BusyDecisionSteer, Reply: "好", Called: true}, nil
	}
	steerRec, err := c.service.SubmitSteering(ctx, owner, botID, harness.SteeringRequest{
		RunID: "run-1", ExpectedVersion: 1, RequestID: "req-steer", Text: "别改旧接口，只加新字段", ProgressReplies: true,
	})
	if err != nil || steerRec.Status != "accepted" || steerRec.Reply != nil {
		t.Fatalf("STEER steering = %+v, err=%v", steerRec, err)
	}

	// 5. NEW_WORK returns answered/queued_ack with QueueFollowup=true.
	c.service.BusyClassifier = func(_ context.Context, _ hr.BusyClassifyInput) (hr.BusyClassifyResult, error) {
		return hr.BusyClassifyResult{Decision: hr.BusyDecisionNewWork, Reply: "收到，当前回合结束后马上帮你查日志。", Called: true}, nil
	}
	newWorkRec, err := c.service.SubmitSteering(ctx, owner, botID, harness.SteeringRequest{
		RunID: "run-1", ExpectedVersion: 1, RequestID: "req-new", Text: "顺便帮我分析下昨天的错误日志", ProgressReplies: true,
	})
	if err != nil || newWorkRec.Status != "answered" || newWorkRec.Reply == nil || newWorkRec.Reply.Kind != "queued_ack" || !newWorkRec.QueueFollowup {
		t.Fatalf("NEW_WORK steering = %+v, err=%v", newWorkRec, err)
	}

	// 6. Classifier error or daily proactive budget cap degrades cleanly to accepted steering.
	c.service.BusyClassifier = func(_ context.Context, _ hr.BusyClassifyInput) (hr.BusyClassifyResult, error) {
		return hr.BusyClassifyResult{Called: true}, errors.New("upstream timeout")
	}
	errRec, err := c.service.SubmitSteering(ctx, owner, botID, harness.SteeringRequest{
		RunID: "run-1", ExpectedVersion: 1, RequestID: "req-err", Text: "超时兜底测试", ProgressReplies: true,
	})
	if err != nil || errRec.Status != "accepted" {
		t.Fatalf("error fallback steering = %+v, err=%v", errRec, err)
	}

	c.service.DailyProactiveLimits = budgetledger.DailyLimits{MaxModelCalls: 1}
	capCalled := false
	c.service.BusyClassifier = func(_ context.Context, _ hr.BusyClassifyInput) (hr.BusyClassifyResult, error) {
		capCalled = true
		return hr.BusyClassifyResult{Decision: hr.BusyDecisionChat, Reply: "nope", Called: true}, nil
	}
	capRec, err := c.service.SubmitSteering(ctx, owner, botID, harness.SteeringRequest{
		RunID: "run-1", ExpectedVersion: 1, RequestID: "req-cap", Text: "超日预算后应跳过辅助模型", ProgressReplies: true,
	})
	if err != nil || capCalled || capRec.Status != "accepted" {
		t.Fatalf("budget cap fallback = %+v capCalled=%v err=%v", capRec, capCalled, err)
	}

	// 7. If run ends during classification, write tx rejects cleanly with execution_ended.
	c.service.DailyProactiveLimits = budgetledger.DailyLimits{}
	c.service.BusyClassifier = func(cCtx context.Context, _ hr.BusyClassifyInput) (hr.BusyClassifyResult, error) {
		_, _ = db.ExecContext(cCtx, `UPDATE harness_executions SET status='completed' WHERE run_id='run-1'`)
		return hr.BusyClassifyResult{Decision: hr.BusyDecisionChat, Reply: "late", Called: true}, nil
	}
	endedRec, err := c.service.SubmitSteering(ctx, owner, botID, harness.SteeringRequest{
		RunID: "run-1", ExpectedVersion: 1, RequestID: "req-ended", Text: "刚好结束", ProgressReplies: true,
	})
	if err != nil || endedRec.Status != "rejected" || endedRec.Reason != "execution_ended" {
		t.Fatalf("ended mid-classification = %+v, err=%v", endedRec, err)
	}
}
