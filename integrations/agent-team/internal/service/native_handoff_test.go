package service_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/testfixture"
)

func TestNativeTeamHandoffRestart(t *testing.T) {
	for _, mode := range []string{"normal", "timeout", "late"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			reached, release := make(chan struct{}), make(chan struct{})
			var ready, unblock sync.Once
			open := func() { unblock.Do(func() { close(release) }) }
			cfg, st := nativeFixture(t, "ok", "", func(system, user, last string) {
				if strings.Contains(user, `"request": "native-evidence"`) {
					ready.Do(func() { close(reached) })
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
			})
			defer open()
			tm, err := st.CreateTeam(ctx, "chain", "Chain", "", []store.NewMember{{Name: "A", Profile: "member"}, {Name: "B", Profile: "member"}, {Name: "C", Profile: "member"}})
			if err != nil {
				t.Fatal(err)
			}
			in := testfixture.Chain(tm.ID)
			root, _, err := st.Enqueue(ctx, store.EnqueueRequest{Input: in, TeamID: tm.ID, Member: "A", Text: "native-nested", RequestKey: "first", Access: "review"})
			if err != nil {
				t.Fatal(err)
			}
			var stop func()
			start := func() {
				srv := service.New(cfg, st, nil, nil)
				srv.Tick, srv.Poll, srv.ExecPoll = 40*time.Millisecond, 40*time.Millisecond, 100*time.Millisecond
				serve, quit := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() { done <- srv.Serve(serve, ctx) }()
				stop = func() {
					quit()
					if e := <-done; e != nil && ctx.Err() == nil {
						t.Error(e)
					}
					stop = nil
				}
			}
			defer func() {
				open()
				if stop != nil {
					stop()
				}
			}()
			start()
			wait := func(member string, old int64) team.Job {
				t.Helper()
				for {
					jobs, e := st.Jobs(ctx, tm.ID)
					if e != nil {
						t.Fatal(e)
					}
					for _, j := range jobs {
						if j.Status == team.StatusBlocked || j.Status == team.StatusFailed {
							t.Fatalf("unexpected job %s %s", j.Status, j.Error)
						}
						if j.MemberID == member && j.Status == team.StatusWaitingInput && j.ApprovalVersion > old && j.Decision == "" {
							return j
						}
					}
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-time.After(55 * time.Millisecond):
					}
				}
			}
			approve := func(j team.Job) {
				if !strings.Contains(j.Permission, "send_member") {
					t.Fatal("unexpected approval")
				}
				if _, err := st.Decide(ctx, j.ID, "allow_once", j.ApprovalVersion); err != nil {
					t.Fatal(err)
				}
			}
			a := wait(in.MemberIDs[0], 0)
			approve(a)
			b := wait(in.MemberIDs[1], 0)
			stop()
			db := readOnlyDatabase(t, cfg.Database)
			deadline := func() int64 {
				var v int64
				if err := db.QueryRowContext(ctx, "SELECT handoff_clock_ns FROM jobs WHERE id=?", b.ID).Scan(&v); err != nil {
					t.Fatal(err)
				}
				return v
			}
			clock := deadline()
			original, err := st.Scope(ctx, root.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err = st.Close(); err != nil {
				t.Fatal(err)
			}
			st, err = store.Open(cfg.Database)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			if clock == 0 || deadline() != clock {
				t.Fatal("reopen reset handoff time")
			}
			desc, role, perm := "new roster only", "future-role", "deny"
			if _, err = st.PatchMember(ctx, tm.ID, a.MemberID, tm.Revision, store.MemberPatch{Description: &desc, Role: &role, Permission: &perm}); err != nil {
				t.Fatal(err)
			}
			no := false
			if _, err = st.Restrict(ctx, root.ID, 1, team.Grant{MemberID: a.MemberID, ReadWorkspace: &no}); err != nil {
				t.Fatal(err)
			}
			start()
			resumed := wait(in.MemberIDs[1], b.ApprovalVersion)
			if resumed.SessionID != b.SessionID || resumed.RunID != b.RunID || deadline() != clock {
				t.Fatal("new child or changed deadline")
			}
			approve(resumed)
			select {
			case <-reached:
			case <-time.After(30 * time.Second):
				jobs, _ := st.Jobs(ctx, tm.ID)
				for _, j := range jobs {
					t.Logf("%s %s %s %s %.125s", j.Kind, j.Status, j.Text, j.Error, result(j))
				}
				t.Fatal("nested child was not admitted")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode != "normal" {
				// Elapse the default timeout after C was admitted. A late model
				// response cannot settle B again after the expiry transaction.
				if n, e := st.ExpireHandoffs(ctx, time.Nanosecond); e != nil || n != 1 {
					t.Fatalf("expired=%d %v", n, e)
				}
				if mode == "late" {
					for {
						jobs, e := st.Jobs(ctx, tm.ID)
						if e != nil {
							t.Fatal(e)
						}
						delivered := false
						for _, j := range jobs {
							if j.Kind == team.KindReceipt && j.MemberID == a.MemberID && j.Status == team.StatusCompleted {
								delivered = true
							}
						}
						if delivered {
							break
						}
						select {
						case <-ctx.Done():
							t.Fatal("timeout receipt was not delivered")
						case <-time.After(50 * time.Millisecond):
						}
					}
				}
			}
			open()
			for {
				task, e := st.Task(ctx, root.ID)
				if e != nil {
					t.Fatal(e)
				}
				if task.Unfinished == 0 {
					break
				}
				if task.Status == team.StatusBlocked || task.Status == team.StatusWaitingInput {
					t.Fatalf("unexpected task %s", task.Status)
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(50 * time.Millisecond):
				}
			}
			stop()
			if n, e := st.ExpireHandoffs(ctx, time.Nanosecond); e != nil || n != 0 {
				t.Fatalf("expired twice %d %v", n, e)
			}
			sc, err := st.Scope(ctx, root.ID)
			if err != nil || sc.Grant.Reads() || sc.Revision <= original.Revision || sc.Member.Role != original.Member.Role || sc.Member.Description != original.Member.Description || sc.Binding.ID != original.Binding.ID {
				t.Fatalf("role, permission or binding drift %v", err)
			}
			jobs, err := st.Jobs(ctx, tm.ID)
			if err != nil {
				t.Fatal(err)
			}
			receipts := 0
			for _, j := range jobs {
				if j.Kind != team.KindReceipt || j.MemberID != a.MemberID {
					continue
				}
				receipts++
				if j.ScopeID != root.ID || j.SessionID != a.SessionID || j.Status != team.StatusCompleted || (mode != "normal") != strings.Contains(j.Text, "timed_out") || mode == "normal" && result(j) != "A accepted 42." {
					t.Fatalf("wrong receipt status=%s e=%s result=%.100s", j.Status, j.Error, result(j))
				}
			}
			if receipts != 1 {
				t.Fatalf("A receipts=%d", receipts)
			}
			t.Logf("%s: same deadline and session, one A receipt after revocation, jobs=%d", mode, len(jobs))
		})
	}
}
