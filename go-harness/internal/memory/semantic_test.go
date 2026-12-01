package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Use the real input acceptance and SQLite transaction boundaries across turns.
type semanticFixture struct {
	*Store
	global, project Scope
	cwd             string
}

func TestSemanticPreviousVerbatimAndRewind(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	body := "\n  make release  \n"
	first := s.accept(t, "s", "source", body)
	if _, err := s.PreviousUserMemoryInput(ctx, first); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("first turn %v", err)
	}
	final, err := s.db.Exec("INSERT INTO harness_events(run_id,session_id,event) VALUES(?,?,?)", first.RunID, first.SessionID, `{"kind":"text_delta","text":"  A. run\n  B. test\n"}`)
	if err != nil {
		t.Fatal(err)
	}
	finalSequence, err := final.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	m := s.accept(t, "s", "request", "把上一条命令原样存到项目笔记。")
	prior, err := s.PreviousUserMemoryInput(ctx, m)
	if err != nil || prior.InputID != first.InputID {
		t.Fatalf("previous %+v %v", prior, err)
	}
	exact := SemanticDecision{Action: "create", Scope: WorkspaceScope, SourceKind: "previous_user", SourceInputID: first.InputID, Content: body, Verbatim: true}
	for _, bad := range []SemanticDecision{
		{Action: "create", Content: "\n   ", Verbatim: true},
		{Action: "create", Content: "make install", SourceKind: "previous_user", Verbatim: true},
		{Action: "create", Content: "make release", SourceKind: "previous_user", SourceInputID: "other"},
	} {
		if _, err = s.ApplySemantic(ctx, m, s.project, bad); err == nil {
			t.Fatalf("invalid verbatim/source %+v", bad)
		}
	}
	saved, err := s.ApplySemantic(ctx, m, s.project, exact)
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.Get(ctx, s.project, saved.FactID)
	if err != nil || f.Content != body {
		t.Fatalf("literal %q %v", f.Content, err)
	}
	// The previous assistant's text is validated again at confirmation, even
	// when only its answer was hidden and the authorizing user event survives.
	_, err = s.db.Exec("INSERT INTO harness_conversation_hidden_events VALUES(?,?,?)", "s", m.Sequence, m.Sequence)
	if err != nil {
		t.Fatal(err)
	}
	future := s.accept(t, "s", "future", "保留上一个回答的清单")
	c, err := s.ProposeSemantic(ctx, future, s.project, SemanticDecision{Action: "create", Content: "  A. run\n  B. test\n", SourceKind: "previous_assistant", SourceInputID: first.InputID, Verbatim: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO harness_conversation_hidden_events VALUES(?,?,?)", "s", finalSequence, finalSequence); err != nil {
		t.Fatal(err)
	}
	preview, err := s.GetManagedSemanticCandidate(ctx, "s", future.ProfileID, []Scope{s.project}, c.ID)
	if err != nil || preview.Status != "conflict" || preview.Decision.Content != "" {
		t.Fatalf("preview after rewind %+v %v", preview, err)
	}
	result, err := s.ResolveManagedSemanticCandidate(ctx, "s", future.ProfileID, []Scope{s.project}, c.ID, 1, true)
	if err != nil || result.Status != "conflict" || result.Receipt != nil {
		t.Fatalf("hidden answer %+v %v", result, err)
	}
	if _, err = s.ApplySemantic(ctx, m, s.project, exact); !errors.Is(err, ErrSourceSuperseded) {
		t.Fatalf("hidden request %v", err)
	}
	if _, err = s.db.Exec("DELETE FROM memory_inputs WHERE input_id=?", first.InputID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PreviousUserMemoryInput(ctx, future); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("previous snapshot unavailable %v", err)
	}
}

