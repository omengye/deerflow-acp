package memory

import (
	"strings"
	"testing"
)

func TestExplicitOpenNotesAndSourceBinding(t *testing.T) {
	for _, tc := range []struct{ name, source, key, value, want string }{
		{"email_suffix", "我的邮箱是 a@example.org，请记住", "profile.email", "a@example.org", "我的邮箱是 a@example.org"},
		{"multiline", "请记住：发布检查清单\n1. 跑单测\n2. 核对发布窗口", "", "", "发布检查清单\n1. 跑单测\n2. 核对发布窗口"},
		{"scoped", "这个项目记一下：周五发布前核对变更记录", "", "", "周五发布前核对变更记录"},
		{"secondary_task", "这个项目记一下：周五发布前核对变更记录，然后帮我检查日志", "", "", "周五发布前核对变更记录"},
		{"ambiguous", "记住这个", "", "", ""},
		{"negative_fact", "请记住我不喜欢过甜的饮料", "", "", "我不喜欢过甜的饮料"},
		{"typed_original_content", "请记住，我在北京", "city", "北京", "用户最近告知所在地是北京。"},
		{"correction", "把我的邮箱改成我的邮箱是 b@example.org", "profile.email", "", "我的邮箱是 b@example.org"},
		{"quote_only_substring", "请记住：工作日报发我个人邮箱", "", "不真实的邮箱", ""},
		{"revoked", "请记住这份资料，算了不要保存", "", "", ""},
		{"attributed", "他说联系人是小王，请记住", "", "", ""},
		{"no_request", "我的邮箱是 a@example.org", "profile.email", "", ""},
		{"secret", "记住我的密码是 hunter234567", "", "", ""},
		{"unrelated_typed_key", "记住我的邮箱是 a@example.org", "profile.name", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := InputSnapshot{InputID: "input", Text: tc.source + "\n"}
			in := WriteRequest{Action: "remember", Key: tc.key, Category: "profile", Value: tc.value, Evidence: tc.source}
			v, err := validateExplicitNote(snap, snap, in, "current")
			if tc.want == "" {
				if err == nil {
					t.Fatal("unbound write accepted")
				}
				return
			}
			if err != nil || v.Content != tc.want || v.Key == "" || v.proof.evidence.inputID != snap.InputID || v.proof.evidence.start != 0 {
				t.Fatalf("note=%+v err=%v", v, err)
			}
		})
	}
}

func TestExplicitScopedDraftReferencesAndLongSections(t *testing.T) {
	for _, req := range []string{"把这份清单记到当前项目", "把上一条回复保存为项目记忆", "确认保存这份草稿"} {
		if !assistantDraftRequested(req) {
			t.Fatal(req)
		}
	}
	for _, req := range []string{"把这份清单记到当前项目", "把上一条回复保存为项目记忆", "这个项目记一下：测试"} {
		if noteScope(req) != WorkspaceScope {
			t.Fatal(req)
		}
	}
	if assistantDraftRequested("他让我把这份清单记到当前项目") || noteScope("确认保存这份草稿") != "" {
		t.Fatal("unbound scope/confirmation")
	}
	a := strings.Repeat("蓝", 1900)
	b := strings.Repeat("黄", 1900)
	auth := InputSnapshot{Text: "请记住：" + a + "\n\n" + b, InputID: "now"}
	in := WriteRequest{Action: "remember", Category: "project", Evidence: auth.Text}
	if _, err := validateExplicitNote(auth, auth, in, "current"); err == nil || !strings.Contains(err.Error(), "note_too_long") {
		t.Fatalf("err=%v", err)
	}
	for _, piece := range []string{a, b} {
		in.Evidence = piece
		v, err := validateExplicitNote(auth, auth, in, "current")
		if err != nil || v.Content != piece {
			t.Fatalf("chunk len=%d err=%v", len(v.Content), err)
		}
	}
	in.Evidence = a[:3]
	if _, err := validateExplicitNote(auth, auth, in, "current"); err == nil {
		t.Fatal("partial piece accepted")
	}
}

