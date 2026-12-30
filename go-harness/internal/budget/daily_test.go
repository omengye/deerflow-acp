package budget

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	_ "modernc.org/sqlite"
)

func openDailyTestLedger(t *testing.T, clock *time.Time) *Ledger {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ledger, err := New(db, Config{Now: func() time.Time { return *clock }})
	if err != nil {
		t.Fatal(err)
	}
	return ledger
}

func TestDailyUsageAcrossRootsAndDays(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	l := openDailyTestLedger(t, &now)

	runModel := func(rootID, opID string, tokens int64, bucket string) {
		t.Helper()
		if err := l.CreateRoot(ctx, RootSpec{RootBudgetID: rootID, SessionID: "s1", RootRunID: rootID}); err != nil {
			t.Fatal(err)
		}
		scope := Scope{RootBudgetID: rootID, MemberID: rootID, SessionID: "s1", AttemptID: rootID + "-a1", Fence: 1}
		if err := l.BeginAttempt(ctx, scope); err != nil {
			t.Fatal(err)
		}
		grant, err := l.ReserveModel(ctx, scope, ModelRequest{OperationID: opID, Digest: opID, InputTokens: tokens / 2, MaxOutputTokens: int(tokens / 2)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.MarkDispatched(ctx, grant); err != nil {
			t.Fatal(err)
		}
		settlement := Settlement{
			Usage:       harness.Usage{InputTokens: tokens / 2, OutputTokens: tokens - tokens/2, TotalTokens: tokens},
			Complete:    true,
			DailyBucket: bucket,
		}
		if _, err := l.Settle(ctx, grant, settlement); err != nil {
			t.Fatal(err)
		}
		// Idempotent replay of the exact same settlement must not double-count daily usage.
		if _, err := l.Settle(ctx, grant, settlement); err != nil {
			t.Fatal(err)
		}
	}

	runModel("root-1", "op-1", 1200, "")
	runModel("root-2", "op-2", 800, DailyBucketProactiveAuto)

	day1 := DayKey(now)
	allSnap, err := l.DailyUsage(ctx, day1, DailyBucketBotAll)
	if err != nil || allSnap.SpentTokens != 2000 || allSnap.ModelCalls != 2 {
		t.Fatalf("bot_all snapshot = %+v, err=%v", allSnap, err)
	}
	proSnap, err := l.DailyUsage(ctx, day1, DailyBucketProactiveAuto)
	if err != nil || proSnap.SpentTokens != 800 || proSnap.ModelCalls != 1 {
		t.Fatalf("proactive snapshot = %+v, err=%v", proSnap, err)
	}

	// Default zero limits must always allow regardless of spend.
	ok, _, err := l.AllowDaily(ctx, day1, DailyBucketProactiveAuto, DailyLimits{}, 999999)
	if err != nil || !ok {
		t.Fatalf("zero limits should allow: ok=%v err=%v", ok, err)
	}

	// Positive token limit blocks when estimated tokens exceed remaining allowance.
	ok, _, err = l.AllowDaily(ctx, day1, DailyBucketProactiveAuto, DailyLimits{MaxTokens: 1000}, 201)
	if err != nil || ok {
		t.Fatalf("expected token cap denial: ok=%v err=%v", ok, err)
	}
	ok, _, err = l.AllowDaily(ctx, day1, DailyBucketProactiveAuto, DailyLimits{MaxTokens: 1000}, 200)
	if err != nil || !ok {
		t.Fatalf("expected token cap allow at boundary: ok=%v err=%v", ok, err)
	}

	// Positive call limit blocks once calls reach MaxModelCalls.
	ok, _, err = l.AllowDaily(ctx, day1, DailyBucketProactiveAuto, DailyLimits{MaxModelCalls: 1}, 0)
	if err != nil || ok {
		t.Fatalf("expected call cap denial: ok=%v err=%v", ok, err)
	}

	// Standalone auxiliary usage accumulates cleanly.
	if err := l.RecordStandaloneDailyUsage(ctx, day1, DailyBucketProactiveAuto, 150, 1); err != nil {
		t.Fatal(err)
	}
	proSnap, err = l.DailyUsage(ctx, day1, DailyBucketProactiveAuto)
	if err != nil || proSnap.SpentTokens != 950 || proSnap.ModelCalls != 2 {
		t.Fatalf("after standalone = %+v, err=%v", proSnap, err)
	}

	// Next calendar day starts fresh.
	now = now.AddDate(0, 0, 1)
	day2 := DayKey(now)
	ok, nextSnap, err := l.AllowDaily(ctx, day2, DailyBucketProactiveAuto, DailyLimits{MaxTokens: 1000, MaxModelCalls: 1}, 500)
	if err != nil || !ok || nextSnap.SpentTokens != 0 || nextSnap.ModelCalls != 0 {
		t.Fatalf("next day should start fresh: ok=%v snap=%+v err=%v", ok, nextSnap, err)
	}
}
