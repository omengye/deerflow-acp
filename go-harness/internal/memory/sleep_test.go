package memory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func sleepFact(t *testing.T, s *Store, scope Scope, id, text string) Fact {
	t.Helper()
	f, err := s.Create(t.Context(), scope, Candidate{Content: text, Category: "preference", Confidence: 1, Source: Source{Kind: "operator", ID: id}})
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func TestSleepScopedPreviewVersionAndForget(t *testing.T) {
	ctx := t.Context()
	s, scope := personalStore(t)
	other, err := NewScope(GlobalScope, "", "", "other-person", "")
	if err != nil {
		t.Fatal(err)
	}
	a := sleepFact(t, s, scope, "sleep-a", "喜欢简短的中文答复")
	b := sleepFact(t, s, scope, "sleep-b", a.Content)
	c := sleepFact(t, s, other, "sleep-other", a.Content)
	p, err := s.PreviewSleep(ctx, scope)
	if err != nil || len(p.Candidates) != 1 || p.Candidates[0].ArchiveID != a.ID || p.Candidates[0].KeepID != b.ID {
		t.Fatalf("%+v %v", p, err)
	}
	if err = s.ConfirmSleep(ctx, other, p.ScopeRevision, p.Candidates[0], "host"); !errors.Is(err, ErrVersionConflict) {
		t.Fatal(err)
	}
	if err = s.SetExpiry(ctx, scope, b.ID, 1, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err = s.ConfirmSleep(ctx, scope, p.ScopeRevision, p.Candidates[0], "host"); !errors.Is(err, ErrVersionConflict) {
		t.Fatal("stale preview applied", err)
	}
	p, err = s.PreviewSleep(ctx, scope)
	if err != nil || len(p.Candidates) != 1 || p.Candidates[0].Reason != "expired" || p.Candidates[0].ArchiveID != b.ID {
		t.Fatalf("%+v %v", p, err)
	}
	if err = s.SetExpiry(ctx, scope, b.ID, 1, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err = s.ConfirmSleep(ctx, scope, p.ScopeRevision, p.Candidates[0], "host"); !errors.Is(err, ErrVersionConflict) {
		t.Fatal("revoked expiry applied")
	}
	p, err = s.PreviewSleep(ctx, scope)
	if err != nil || len(p.Candidates) != 1 {
		t.Fatal(err)
	}
	if err = s.ConfirmSleep(ctx, scope, p.ScopeRevision, p.Candidates[0], "host"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Get(ctx, scope, a.ID); !errors.Is(err, harness.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err = s.Get(ctx, other, c.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(ctx, scope, b.ID, 1, Source{Kind: "operator", ID: "forget-b"}); err != nil {
		t.Fatal(err)
	}
	if facts, err := s.Search(ctx, scope, "简短", 10); err != nil || len(facts) != 0 {
		t.Fatal("resurrected", facts, err)
	}
	original, deleted, err := s.InspectRevision(ctx, scope, a.ID, 1)
	if err != nil || deleted || original.Source.ID != "sleep-a" {
		t.Fatalf("missing provenance %v %+v", err, original)
	}
}
func TestSleepIdleQueueAndConflictReview(t *testing.T) {
	for _, action := range []string{"archive", "preview", "cancel", "pause", "concurrent", "rollback"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			s, scope := personalStore(t)
			a := sleepFact(t, s, scope, "old", "prefer concise answers for deployment planning")
			b := sleepFact(t, s, scope, "new", a.Content)
			c := sleepFact(t, s, scope, "conflict", "never prefer concise answers for deployment planning")
			j := stage1AcceptedJob(t, s, scope, "sleep", "input", "我在北京")
			if err := stage3ApplyFixture(t, s, ctx, j, stage1City(t)); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			if err := s.ScheduleSleep(ctx, j.ID, now); err != nil {
				t.Fatal(err)
			}
			if err := s.SleepStep(ctx, now.Add(2*time.Minute), action != "preview"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Get(ctx, scope, a.ID); err != nil {
				t.Fatal("preview changed facts", err)
			}
			stepCtx := ctx
			switch action {
			case "cancel":
				work, stop := context.WithCancel(ctx)
				stop()
				stepCtx = work
			case "pause":
				if err := s.SetSessionLearning(ctx, j.SessionID, false); err != nil {
					t.Fatal(err)
				}
			case "concurrent":
				sleepFact(t, s, scope, "change", "a concurrent preference")
			case "rollback":
				if _, err := s.db.Exec("CREATE TRIGGER abort_sleep BEFORE INSERT ON memory_sleep_audit BEGIN SELECT RAISE(ABORT,'test'); END"); err != nil {
					t.Fatal(err)
				}
			}
			err := s.SleepStep(stepCtx, now.Add(4*time.Minute), true)
			if action == "cancel" || action == "rollback" {
				if err == nil {
					t.Fatal("failure ignored")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			_, err = s.Get(ctx, scope, a.ID)
			if action == "archive" {
				if !errors.Is(err, harness.ErrNotFound) {
					t.Fatal("duplicate not archived", err)
				}
				var n int
				if err = s.db.QueryRow("SELECT count(*) FROM memory_sleep_audit WHERE job_id=? AND kept_id=?", j.ID, b.ID).Scan(&n); err != nil || n != 1 {
					t.Fatal("audit", n, err)
				}
			} else if err != nil {
				t.Fatal("unexpected archive", err)
			}
			if _, err = s.Get(ctx, scope, c.ID); err != nil {
				t.Fatal("conflict was silently lost", err)
			}
			if action == "rollback" {
				var tries int
				if err = s.db.QueryRow("SELECT attempts FROM memory_sleep_work WHERE scope_key=?", scope.key).Scan(&tries); err != nil || tries != 1 {
					t.Fatal("no backoff", tries, err)
				}
			}
			if action == "archive" {
				p, err := s.PreviewSleep(ctx, scope)
				if err != nil || len(p.Candidates) != 1 || p.Candidates[0].Reason != "similar" {
					t.Fatalf("missing review %+v %v", p, err)
				}
				if err = s.ConfirmSleep(ctx, scope, p.ScopeRevision, p.Candidates[0], "human"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
