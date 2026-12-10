package tools_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/tools"
)

// call runs one tool as the member's daemon would, over MCP.
func call(t *testing.T, s *tools.Server, name string, args map[string]any) (string, bool) {
	t.Helper()
	ctx := context.Background()
	server, client := mcp.NewInMemoryTransports()
	ss, err := s.New().Connect(ctx, server, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return text.String(), res.IsError
}

// A task conversation keeps its tools only while its turn executes: the
// daemon may keep the conversation, and its tool server, open afterwards.
func TestToolsStopWhenTheTurnEnds(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "team.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	tm, err := st.CreateTeam(ctx, "k", "T", "goal", []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}, {Name: "C", Profile: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	j, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "C", Text: "check", RequestKey: "r", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Freeze(ctx, j.ID, "isolated", "frozen"); err != nil {
		t.Fatal(err)
	}
	s := &tools.Server{Store: st, TeamID: tm.ID, MemberID: j.MemberID, ScopeID: j.ID}
	if text, isErr := call(t, s, "read_team_context", nil); isErr || !strings.Contains(text, `"goal":"goal"`) {
		t.Fatalf("member read failed: %s", text)
	}
	other := &tools.Server{Store: st, TeamID: tm.ID, MemberID: j.MemberID, ScopeID: "another-task"}
	if text, isErr := call(t, other, "read_team_context", nil); !isErr || !strings.Contains(text, "no longer executing") {
		t.Fatalf("a foreign scope was served: %v %q", isErr, text)
	}
	if _, err = st.Finish(ctx, j.ID, "completed", "done", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = st.RemoveMember(ctx, tm.ID, "C"); err != nil {
		t.Fatal(err)
	}
	send := map[string]any{"member": "A", "text": "late", "request_id": "late"}
	for name, args := range map[string]map[string]any{"read_team_context": nil, "send_member": send} {
		if text, isErr := call(t, s, name, args); !isErr || !strings.Contains(text, "no longer executing") {
			t.Fatalf("%s after the turn = %v %q", name, isErr, text)
		}
	}
}

func TestScopedToolsKeepUnrelatedEvidenceOutOfReview(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "team.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	tm, err := st.CreateTeam(ctx, "k", "T", "goal", []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "private prior verdict", RequestKey: "old", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Finish(ctx, old.ID, "completed", "private conclusion", ""); err != nil {
		t.Fatal(err)
	}
	j, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "B", Text: "independent", RequestKey: "new", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Freeze(ctx, j.ID, "isolated", "frozen"); err != nil {
		t.Fatal(err)
	}
	s := &tools.Server{Store: st, TeamID: tm.ID, MemberID: j.MemberID, ScopeID: j.ID}
	if text, bad := call(t, s, "read_team_context", nil); bad || strings.Contains(text, "private") {
		t.Fatalf("context %s", text)
	}
	if text, bad := call(t, s, "read_team_result", map[string]any{"job_id": old.ID}); !bad || strings.Contains(text, "private") {
		t.Fatalf("unrelated result %s", text)
	}
	if err = st.CancelTask(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if text, bad := call(t, s, "send_member", map[string]any{"member": "A", "text": "late", "request_id": "late"}); !bad {
		t.Fatal(text)
	}
}

// A member reads a long peer answer in full by following next_offset, even
// when JSON escaping makes the text larger than its byte count.
func TestReadTeamResultPagesTheFullAnswer(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "team.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	tm, err := st.CreateTeam(ctx, "k", "T", "goal", []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	root, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "summarise", RequestKey: "root", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Freeze(ctx, root.ID, "isolated", "frozen"); err != nil {
		t.Fatal(err)
	}
	j, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: root.MemberID, SourceScope: root.ID, Text: "report", RequestKey: "r"})
	if err != nil {
		t.Fatal(err)
	}
	// JSON writes "<", ">" and "&" as 6-byte escapes, so a page of markup
	// grows several times over; CJK characters take 3 bytes.
	answer := strings.Repeat("<p>结论&amp;<b>依据</b></p>\n", 2000)
	if _, err = st.Finish(ctx, j.ID, "completed", answer, ""); err != nil {
		t.Fatal(err)
	}
	s := &tools.Server{Store: st, TeamID: tm.ID, MemberID: root.MemberID, ScopeID: root.ID}
	var got strings.Builder
	offset := 0
	for pages := 0; ; pages++ {
		if pages > 200 {
			t.Fatal("paging does not finish")
		}
		text, isErr := call(t, s, "read_team_result", map[string]any{"job_id": j.ID, "offset": offset})
		if isErr {
			t.Fatalf("page at %d: %s", offset, text)
		}
		var out struct {
			Result struct {
				Text       string `json:"text"`
				Offset     int    `json:"offset"`
				NextOffset int    `json:"next_offset"`
				Complete   bool   `json:"complete"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatal(err)
		}
		if out.Result.Offset != offset {
			t.Fatalf("page starts at %d, asked %d", out.Result.Offset, offset)
		}
		got.WriteString(out.Result.Text)
		if out.Result.Complete {
			break
		}
		offset = out.Result.NextOffset
	}
	if got.String() != answer {
		t.Fatalf("reassembled %d of %d bytes", got.Len(), len(answer))
	}
}