func TestSemanticCandidateExpirationCancellationAndTargetConflict(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	base := s.accept(t, "s", "base", "记得我偏好 Markdown。")
	seed, err := s.ApplySemantic(ctx, base, s.global, SemanticDecision{Action: "create", Category: "preference", Content: "偏好 Markdown。"})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"cancelled", "expired", "conflict", "rewind", "confirmed"} {
		m := s.accept(t, "s", "proposal-"+mode, "把我的格式偏好改成表格。")
		f, err := s.Get(ctx, s.global, seed.FactID)
		if err != nil {
			t.Fatal(err)
		}
		d := SemanticDecision{Action: "update", FactID: f.ID, ExpectedRevision: f.Revision, Category: "preference", Content: "偏好表格。"}
		c, err := s.ProposeSemantic(ctx, m, s.global, d)
		if err != nil {
			t.Fatal(err)
		}
		switch mode {
		case "expired":
			_, err = s.db.Exec("UPDATE memory_semantic_candidates SET expires_at=0 WHERE id=?", c.ID)
		case "conflict":
			u := s.accept(t, "s", "intervening", "现在改用表单。")
			d.Content = "偏好表单。"
			_, err = s.ApplySemantic(ctx, u, s.global, d)
		case "rewind":
			_, err = s.db.Exec("INSERT INTO harness_conversation_hidden_events VALUES(?,?,?)", "s", m.Sequence, m.Sequence)
		}
		if err != nil {
			t.Fatal(err)
		}
		if mode == "conflict" || mode == "rewind" {
			preview, err := s.GetManagedSemanticCandidate(ctx, "s", m.ProfileID, []Scope{s.global}, c.ID)
			if err != nil || preview.Status != "conflict" || preview.Decision.Content != "" {
				t.Fatalf("stale target preview %+v %v", preview, err)
			}
		}
		result, err := s.ResolveManagedSemanticCandidate(ctx, "s", m.ProfileID, []Scope{s.global}, c.ID, 1, mode != "cancelled")
		want := mode
		if mode == "rewind" {
			want = "conflict"
		}
		if err != nil || result.Status != want || result.Decision.Content != "" || (result.Receipt != nil) != (mode == "confirmed") {
			t.Fatalf("%s %+v %v", mode, result, err)
		}
		if mode == "confirmed" {
			f, err := s.Get(ctx, s.global, seed.FactID)
			if err != nil || f.Category != "preference" || f.Content != d.Content || f.Source.ActorID != PersonalManagementActor || result.Receipt.FactID != seed.FactID {
				t.Fatalf("managed edit %+v %v", f, err)
			}
		}
	}
}

