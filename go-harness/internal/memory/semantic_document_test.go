package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func (s semanticFixture) document(t *testing.T, m InputSnapshot, id, tool string, parts []harness.Content, truncated bool) int64 {
	t.Helper()
	r := harness.ToolReceipt{SessionID: m.SessionID, RunID: m.RunID, ToolCallID: id, ToolName: tool, State: harness.ReceiptCompleted, Version: 3, Result: parts, ResultTruncated: truncated}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	event, err := json.Marshal(harness.RunEvent{Kind: "tool_end", Status: "completed", SessionID: r.SessionID, RunID: r.RunID, ToolName: tool, ToolCallID: id, Receipt: &r, Content: parts})
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	err = transact(t.Context(), s.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO harness_tool_receipts VALUES(?,?,?,?,?,?)", r.RunID, id, r.SessionID, r.State, r.Version, raw); err != nil {
			return err
		}
		result, err := tx.Exec("INSERT INTO harness_events(run_id,session_id,event) VALUES(?,?,?)", r.RunID, r.SessionID, event)
		if err != nil {
			return err
		}
		seq, err = result.LastInsertId()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func TestSemanticDocumentBoundReceiptAndRewind(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	read := s.accept(t, "chat", "read", "读一遍项目约定")
	seq := s.document(t, read, "read-1", "read_file", []harness.Content{{Type: "text", Text: `{"version":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","offset":0,"next_offset":0,"truncated":false,"content":"  上线前检查日志。\n"}`}}, false)
	auth := s.accept(t, "chat", "remember", "把刚才文件中的发布约定保存在项目记忆")
	doc, err := s.SemanticToolSource(ctx, auth, "read-1")
	if err != nil || doc.InputID != read.InputID || doc.Text != "  上线前检查日志。\n" || doc.Ref == "" {
		t.Fatalf("previous file source %+v %v", doc, err)
	}
	d := SemanticDecision{Action: "create", SourceKind: "external", Content: doc.Text, Verbatim: true}
	if _, err = s.ProposeSemantic(ctx, auth, s.project, d); err == nil {
		t.Fatal("external content without native source")
	}
	d.SourceRef = doc.Ref
	d.SourceInputID = "fake"
	if _, err = s.ProposeSemantic(ctx, auth, s.project, d); err == nil {
		t.Fatal("wrong source input")
	}
	d.SourceInputID = ""
	d.Content = "不是原文"
	if _, err = s.ProposeSemantic(ctx, auth, s.project, d); err == nil {
		t.Fatal("unverified verbatim excerpt")
	}
	d.Content = doc.Text
	c, err := s.ProposeSemantic(ctx, auth, s.project, d)
	if err != nil || c.Decision.SourceInputID != read.InputID {
		t.Fatalf("proposal %+v %v", c, err)
	}
	later := s.accept(t, "chat", "later", "在下一轮")
	if _, err = s.SemanticToolSource(ctx, later, "read-1"); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("older than previous: %v", err)
	}
	other := s.accept(t, "other", "cross", "另一个聊天")
	if _, err = s.SemanticToolSource(ctx, other, "read-1"); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("other chat: %v", err)
	}
	if _, err = s.db.Exec("INSERT INTO harness_conversation_hidden_events VALUES(?,?,?)", "chat", seq, seq); err != nil {
		t.Fatal(err)
	}
	view, err := s.GetManagedSemanticCandidate(ctx, "chat", auth.ProfileID, []Scope{s.project}, c.ID)
	if err != nil || view.Status != "conflict" || view.Decision.Content != "" {
		t.Fatalf("hidden document preview %+v %v", view, err)
	}
}

func TestSemanticDocumentRejectsUnusableResults(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	m := s.accept(t, "s", "docs", "读取这些材料")
	text := func(body string) []harness.Content {
		return []harness.Content{{Type: "text", Text: "Source: https://example.test/a\n\n" + body}}
	}
	for _, tc := range []struct {
		id, tool  string
		parts     []harness.Content
		truncated bool
	}{
		{"side-effect", "execute", text("ordinary output"), false},
		{"secret", "web_fetch", text("密码是 private-value"), false},
		{"binary", "web_fetch", []harness.Content{{Type: "image", Data: "YWJj"}}, false},
		{"large", "web_fetch", text(strings.Repeat("x", maxSemanticDocumentBytes+1)), false},
		{"partial", "web_fetch", text("partial"), true},
		{"truncated-file", "read_file", []harness.Content{{Type: "text", Text: `{"version":"v","content":"partial","truncated":true}`}}, false},
		{"nulls", "web_fetch", text("a\x00b"), false},
	} {
		s.document(t, m, tc.id, tc.tool, tc.parts, tc.truncated)
		if _, err := s.SemanticToolSource(ctx, m, tc.id); err == nil {
			t.Fatalf("accepted %s", tc.id)
		}
	}
	s.document(t, m, "repeat", "web_fetch", text("first"), false)
	auth := s.accept(t, "s", "second", "刚读的文章")
	s.document(t, auth, "repeat", "web_fetch", text("second"), false)
	if _, err := s.SemanticToolSource(ctx, auth, "repeat"); err == nil {
		t.Fatal("ambiguous call id")
	}
}

func TestSemanticDocumentDefaultRequiresExactlyOneVisibleEligibleResult(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	m := s.accept(t, "chat", "first", "读取发布事项")
	expectMissing := func(source InputSnapshot, hint string) {
		t.Helper()
		if _, err := s.SemanticToolSource(ctx, source, hint); !errors.Is(err, harness.ErrNotFound) {
			t.Fatalf("hint %q unexpectedly resolved: %v", hint, err)
		}
	}
	expectMissing(m, "")
	text := func(body string) []harness.Content {
		return []harness.Content{{Type: "text", Text: "Source: https://example.test/release\n\n" + body}}
	}
	first := s.document(t, m, "release", "web_fetch", text("先做回滚演练。"), false)
	s.document(t, m, "secret", "web_fetch", text("token=very-private-value"), false)
	s.document(t, m, "image", "web_fetch", []harness.Content{{Type: "image", Data: "YWJj"}}, false)
	s.document(t, m, "partial", "web_fetch", text("partial"), true)
	selected, err := s.SemanticToolSource(ctx, m, "")
	exact, exactErr := s.SemanticToolSource(ctx, m, "release")
	if err != nil || exactErr != nil || selected != exact || selected.InputID != m.InputID || selected.Text != "先做回滚演练。" {
		t.Fatalf("unique %+v %v exact %+v %v", selected, err, exact, exactErr)
	}
	expectMissing(m, "incorrect-id")
	s.document(t, m, "other", "web_fetch", text("另一个规范。"), false)
	expectMissing(m, "")
	later := s.accept(t, "chat", "second", "把刚才的文件做成项目记忆")
	expectMissing(later, "")
	if _, err = s.db.Exec("INSERT INTO harness_conversation_hidden_events VALUES(?,?,?)", m.SessionID, first, first); err != nil {
		t.Fatal(err)
	}
	second, err := s.SemanticToolSource(ctx, later, "")
	if err != nil || second.Text != "另一个规范。" || second.InputID != m.InputID {
		t.Fatalf("only visible prior %+v %v", second, err)
	}
	s.document(t, later, "current", "web_fetch", text("第三个规范。"), false)
	expectMissing(later, "")
	chosen, err := s.SemanticToolSource(ctx, later, "current")
	if err != nil || chosen.InputID != later.InputID {
		t.Fatalf("explicit source amid alternatives %+v %v", chosen, err)
	}
}
