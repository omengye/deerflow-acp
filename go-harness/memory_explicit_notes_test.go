package deerflow

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestExplicitNoteLifecycleThroughTool(t *testing.T) {
	type turn struct {
		user, tool, scope, key, category, source, quote, answer string
		rev                                                     int64
	}
	const email = "我的邮箱是 a@example.org，请记住"
	const update = "把我的邮箱改成 b@example.org"
	const checklist = "1. 检查测试结果\n2. 记录发布版本"
	turns := []turn{
		{user: email, tool: "remember_memory", scope: "global", key: "profile.email", category: "profile", quote: email},
		{user: update, tool: "remember_memory", scope: "global", key: "profile.email", category: "profile", quote: update, rev: 1},
		{user: "请删除我的邮箱", tool: "forget_memory", scope: "global", key: "profile.email", quote: "请删除我的邮箱", rev: 2},
		{user: "列出发布清单", answer: checklist},
		{user: "请记住上面的清单", tool: "remember_memory", scope: "workspace", category: "project", source: "previous_assistant", quote: checklist},
		{user: "发布当日我们只合并修复"},
		{user: "记住我刚才说的", tool: "remember_memory", scope: "workspace", category: "project", source: "previous_user", quote: "发布当日我们只合并修复"},
		{user: "把发布判定整理成项目笔记", answer: "待保存的项目记忆（回复“确认保存”提交）\n所有集成测试通过后才发布"},
		{user: "确认保存", tool: "remember_memory", scope: "workspace", category: "project", quote: "确认保存"},
	}
	var current atomic.Int32
	var called atomic.Bool
	c, session := memoryStage0Client(t, Config{memoryInitialWriteProtocol: personalMemoryWriteProtocolV6, MemorySingleUser: true, PermissionMode: harness.PermissionModeFullAccess}, func(w http.ResponseWriter, r *http.Request) {
		v := turns[current.Load()]
		if v.tool != "" && !called.Swap(true) {
			args := map[string]any{"scope": v.scope, "key": v.key, "category": v.category, "evidence": v.quote, "evidence_source": v.source, "expected_revision": v.rev}
			memoryStage0Completion(t, w, "", v.tool, args)
			return
		}
		answer := v.answer
		if answer == "" {
			answer = "done"
		}
		memoryStage0Completion(t, w, answer, "", nil)
	})
	var inputIDs []string
	for i, v := range turns {
		current.Store(int32(i))
		called.Store(false)
		result, err := c.Run(t.Context(), session.ID, []harness.Content{{Type: "text", Text: v.user}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var id string
		if err := c.store.DB().QueryRow("SELECT input_id FROM harness_runs WHERE id=?", result.Execution.RunID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		inputIDs = append(inputIDs, id)
		if v.tool != "" {
			var status string
			if err := c.store.DB().QueryRow("SELECT state FROM harness_tool_receipts WHERE run_id=? AND tool_call_id=?", result.Execution.RunID, "stage0-"+v.tool).Scan(&status); err != nil || status != string(harness.ReceiptCompleted) {
				t.Fatalf("turn %d status=%q err=%v", i, status, err)
			}
		}
	}
	global, err := c.MemoryFacts(t.Context(), session.ID, harness.MemoryGlobal, "", 20)
	if err != nil || len(global.Facts) != 0 {
		t.Fatalf("deleted facts=%d err=%v", len(global.Facts), err)
	}
	page, err := c.MemoryFacts(t.Context(), session.ID, harness.MemoryWorkspace, "", 20)
	if err != nil || len(page.Facts) != 3 {
		t.Fatalf("workspace facts=%d err=%v", len(page.Facts), err)
	}
	for _, pair := range []struct{ role, id string }{{"previous_assistant", inputIDs[3]}, {"previous_user", inputIDs[5]}, {"previous_assistant", inputIDs[7]}} {
		var n int
		if err := c.store.DB().QueryRow("SELECT count(*) FROM memory_explicit_evidence WHERE source_kind=? AND source_input_id=?", pair.role, pair.id).Scan(&n); err != nil || n != 1 {
			t.Fatalf("missing evidence role=%s count=%d err=%v", pair.role, n, err)
		}
	}
}
