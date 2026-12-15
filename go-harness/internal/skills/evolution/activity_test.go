package evolution

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestActivityFollowsOneNativeJob(t *testing.T) {
	ctx := context.Background()
	f := newSubmittedNativeFixture(t)
	p, _ := f.submit(t)
	q := harness.SkillQuery{Limit: 10, Status: "active", SourceID: p.Target.SourceID, Name: p.Target.Name}
	page, err := f.service.QueryActivity(ctx, q)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != p.GenerationJobID || page.Items[0].Phase != "reviewing" || !page.Items[0].CanCancel {
		t.Fatal("reviewing", page, err)
	}
	old := page.Items[0]
	generationRun(t, f.service)
	page, err = f.service.QueryActivity(ctx, q)
	if err != nil || page.Items == nil || len(page.Items) != 0 {
		t.Fatal("finished job still active", page, err)
	}
	q.Status = "published"
	page, err = f.service.QueryActivity(ctx, q)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != old.ID || page.Items[0].Diff != "" || page.Items[0].Security != "passed" || page.Items[0].CanCancel || page.Items[0].UpdatedAt.Before(old.UpdatedAt) {
		t.Fatal("published", page, err)
	}
	detail, err := f.service.ActivityDetail(ctx, old.ID)
	if err != nil || detail.Target != old.Target || detail.Diff == "" || !detail.CurrentExists || detail.Phase != "published" || detail.StateVersion <= old.StateVersion || detail.Create {
		t.Fatal("detail", detail, err)
	}
	if err = f.service.CancelGeneration(ctx, old.ID, detail.StateVersion); !errors.Is(err, harness.ErrSkillConflict) {
		t.Fatal("published job accepted cancellation", err)
	}
}

func TestActivityFilterBeforePaging(t *testing.T) {
	ctx := context.Background()
	f, _, _ := generationFixture(t)
	if err := f.service.ConfigureSecurityPublication(ctx); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"first", "second"} {
		j := queueGeneration(t, f, key)
		detail, err := f.service.ActivityDetail(ctx, j.ID)
		if err != nil || !detail.CanCancel || detail.Phase != "generating" || detail.Summary == "" {
			t.Fatal("initial job", detail, err)
		}
		if err = f.service.CancelGeneration(ctx, j.ID, detail.StateVersion); err != nil {
			t.Fatal(err)
		}
	}
	j := queueGeneration(t, f, "third")
	generationRun(t, f.service)
	q := harness.SkillQuery{Limit: 1, NameContains: "SEAR", Status: "unpublished"}
	p, err := f.service.QueryActivity(ctx, q)
	if err != nil || len(p.Items) != 1 || p.Items[0].Phase != "cancelled" || p.Items[0].CanCancel || p.Next == "" {
		t.Fatal(p, err)
	}
	q.Cursor = p.Next
	next, err := f.service.QueryActivity(ctx, q)
	if err != nil || len(next.Items) != 1 || next.Items[0].ID == p.Items[0].ID || next.Items[0].UpdatedAt.After(p.Items[0].UpdatedAt) || next.Next != "" {
		t.Fatal(next, err)
	}
	q.Status = "published"
	if _, err = f.service.QueryActivity(ctx, q); err == nil {
		t.Fatal("reused cursor across filters")
	}
	q.Cursor = ""
	p, err = f.service.QueryActivity(ctx, q)
	if err != nil || len(p.Items) != 1 || p.Items[0].ID != j.ID {
		t.Fatal("published", p, err)
	}
	q.NameContains = "%"
	if p, err = f.service.QueryActivity(ctx, q); err != nil || len(p.Items) != 0 {
		t.Fatal("wildcard search", p, err)
	}
	q.SourceID = "other"
	if _, err = f.service.QueryActivity(ctx, q); !errors.Is(err, harness.ErrPermissionDenied) {
		t.Fatal("unauthorized source", err)
	}
	if _, err = f.service.ActivityDetail(ctx, "smj_"+strings.Repeat("0", 32)); !errors.Is(err, harness.ErrNotFound) {
		t.Fatal("unknown job", err)
	}
}

func TestActivityRetryKeepsOneChange(t *testing.T) {
	ctx := context.Background()
	f, generator, validator := generationFixture(t)
	if err := f.service.ConfigureSecurityPublication(ctx); err != nil {
		t.Fatal(err)
	}
	validator.failures.Store(1)
	job := queueGeneration(t, f, "retry-safety-review")
	generationRun(t, f.service)
	pending, err := f.service.ActivityDetail(ctx, job.ID)
	if err != nil || pending.Phase != "retrying" || !pending.CanCancel || pending.Diff == "" {
		t.Fatal("security review retry", pending, err)
	}
	if _, err = f.db.DB().Exec("UPDATE df_skill_maintenance_jobs SET retry_ns=0 WHERE id=?", job.ID); err != nil {
		t.Fatal(err)
	}
	generationRun(t, f.service)
	page, err := f.service.QueryActivity(ctx, harness.SkillQuery{Limit: 10})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != job.ID || page.Items[0].Phase != "published" ||
		page.Items[0].CanCancel || generator.calls.Load() != 1 || validator.calls.Load() != 2 {
		t.Fatal("retry duplicated the change or failed to publish", page, err)
	}
}

func TestActivityCancelDuringReview(t *testing.T) {
	ctx := context.Background()
	f := newSubmittedNativeFixture(t)
	p, _ := f.submit(t)
	d, err := f.service.ActivityDetail(ctx, p.GenerationJobID)
	if err != nil || !d.CanCancel {
		t.Fatal(d, err)
	}
	if err = f.service.CancelGeneration(ctx, d.ID, d.StateVersion+1); err == nil {
		t.Fatal("wrong job version accepted")
	}
	if err = f.service.CancelGeneration(ctx, d.ID, d.StateVersion); err != nil {
		t.Fatal(err)
	}
	done, err := f.service.ActivityDetail(ctx, d.ID)
	if err != nil || done.Phase != "cancelled" || done.CanCancel || f.head(t) != p.Base {
		t.Fatal(done, err)
	}
}