func TestSemanticNoChangeSuppressesStaging(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	m := s.accept(t, "s", "skip", "我在北京这句话不用保存。")
	scope := s.project
	_, err := s.db.Exec(`INSERT INTO memory_staged_facts(run_id,input_id,attempt_id,ordinal,scope_key,scope_kind,workspace,subject,agent,scope_revision,content,category,confidence,source_id,source_event_sequence,policy_version)
 VALUES(?,?,'att',0,?,?,?,?,?,0,'曾提到北京','project',1,'model-fact',?,?)`, m.RunID, m.InputID, scope.key, scope.kind, scope.workspace, scope.subject, scope.agent, m.Sequence, ExtractionPolicyV2)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RecordSemanticNoChange(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err = s.RecordSemanticNoChange(ctx, m); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ApplySemantic(ctx, m, scope, SemanticDecision{Action: "create", Content: "北京"}); err == nil {
		t.Fatal("changed finalized decision")
	}
	if _, err = s.ProposeSemantic(ctx, m, scope, SemanticDecision{Action: "create", Content: "北京"}); err == nil {
		t.Fatal("proposed after no change")
	}
	if _, err = s.SemanticInputReceipt(ctx, m); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("no_change receipt: %v", err)
	}
	err = transact(ctx, s.db, func(tx *sql.Tx) error {
		n, err := s.SettleStagingTx(ctx, tx, m.RunID, "att", true)
		if n != 0 {
			t.Fatalf("suppressed input promoted %d", n)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.InputDecision(ctx, m.RunID, m.InputID)
	if err != nil || state != "explicit_action" {
		t.Fatalf("input state %q %v", state, err)
	}
}

func TestSemanticConcurrentChoice(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	m := s.accept(t, "s", "choices", "保存在个人还是项目里？")
	group, err := s.ProposeSemanticChoices(ctx, m, []SemanticDecision{{Action: "create", Scope: GlobalScope, Content: "个人条目"}, {Action: "create", Scope: WorkspaceScope, Content: "项目条目"}})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	got := make([]SemanticCandidate, 2)
	errs := make([]error, 2)
	for i, scope := range []Scope{s.global, s.project} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = s.ResolveManagedSemanticCandidate(ctx, "s", m.ProfileID, []Scope{scope}, group[i].ID, 1, true)
		}()
	}
	wg.Wait()
	n := 0
	for i, r := range got {
		if errs[i] == nil && r.Status == "confirmed" {
			n++
		} else if !errors.Is(errs[i], ErrVersionConflict) {
			t.Fatalf("unexpected result %+v %v", r, errs[i])
		}
	}
	if n != 1 {
		t.Fatalf("confirmed %d", n)
	}
}

func newSemanticFixture(t *testing.T) semanticFixture {
	t.Helper()
	s, g := personalStore(t)
	cwd := t.TempDir()
	p, err := NewScope(WorkspaceScope, cwd, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`CREATE TABLE harness_sessions(id TEXT PRIMARY KEY);
 CREATE TABLE harness_runs(id TEXT PRIMARY KEY,input_id TEXT,session_id TEXT,status TEXT,stop_reason TEXT);
 CREATE TABLE harness_inputs(id TEXT PRIMARY KEY,run_id TEXT,content BLOB);
 CREATE TABLE harness_events(sequence INTEGER PRIMARY KEY AUTOINCREMENT,run_id TEXT,session_id TEXT,event BLOB);
 CREATE TABLE harness_tool_receipts(run_id TEXT,tool_call_id TEXT,session_id TEXT,state TEXT,version INTEGER,receipt BLOB,PRIMARY KEY(run_id,tool_call_id));
 CREATE TABLE harness_conversation_hidden_events(session_id TEXT,first_sequence INTEGER,last_sequence INTEGER);`)
	if err != nil {
		t.Fatal(err)
	}
	return semanticFixture{s, g, p, cwd}
}

func (s semanticFixture) accept(t *testing.T, session, id, text string) InputSnapshot {
	t.Helper()
	ctx := t.Context()
	req := harness.RunRequest{RunID: "run/" + id, InputID: id, Session: harness.Session{ID: session, CWD: s.cwd}, Input: []harness.Content{{Type: "text", Text: text}}}
	raw, err := json.Marshal(req.Input)
	if err != nil {
		t.Fatal(err)
	}
	event, err := json.Marshal(harness.RunEvent{RunID: req.RunID, SessionID: session, Kind: "user_message", Content: req.Input})
	if err != nil {
		t.Fatal(err)
	}
	err = transact(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT OR IGNORE INTO harness_sessions(id) VALUES(?)", session); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO harness_runs VALUES(?,?,?,'completed','end_turn')", req.RunID, id, session); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO harness_inputs VALUES(?,?,?)", id, req.RunID, raw); err != nil {
			return err
		}
		result, err := tx.Exec("INSERT INTO harness_events(run_id,session_id,event) VALUES(?,?,?)", req.RunID, session, event)
		if err != nil {
			return err
		}
		seq, err := result.LastInsertId()
		if err != nil {
			return err
		}
		return s.CaptureInputTx(ctx, tx, req, seq, raw, s.global.subject, []Scope{s.global, s.project}, true, true)
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.InputSnapshot(ctx, req.RunID, id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSemanticCanonicalContentAndReplay(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	m := s.accept(t, "s", "one", "再记一下，以后我发送的微信公众号文章链接，使用opencli技能去阅读文章内容")
	d := SemanticDecision{Action: "create", Category: "preference", Content: "用户发来微信公众号文章链接时，使用 opencli 阅读正文。"}
	r, err := s.ApplySemantic(ctx, m, s.global, d)
	if err != nil || r.Status != "saved" || !strings.HasPrefix(r.FactID, "mem-") {
		t.Fatalf("create %+v %v", r, err)
	}
	f, err := s.Get(ctx, s.global, r.FactID)
	if err != nil || f.Content != d.Content || f.Source.PolicyVersion != SemanticNotePolicy {
		t.Fatalf("canonical %+v %v", f, err)
	}
	retry, err := s.ApplySemantic(ctx, m, s.project, SemanticDecision{Action: "create", Content: "改写成另一种形式"})
	if err != nil || retry != r {
		t.Fatalf("retry %+v %v", retry, err)
	}
	fromInput, err := s.SemanticInputReceipt(ctx, m)
	if err != nil || fromInput != r {
		t.Fatalf("input receipt %+v %v", fromInput, err)
	}
	if err = s.RecordSemanticNoChange(ctx, m); err != nil {
		t.Fatal(err)
	}
	state, err := s.SemanticInputDisposition(ctx, m)
	if err != nil || state != "applied" {
		t.Fatalf("disposition %q %v", state, err)
	}
	m2 := s.accept(t, "s", "two", "以后我在甲城工作，你记一下。")
	profile, err := s.ApplySemantic(ctx, m2, s.global, SemanticDecision{Action: "create", Content: "工作地为甲城。"})
	if err != nil {
		t.Fatal(err)
	}
	facts, _, err := s.SnapshotSearch(ctx, s.global, "https://mp.weixin.qq.com/s/random", 5)
	if err != nil || len(facts) != 1 || facts[0].ID != r.FactID {
		t.Fatalf("standing preference %+v %v", facts, err)
	}
	facts, _, err = s.SnapshotSearch(ctx, s.global, "工作地", 2)
	if err != nil || len(facts) != 2 || facts[0].ID != profile.FactID {
		t.Fatalf("topical first %+v %v", facts, err)
	}
}

func TestSemanticBoundUpdatesAndDeleteBarriers(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	early := s.accept(t, "s", "early", "更新我的邮箱")
	seed := s.accept(t, "s", "initial", "我的常用邮箱是 first@example.test，请帮忙记下。")
	first, err := s.ApplySemantic(ctx, seed, s.global, SemanticDecision{Action: "create", Content: "常用邮箱为 first@example.test。"})
	if err != nil {
		t.Fatal(err)
	}
	update := SemanticDecision{Action: "update", FactID: first.FactID, ExpectedRevision: first.Revision, Content: "常用邮箱为 second@example.test。"}
	if _, err = s.ApplySemantic(ctx, early, s.global, update); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("unseen target %v", err)
	}
	current := s.accept(t, "s", "edit", "把我的邮箱改为 second@example.test。")
	if _, err = s.ApplySemantic(ctx, current, s.project, update); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("wrong scope %v", err)
	}
	updated, err := s.ApplySemantic(ctx, current, s.global, update)
	if err != nil || updated.Status != "updated" || updated.FactID != first.FactID || updated.Revision != 2 {
		t.Fatalf("updated %+v %v", updated, err)
	}
	older := s.accept(t, "s", "older", "重新记一下邮箱。")
	forget := s.accept(t, "s", "forget", "那个旧邮箱不用留了。")
	deleted, err := s.ApplySemantic(ctx, forget, s.global, SemanticDecision{Action: "forget", FactID: first.FactID, ExpectedRevision: 2})
	if err != nil || deleted.Status != "forgotten" || !deleted.Barrier {
		t.Fatalf("deleted %+v %v", deleted, err)
	}
	if _, err = s.Get(ctx, s.global, first.FactID); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("still visible %v", err)
	}
	if _, err = s.ApplySemantic(ctx, older, s.global, SemanticDecision{Action: "create", Content: "旧邮箱是 first@example.test。"}); !errors.Is(err, ErrSourceSuperseded) {
		t.Fatalf("deletion barrier %v", err)
	}
	after := s.accept(t, "s", "after", "更新之前的邮箱信息。")
	if _, err = s.ApplySemantic(ctx, after, s.global, update); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("tombstone %v", err)
	}
}

