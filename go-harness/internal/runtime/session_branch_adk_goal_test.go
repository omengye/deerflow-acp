package runtime

import (
	"testing"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestADKConversationGoalWorkflowBoundary(t *testing.T) {
	for _, mode := range []string{"plain", "compacted", "other_invocation", "nested", "interrupted", "missing_marker"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store, _ := newSessionTestStore(t)
			svc := enableADK(t, store)
			host := NewService(store, nil, "fixture")
			x, err := host.NewSession(ctx, "owner", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			b := engineOwner(t, store, x.ID)
			run := engineRun(t, store, x)
			n := nativeHistory(t, svc, b)
			marker := func(node string) *session.Event {
				ev := session.NewEvent(ctx, run)
				ev.Author = "lead"
				ev.NodeInfo = &session.NodeInfo{Path: "lead@1/" + node + "@1"}
				ev.CustomMetadata = map[string]any{"adk.workflow.node_completed": true, "adk.workflow.base_path.lead": "lead@1"}
				return ev
			}
			turn, judge := marker("goal_turn"), marker("goal_judge")
			answer := nativeText(ctx, run, "lead", genai.RoleModel, "final")
			events := []*session.Event{nativeText(ctx, run, "user", genai.RoleUser, "initial"), answer, turn, judge}
			boundary := answer
			switch mode {
			case "compacted":
				boundary = session.NewEvent(ctx, "summary")
				boundary.Author = "user"
				boundary.Actions.Compaction = &session.EventCompaction{StartTimestamp: time.Unix(1700000000, 0), EndTimestamp: time.Unix(1700000001, 0), CompactedContent: genai.NewContentFromText("summary", genai.RoleUser)}
				events = append(events, boundary)
			case "other_invocation":
				turn.InvocationID = "elsewhere"
			case "nested":
				turn.NodeInfo.Path += "/other@1"
			case "interrupted":
				turn.Interrupted = true
			case "missing_marker":
				delete(judge.CustomMetadata, "adk.workflow.node_completed")
			}
			for i, e := range events {
				e.Timestamp = time.Unix(1700000000+int64(i), 0)
				if err := svc.AppendEvent(ctx, n, e); err != nil {
					t.Fatal(err)
				}
			}
			if err = store.Finish(ctx, run, "end_turn", nil); err != nil {
				t.Fatal(err)
			}
			state, err := host.ConversationTurns(ctx, "owner", x.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "plain" && mode != "compacted" {
				if len(state.Turns) != 0 {
					t.Fatal("unrelated control event accepted")
				}
				return
			}
			if len(state.Turns) != 1 || state.Turns[0].EventID != boundary.ID {
				t.Fatalf("wrong boundary: %+v", state)
			}
			req := ConversationBranchRequest{SessionID: x.ID, ExpectedHeadEventID: state.HeadEventID, TargetEventID: boundary.ID, OperationID: "fork"}
			fork, err := host.BranchConversation(ctx, "owner", req, false)
			if err != nil {
				t.Fatal(err)
			}
			history := nativeHistory(t, svc, engineOwner(t, store, fork.SessionID)).Events()
			want := 2
			if mode == "compacted" {
				want = 3
			}
			if history.Len() != want || history.At(want-1).ID != boundary.ID || history.At(1).Content.Parts[0].Text != "final" {
				t.Fatal("fork included workflow controls or omitted the original answer")
			}
		})
	}
}
