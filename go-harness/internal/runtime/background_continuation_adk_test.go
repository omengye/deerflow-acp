package runtime

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

func TestBackgroundContinuationADKPrivateRolePrefix(t *testing.T) {
	for _, variant := range []string{"copy", "changed event", "other role", "other session"} {
		t.Run(variant, func(t *testing.T) {
			ctx := t.Context()
			store, _ := newSessionTestStore(t)
			svc := enableADK(t, store)
			create := func() background.Binding {
				x, err := store.CreateSession(ctx, "cwd", "model")
				if err != nil {
					t.Fatal(err)
				}
				return background.Binding{TaskID: engineRun(t, store, x), ChildSessionID: x.ID, RootBudgetID: "budget"}
			}
			host, b := create(), create()
			b.ContinuationOf, b.InvocationID = host.TaskID, host.RoleID()
			src, dst := engineOwner(t, store, host.ChildSessionID), engineOwner(t, store, b.ChildSessionID)
			s := nativeHistory(t, svc, src)
			question := nativeText(ctx, "turn", "user", "user", "role-private")
			question.Actions.StateDelta = map[string]any{"permission": "old"}
			confirm := nativeText(ctx, "turn", "lead", "model", "")
			confirm.Content.Parts = []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: toolconfirmation.FunctionCallName, ID: "private-confirmation"}}}
			response := nativeText(ctx, "turn", "user", "user", "")
			response.Content.Parts = []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: toolconfirmation.FunctionCallName, ID: "private-confirmation", Response: map[string]any{"confirmed": true}}}}
			answer := nativeText(ctx, "turn", "lead", "model", "done")
			answer.Content.Parts = append(answer.Content.Parts, &genai.Part{Text: "private reasoning", Thought: true})
			start := time.Now().Add(-time.Minute)
			for i, event := range []*session.Event{question, confirm, response, answer} {
				event.Timestamp = start.Add(time.Duration(i) * time.Second)
				if err := svc.AppendEvent(ctx, s, event); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := store.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			_, saved, err := adkRolePrefixTx(ctx, tx, host, src)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(saved, []byte("private")) {
				t.Fatal("snapshot included private transcript")
			}
			target := backgroundContinuationTarget{Host: host, Role: savedRoleContext{Context: interaction.RoleContext{
				Invocation: agents.Invocation{ID: host.RoleID(), RootID: host.RootBudgetID}, SessionID: host.ChildSessionID, RunID: host.TaskID, Messages: saved,
			}}}
			switch variant {
			case "changed event":
				if _, err = tx.ExecContext(ctx, "UPDATE events SET author='corrupted' WHERE id=? AND session_id=?", question.ID, src.NativeSessionID); err != nil {
					t.Fatal(err)
				}
			case "other role":
				b.InvocationID = "sibling"
			case "other session":
				target.Role.Context.SessionID = b.ChildSessionID
			}
			err = copyADKBackgroundRoleTx(ctx, tx, b, target)
			if variant != "copy" {
				want := harness.ErrTaskOriginConflict
				if variant == "changed event" {
					want = harness.ErrExecutionUnresumable
				}
				if !errors.Is(err, want) {
					t.Fatal("unexpected role admission result", err)
				}
				_, empty, e := adkHistoryTx(ctx, tx, dst, 0)
				if e != nil || empty.Events().Len() != 0 {
					t.Fatal("rejected copy wrote private history", e)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(); err != nil {
				t.Fatal(err)
			}
			out := nativeHistory(t, svc, dst).Events()
			if out.Len() != 2 || len(out.At(0).Actions.StateDelta) != 0 || out.At(0).Content.Parts[0].Text != "role-private" || len(out.At(1).Content.Parts) != 1 || out.At(1).Content.Parts[0].Text != "done" {
				t.Fatal("unexpected private role projection")
			}
		})
	}
}