func TestSemanticFreshUniqueRestoreAndAmbiguousTombstones(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	const utterance = "请记住我在北京"
	m := s.accept(t, "s", "first", utterance)
	d := SemanticDecision{Action: "create", Content: "所在地为北京。"}
	first, err := s.ApplySemantic(ctx, m, s.global, d)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(ctx, s.global, first.FactID, 1, Source{ID: "delete-first", Kind: "operator"}); err != nil {
		t.Fatal(err)
	}
	fresh := s.accept(t, "new-chat", "again", utterance)
	d.Content = "用户当前位于北京。"
	r, err := s.ApplySemantic(ctx, fresh, s.global, d)
	if err != nil || r.FactID != first.FactID || r.Revision != 3 {
		t.Fatalf("stable lineage %+v %v", r, err)
	}
	f, err := s.Get(ctx, s.global, r.FactID)
	if err != nil || f.Content != d.Content {
		t.Fatalf("fresh wording %+v %v", f, err)
	}
	other, err := s.Mutate(ctx, s.global, change("another", "different.key", d.Content, 0))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(ctx, s.global, other.FactID, 1, Source{ID: "delete-other", Kind: "operator"}); err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(ctx, s.global, r.FactID, 3, Source{ID: "delete-again", Kind: "operator"}); err != nil {
		t.Fatal(err)
	}
	next := s.accept(t, "s", "new", "新存一个说明")
	unique, err := s.ApplySemantic(ctx, next, s.global, d)
	if err != nil || unique.Revision != 1 || unique.FactID == r.FactID || unique.FactID == other.FactID {
		t.Fatalf("ambiguous deleted target reused %+v %v", unique, err)
	}
}

