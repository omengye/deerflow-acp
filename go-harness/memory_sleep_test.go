package deerflow

import (
	"errors"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestMemorySleepDefaultsToPreviewOnly(t *testing.T) {
	for value, want := range map[string]string{"": "preview", "auto": "preview", "preview": "preview", "archive": "archive", "off": "off", "0": "off", "unknown": "off"} {
		t.Setenv("DEERFLOW_MEMORY_SLEEP", value)
		if got := memorySleepMode(); got != want {
			t.Fatalf("mode %q: got %s want %s", value, got, want)
		}
	}
}

func TestMemorySleepSDKScopeAndReview(t *testing.T) {
	ctx := t.Context()
	c, err := Open(ctx, Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: "https://example.invalid/v1"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	session, err := c.NewSession(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const kind = harness.MemoryWorkspace
	f, err := c.CreateMemoryFact(ctx, session.ID, kind, harness.MemoryCandidate{Content: "use concise summaries", Category: "preference", Confidence: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.SetMemoryExpiry(ctx, session.ID, kind, f.ID, f.Revision+1, time.Now()); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatal(err)
	}
	if err = c.SetMemoryExpiry(ctx, session.ID, kind, f.ID, f.Revision, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	preview, err := c.PreviewMemorySleep(ctx, session.ID, kind)
	if err != nil || len(preview.Candidates) != 1 || preview.Candidates[0].ArchiveID != f.ID || preview.Candidates[0].Reason != "expired" {
		t.Fatal(preview, err)
	}
	item := preview.Candidates[0]
	if err = c.service.ConfirmMemorySleep(ctx, "foreign-owner", session.ID, kind, preview.ScopeRevision, item); err == nil {
		t.Fatal("foreign confirmation")
	}
	if err = c.ConfirmMemorySleep(ctx, session.ID, harness.MemorySession, preview.ScopeRevision, item); err == nil {
		t.Fatal("cross-scope confirmation")
	}
	if err = c.ConfirmMemorySleep(ctx, session.ID, kind, preview.ScopeRevision, item); err != nil {
		t.Fatal(err)
	}
	if err = c.ConfirmMemorySleep(ctx, session.ID, kind, preview.ScopeRevision, item); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatal(err)
	}
	if _, err = c.MemoryFact(ctx, session.ID, kind, f.ID); !errors.Is(err, harness.ErrNotFound) {
		t.Fatal(err)
	}
}