func TestExplicitRememberPreviousWholeNote(t *testing.T) {
	auth := InputSnapshot{InputID: "now", Text: "请记住上面的清单"}
	source := InputSnapshot{InputID: "prev", Text: "1. 安装依赖\n2. 核对版本"}
	in := WriteRequest{Action: "remember", Category: "project", Evidence: source.Text}
	v, err := validateExplicitNote(auth, source, in, "previous_assistant")
	if err != nil || v.Content != source.Text || v.proof.evidence.inputID != source.InputID || !v.proof.explicit {
		t.Fatalf("v=%+v err=%v", v, err)
	}
	in.Evidence = "2. 核对版本"
	if _, err := validateExplicitNote(auth, source, in, "previous_assistant"); err == nil {
		t.Fatal("partial draft saved")
	}
	if !priorUserRequest.MatchString("记住我刚才说的") || !priorAssistantRequest.MatchString(auth.Text) || priorAssistantRequest.MatchString("这个不错") || priorUserRequest.MatchString("不用记住我刚才说的") {
		t.Fatal("cross-turn authorization")
	}
}

func TestExplicitForgetOpenNoteBinding(t *testing.T) {
	target := Fact{ID: "mem-a", Content: "我的邮箱是 a@example.org"}
	for _, tc := range []struct {
		request string
		want    bool
	}{
		{"请删除我的邮箱", true}, {"请忘记我的邮箱是 a@example.org", true}, {"忘记 profile.email", true},
		{"请删除我的学校", false}, {"请忘记 a@example.org", false}, {"不要删除我的邮箱", false},
	} {
		in := WriteRequest{Action: "forget", Key: "profile.email", Evidence: tc.request}
		err := ValidateExplicitForgetV6(tc.request, in, target, in.Key, "current")
		if (err == nil) != tc.want {
			t.Errorf("request=%q err=%v", tc.request, err)
		}
	}
}

func TestExplicitAmbiguousSubjectAndRetry(t *testing.T) {
	s, scope := personalStore(t)
	save := func(run, text, key string, rev int64, reuse bool) (Receipt, error) {
		t.Helper()
		if !reuse {
			stage1AcceptedJob(t, s, scope, run, run+"-input", text)
		}
		m, err := s.InputSnapshot(t.Context(), run, run+"-input")
		if err != nil {
			t.Fatal(err)
		}
		v, err := s.ExplicitWriteV6(t.Context(), m, scope, WriteRequest{Action: "remember", Category: "profile", Key: key, Evidence: text}, "current")
		if err != nil {
			return Receipt{}, err
		}
		mutation := Mutation{SchemaVersion: 2, RequireSnapshot: true, Validated: &v, Action: "remember", Key: v.Key, Category: v.Category, Content: v.Content, ExpectedRevision: rev, Source: Source{Kind: "operator", ActorID: "single-user", RunID: m.RunID, InputID: m.InputID, EventSequence: m.Sequence, PolicyVersion: ExplicitNotePolicy}}
		mutation.OperationID = MutationOperationID(scope, mutation)
		mutation.Source.ID = mutation.OperationID
		return s.Mutate(t.Context(), scope, mutation)
	}
	first, err := save("one", "记住：我的邮箱是 a@example.org", "", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	again, err := save("one", "记住：我的邮箱是 a@example.org", "profile.email", 0, true)
	if err != nil || first != again {
		t.Fatalf("retry=%+v err=%v", again, err)
	}
	if _, err := save("two", "记住：我的邮箱是 b@example.org", "", 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := save("edit", "把我的邮箱改成 c@example.org", first.Key, 1, false); err == nil || !strings.Contains(err.Error(), "ambiguous_memory_target") {
		t.Fatalf("ambiguous edit err=%v", err)
	}
	for i, request := range []string{"删除我的邮箱", "删除 " + first.FactID} {
		run := []string{"ambiguous-forget", "exact-forget"}[i]
		j := stage1AcceptedJob(t, s, scope, run, run+"-input", request)
		r, err := s.Mutate(t.Context(), scope, Mutation{SchemaVersion: 2, RequireSnapshot: true, OperationID: run, Action: "forget", Key: first.Key, ExpectedRevision: 1, Source: Source{ID: run, Kind: "operator", ActorID: "single-user", RunID: j.RunID, InputID: j.InputID, EventSequence: j.Sequence, PolicyVersion: ExplicitNotePolicy}})
		if i == 0 && (err == nil || !strings.Contains(err.Error(), "ambiguous_memory_target")) || i == 1 && (err != nil || r.Status != "forgotten") {
			t.Fatalf("forget=%+v err=%v", r, err)
		}
	}
}