func TestSemanticFreshRestoreLegacyTypedSlot(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	old := s.accept(t, "s", "old", "请记住我在北京")
	job := Job{RunID: old.RunID, InputID: old.InputID, Sequence: old.Sequence, Text: old.Text}
	r, err := stage5Explicit(t, s.Store, s.global, job, "city", "profile", "北京", "请记住我在北京", 0, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(ctx, s.global, r.FactID, r.Revision, Source{ID: "del", Kind: "operator"}); err != nil {
		t.Fatal(err)
	}
	now := s.accept(t, "s2", "new", "请记住我在北京")
	got, err := s.ApplySemantic(ctx, now, s.global, SemanticDecision{Action: "create", Content: "当前住在北京。"})
	if err != nil || got.FactID != r.FactID || got.Key != "profile.last_reported_location" || got.Revision != 3 {
		t.Fatalf("legacy restore %+v %v", got, err)
	}
}

func TestSemanticProposalAtomicityMutualExclusionAndOwner(t *testing.T) {
	ctx := t.Context()
	s := newSemanticFixture(t)
	m := s.accept(t, "s", "draft", "从刚看过的网页里整理一下阅读偏好，个人或项目都行吗？")
	s.document(t, m, "article", "web_fetch", []harness.Content{{Type: "text", Text: "Source: https://example.test/guide\n\n使用 opencli 阅读公众号文章。"}}, false)
	doc, err := s.SemanticToolSource(ctx, m, "article")
	if err != nil {
		t.Fatal(err)
	}
	a := SemanticDecision{Action: "create", Scope: GlobalScope, Category: "preference", Content: "使用 opencli 阅读公众号文章。", SourceKind: "external", SourceRef: doc.Ref}
	b := SemanticDecision{Action: "create", Scope: WorkspaceScope, Content: "项目内的文章使用 opencli 阅读。", SourceKind: "external", SourceRef: doc.Ref}
	if _, err := s.ApplySemantic(ctx, m, s.global, a); err == nil {
		t.Fatal("direct external write")
	}
	broken := b
	broken.Content = "token=unsafe-value"
	if _, err := s.ProposeSemanticChoices(ctx, m, []SemanticDecision{a, broken}); err == nil {
		t.Fatal("credential preview")
	}
	rows, err := s.SemanticInputCandidates(ctx, m)
	if err != nil || len(rows) != 0 {
		t.Fatalf("partial group %+v %v", rows, err)
	}
	group, err := s.ProposeSemanticChoices(ctx, m, []SemanticDecision{a, b})
	if err != nil || len(group) != 2 || group[0].Decision.Scope != GlobalScope || group[1].Decision.Scope != WorkspaceScope {
		t.Fatalf("group %+v %v", group, err)
	}
	state, err := s.InputDecision(ctx, m.RunID, m.InputID)
	if err != nil || state != "explicit_action" {
		t.Fatalf("automatic learning %q %v", state, err)
	}
	rows, err = s.ProposeSemanticChoices(ctx, m, []SemanticDecision{b})
	if err != nil || len(rows) != 2 || rows[0].ID != group[0].ID || rows[1].ID != group[1].ID {
		t.Fatalf("changed replay %+v %v", rows, err)
	}
	if _, err = s.ResolveSemanticCandidate(ctx, m, s.project, group[1].ID, true); err == nil {
		t.Fatal("same input confirmation")
	}
	if _, err = s.GetManagedSemanticCandidate(ctx, "wrong", m.ProfileID, []Scope{s.project}, group[1].ID); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("wrong session %v", err)
	}
	if _, err = s.ResolveManagedSemanticCandidate(ctx, "s", "other", []Scope{s.project}, group[1].ID, 1, true); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("wrong profile %v", err)
	}
	if _, err = s.ResolveManagedSemanticCandidate(ctx, "s", m.ProfileID, []Scope{s.global}, group[1].ID, 1, true); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("wrong scope %v", err)
	}
	if _, err = s.ResolveManagedSemanticCandidate(ctx, "s", m.ProfileID, []Scope{s.project}, group[1].ID, 99, true); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("wrong version %v", err)
	}
	reopened, err := New(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	confirmed := s.accept(t, "s", "yes", "保存第二项")
	selected, err := reopened.ResolveSemanticCandidate(ctx, confirmed, s.project, group[1].ID, true)
	if err != nil || selected.Status != "confirmed" || selected.Version != 2 || selected.Receipt == nil || selected.Receipt.Scope != WorkspaceScope || selected.Decision.Content != "" {
		t.Fatalf("selected %+v %v", selected, err)
	}
	fromInput, err := s.SemanticInputReceipt(ctx, confirmed)
	if err != nil || fromInput != *selected.Receipt {
		t.Fatalf("confirmation receipt %+v %v", fromInput, err)
	}
	for _, v := range []int64{1, 2} {
		replayed, err := s.ResolveManagedSemanticCandidate(ctx, "s", m.ProfileID, []Scope{s.project}, group[1].ID, v, true)
		if err != nil || replayed.Receipt == nil || *replayed.Receipt != fromInput {
			t.Fatalf("replay %+v %v", replayed, err)
		}
	}
	if _, err = s.ResolveManagedSemanticCandidate(ctx, "s", m.ProfileID, []Scope{s.project}, group[1].ID, 99, true); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("future version %v", err)
	}
	sibling, err := s.GetManagedSemanticCandidate(ctx, "s", m.ProfileID, []Scope{s.global}, group[0].ID)
	if err != nil || sibling.Status != "cancelled" || sibling.Decision.Content != "" {
		t.Fatalf("sibling %+v %v", sibling, err)
	}
	if _, err = s.ResolveManagedSemanticCandidate(ctx, "s", m.ProfileID, []Scope{s.global}, group[0].ID, 1, true); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("sibling confirmation %v", err)
	}
}
