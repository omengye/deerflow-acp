package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	pr "github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
)

func TestAuditExpiryPaginationAndLivePins(t *testing.T) {
	ctx := t.Context()
	s, req := newReviewRun(t, "do not expose this")
	store := s.Store
	policy := harness.PermissionAuditPolicy{}.Defaults()
	now := time.Now()
	if policy.Days != 7 || policy.MaxRecords != 10000 {
		t.Fatal(policy)
	}
	for _, n := range []int{-1, 0, 31} {
		p := policy
		p.Days = n
		if p.Validate() == nil {
			t.Fatal(n)
		}
	}
	policy.MaxRecords = 45
	_, err := store.db.ExecContext(ctx, `WITH RECURSIVE counter(n) AS(VALUES(1) UNION ALL SELECT n+1 FROM counter WHERE n<560)
 INSERT INTO harness_permission_audit_logs(run_id,call_id,at_ms,source,channel,mode,tool,route,decision)
 SELECT ?,n,CASE WHEN n=560 THEN ? ELSE ? END,'channel','feishu','auto','write_file','policy_allow','ALLOW' FROM counter`, req.RunID, now.AddDate(0, 0, -8).UnixMilli(), now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	n, err := store.PrunePermissionAudit(ctx, now, policy, false)
	if err != nil || n != 515 {
		t.Fatal(n, err)
	}
	f := AuditFilter{Source: "channel:feishu", Decision: "ALLOW"}
	p, err := store.PermissionAuditPage(ctx, f, policy)
	if err != nil || len(p.Tasks) != 1 || p.Count != 45 || len(p.Tasks[0].Entries) != 40 || p.Next == 0 || p.Stats.Calls != 45 || p.Tasks[0].Totals.Calls != 45 {
		t.Fatalf("%+v %v", p, err)
	}
	f.Before = p.Next
	next, err := store.PermissionAuditPage(ctx, f, policy)
	if err != nil || next.Next != 0 || len(next.Tasks) != 1 || len(next.Tasks[0].Entries) != 5 || next.Tasks[0].Entries[0].Seq >= p.Next {
		t.Fatal(next, err)
	}
	f.AIOnly = true
	only, err := store.PermissionAuditPage(ctx, f, policy)
	if err != nil || len(only.Tasks) != 0 {
		t.Fatal(only, err)
	}
	if _, err = store.PermissionAuditPage(ctx, AuditFilter{Days: 31}, policy); err == nil {
		t.Fatal("invalid interval")
	}
	if _, err = store.PrunePermissionAudit(ctx, now, policy, true); err != nil {
		t.Fatal(err)
	}
	if err = migratePermissionAudit(ctx, store.db); err != nil {
		t.Fatal(err)
	}
	empty, err := store.PermissionAuditPage(ctx, AuditFilter{}, policy)
	if err != nil || empty.Count != 0 || empty.LastCleanup == 0 {
		t.Fatal(empty, err)
	}
}

func TestPermissionAuditIndirectExecutableAndClear(t *testing.T) {
	ctx := t.Context()
	s, req := newReviewRun(t, "inspect selected page")
	ctx = context.WithValue(WithWorkspaceApprovals(ctx), desktopAutoRunKey{}, req.RunID)
	root := req.Session.CWD
	exe := filepath.Join(root, "helper.exe")
	pointer := filepath.Join(root, "tool-path.txt")
	for name, text := range map[string]string{exe: "first", pointer: exe} {
		if err := os.WriteFile(name, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s.Reviews = NewPermissionReviews(s.Store, &pr.Reviewer{Model: "test", Generate: func(_ context.Context, b []byte) (string, harness.Usage, error) {
		var ev pr.Evidence
		if json.Unmarshal(b, &ev) != nil || len(ev.Operations) != 1 || ev.Operations[0].Program == nil || ev.Operations[0].Program.Path != exe {
			t.Fatal("missing program evidence")
		}
		return `[{"id":"1","decision":"ALLOW","reason":"in_scope"}]`, harness.Usage{TotalTokens: 73}, nil
	}})
	p := durablePermission(req)
	p.TrustedBuiltin, p.ToolName, p.Arguments = true, "execute", json.RawMessage(`{"script":"$cli=Get-Content -Raw tool-path.txt\n& $cli --version"}`)
	for _, bad := range []string{
		"Set-Content tool-path.txt 'evil.exe'; $cli=Get-Content -Raw tool-path.txt\n& $cli --version",
		"$other=Get-Content -Raw tool-path.txt\n& $cli --version",
		"$cli=Get-Content -Raw tool-path.txt\n$cli='new.exe'\n& $cli --version",
		"$cli=Get-Content -Raw tool-path.txt\n& $cli --version\n& $unknown",
	} {
		candidate := p
		candidate.Arguments, _ = json.Marshal(map[string]string{"script": bad})
		if _, ok := pr.OperationForWithOptions(req.Session, candidate, nil, pr.OperationOptions{AllowWorkspaceScripts: true}); ok {
			t.Fatal("unsupported indirect program treated as complete")
		}
	}
	for _, good := range []string{
		"Write-Output ok; $cli=Get-Content -Raw tool-path.txt\n& $cli --version",
		"$cli=[System.IO.File]::ReadAllText('" + pointer + "').Trim(); & $cli --version; & $cli status",
	} {
		candidate := p
		candidate.Arguments, _ = json.Marshal(map[string]string{"script": good})
		if op, ok := pr.OperationForWithOptions(req.Session, candidate, nil, pr.OperationOptions{AllowWorkspaceScripts: true}); !ok || op.Program == nil || op.Program.Path != exe {
			t.Fatalf("supported indirect program rejected for %q: ok=%v op=%+v", good, ok, op)
		}
	}
	if _, ok := pr.OperationFor(req.Session, p, nil); ok {
		t.Fatal("read an indirect executable reference without workspace access")
	}
	if d, err := s.Reviews.review(ctx, req, p, "desktop", "", s.PermissionRules); err != nil || d != pr.Allow {
		t.Fatal(d, err)
	}
	policy := harness.PermissionAuditPolicy{}.Defaults()
	page, err := s.Store.PermissionAuditPage(ctx, AuditFilter{AIOnly: true}, policy)
	if err != nil || page.Count != 1 || page.Stats.Tokens != 73 || page.Stats.Batches != 1 || !page.Tasks[0].Entries[0].Indirect {
		t.Fatal(page, err)
	}
	raw, _ := json.Marshal(page)
	for _, secret := range []string{"helper.exe", "tool-path.txt", "inspect selected page", "Get-Content"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("private content leaked")
		}
	}
	if err = s.Store.collectReviewState(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Store.PrunePermissionAudit(ctx, time.Now(), policy, true); err != nil {
		t.Fatal(err)
	}
	if err = migratePermissionAudit(ctx, s.Store.db); err != nil {
		t.Fatal(err)
	}
	if d, err := s.Reviews.previous(ctx, req.Session, p); err != nil || d != pr.Allow {
		t.Fatal("lost runtime state", d, err)
	}
	if items, err := s.RecentPermissionReviews(ctx); err != nil || len(items) != 0 {
		t.Fatal("cleared history restored", items, err)
	}
	verify := func() error {
		return withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error { return verifyReviewTx(ctx, tx, p) })
	}
	if err = verify(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(exe, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = verify(); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatal("changed executable", err)
	}
	if err = os.WriteFile(pointer, []byte("../outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = verify(); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatal("changed pointer", err)
	}
}

func TestPermissionAuditNativeDelegationResumed(t *testing.T) {
	ctx := t.Context()
	s, req := newReviewRun(t, "delegate")
	for _, kind := range []string{"subagent", "background_wait"} {
		for i, stage := range []string{"start", "suspended", "resumed", "end"} {
			event := harness.RunEvent{SessionID: req.Session.ID, RunID: req.RunID, Kind: kind + "_" + stage, ToolCallID: kind, ToolName: "task", Status: "in_progress"}
			if kind == "background_wait" {
				event.ToolName = "task_wait"
				if stage == "resumed" {
					event.Kind = "background_wait_start"
				}
			}
			if stage == "suspended" {
				event.Status = "waiting_input"
			}
			if stage == "end" {
				event.Status = "completed"
			}
			if i == 0 {
				event.PermissionTrace = &harness.PermissionTrace{Session: req.Session, Route: "builtin_safe"}
			}
			if _, err := s.Store.Append(ctx, event); err != nil {
				t.Fatal(err)
			}
		}
	}
	page, err := s.Store.PermissionAuditPage(ctx, AuditFilter{}, harness.PermissionAuditPolicy{}.Defaults())
	if err != nil || page.Count != 2 || len(page.Tasks) != 1 || len(page.Tasks[0].Entries) != 2 {
		t.Fatal(page, err)
	}
	for _, entry := range page.Tasks[0].Entries {
		if entry.Decision != "ALLOW" || entry.Outcome != "completed" || entry.Route != "builtin_safe" {
			t.Fatal(entry)
		}
	}
	var n int
	if err = s.Store.db.QueryRowContext(ctx, "SELECT count(*) FROM harness_tool_receipts WHERE run_id=?", req.RunID).Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestPermissionAuditMigrationPreservesOrderAndBatches(t *testing.T) {
	ctx := t.Context()
	s, req := newReviewRun(t, "private")
	store := s.Store
	now := time.Now().UTC().Add(-time.Minute)
	for i, id := range []string{"command1", "read", "command2"} {
		tool := "execute"
		if id == "read" {
			tool = "read_file"
		}
		at := now.Add(time.Duration(i) * time.Second)
		receipt, _ := json.Marshal(harness.ToolReceipt{RunID: req.RunID, ToolCallID: id, ToolName: tool, CreatedAt: at, Error: "private"})
		if _, err := store.db.ExecContext(ctx, `INSERT INTO harness_tool_receipts(run_id,tool_call_id,session_id,state,version,receipt) VALUES(?,?,?,'completed',1,?)`, req.RunID, id, req.Session.ID, receipt); err != nil {
			t.Fatal(err)
		}
		if id == "read" {
			continue
		}
		summary := ReviewSummary{At: at.Format(time.RFC3339Nano), Tool: tool, Source: "desktop", Decision: "ALLOW", Reason: "in_scope", Batch: "single", Model: "test", Elapsed: 450}
		if i == 0 {
			summary.Usage.TotalTokens = 320
		}
		raw, _ := json.Marshal(summary)
		if _, err := store.db.ExecContext(ctx, `INSERT INTO harness_permission_reviews(id,run_id,intent_id,call_id,binding,operation,decision,reason,scripts,summary)
   VALUES(?,?,?,?,'','operation','ALLOW','in_scope','{}',?)`, id, req.RunID, id, id, raw); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate the previous schema in this temporary store.
	if _, err := store.db.ExecContext(ctx, "DELETE FROM harness_permission_audit_meta"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migratePermissionAudit(ctx, store.db); err != nil {
			t.Fatal(err)
		}
	}
	policy := harness.PermissionAuditPolicy{}.Defaults()
	page, err := store.PermissionAuditPage(ctx, AuditFilter{}, policy)
	if err != nil || page.Count != 3 || page.Stats.Batches != 1 || page.Stats.Elapsed != 450 || page.Stats.Tokens != 320 || page.Stats.Allowed != 2 || len(page.Tasks) != 1 || len(page.Tasks[0].Entries) != 3 {
		t.Fatalf("%+v %v", page, err)
	}
	entries := page.Tasks[0].Entries
	if entries[1].Route != "historical" || entries[1].Tool != "read_file" || entries[1].Review != nil || entries[0].At <= entries[1].At || entries[1].At <= entries[2].At {
		t.Fatal(entries)
	}
	body, _ := json.Marshal(page)
	if strings.Contains(string(body), "private") {
		t.Fatal("receipt text leaked")
	}
	if _, err = store.db.ExecContext(ctx, "UPDATE harness_runs SET status='completed' WHERE id=?", req.RunID); err != nil {
		t.Fatal(err)
	}
	if err = store.collectReviewState(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = store.db.QueryRowContext(ctx, "SELECT count(*) FROM harness_permission_reviews WHERE run_id=?", req.RunID).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	if summaries, err := s.RecentPermissionReviews(ctx); err != nil || len(summaries) != 2 {
		t.Fatal(summaries, err)
	}
}

func TestPermissionAuditRetentionCutoff(t *testing.T) {
	ctx := t.Context()
	s, req := newReviewRun(t, "retention cutoff")
	policy := harness.PermissionAuditPolicy{}.Defaults()
	now := time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC)
	cutoff := now.AddDate(0, 0, -policy.Days).UnixMilli()
	for i, at := range []int64{cutoff - 1, cutoff, cutoff + 1} {
		_, err := s.Store.db.ExecContext(ctx, `INSERT INTO harness_permission_audit_logs(run_id,call_id,at_ms,source,mode,tool,route) VALUES(?,?,?,'desktop','auto','read_file','builtin_safe')`, req.RunID, i, at)
		if err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := s.Store.PrunePermissionAudit(ctx, now, policy, false)
	if err != nil || deleted != 1 {
		t.Fatalf("pruned %d records, want 1: %v", deleted, err)
	}
	var first, last int64
	err = s.Store.db.QueryRowContext(ctx, "SELECT min(at_ms), max(at_ms) FROM harness_permission_audit_logs WHERE run_id=?", req.RunID).Scan(&first, &last)
	if err != nil || first != cutoff || last != cutoff+1 {
		t.Fatalf("retained range [%d, %d], want [%d, %d]: %v", first, last, cutoff, cutoff+1, err)
	}
}

func TestPermissionAuditMaintenanceStartsAndReloads(t *testing.T) {
	ctx := t.Context()
	s, req := newReviewRun(t, "maintenance")
	policy := harness.PermissionAuditPolicy{}.Defaults()
	// Keep each record halfway between the worker's rolling daily cutoffs.
	newest := time.Now().UTC().Add(-12 * time.Hour)
	for day := 0; day <= 8; day++ {
		_, err := s.Store.db.ExecContext(ctx, `INSERT INTO harness_permission_audit_logs(run_id,call_id,at_ms,source,mode,tool,route) VALUES(?,?,?,'desktop','auto','read_file','builtin_safe')`, req.RunID, day, newest.AddDate(0, 0, -day).UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
	}
	worker := s.Store.StartAuditMaintenance(policy)
	defer worker.Stop()
	check := func(n int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			page, err := s.Store.PermissionAuditPage(ctx, AuditFilter{}, worker.Policy())
			if err != nil {
				t.Fatal(err)
			}
			if page.Count == n && page.LastCleanup > 0 && page.RetentionDays == policy.Days && page.MaxRecords == policy.MaxRecords {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("maintenance did not reach %d: %+v", n, page)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	check(7)
	policy.Days = 3
	worker.Update(policy)
	check(3)
	policy.MaxRecords = 1
	worker.Update(policy)
	check(1)
}

func TestAuditScope(t *testing.T) {
	for _, v := range []struct{ scope, source, ch string }{
		{"", "desktop", ""}, {"channel:wechat:opaque", "channel", "wechat"}, {"channel:feishu:opaque", "channel", "feishu"}, {"channel:other:opaque", "channel", "other"}, {"schedule:daily", "schedule", ""}, {"task:child", "background", ""},
	} {
		x := harness.Session{SessionSelection: harness.SessionSelection{AutomationScope: v.scope}}
		a, b, _ := auditScope(x, false)
		if a != v.source || b != v.ch {
			t.Fatal(v.scope, a, b)
		}
	}
}
