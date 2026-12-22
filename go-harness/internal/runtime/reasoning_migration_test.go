package runtime

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestSessionReasoningAndRoleReopen(t *testing.T) {
	ctx := context.Background()
	native, err := sqlite.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	store, err := NewStore(ctx, native.DB())
	if err != nil {
		t.Fatal(err)
	}
	x, err := store.CreateSession(ctx, t.TempDir(), "model")
	if err != nil {
		t.Fatal(err)
	}
	x.ApprovalMode = "read_only"
	x.ConfigVersion = 7
	x.Role = "default"
	x.RoleRevision = "role-1"
	x.EffortOverride = "high"
	before := executionConfigDigest(x)
	x.ReasoningEffort = "high"
	if before == executionConfigDigest(x) {
		t.Fatal("execution identity ignores effort")
	}
	if err := store.SaveConfig(ctx, x); err != nil {
		t.Fatal(err)
	}
	if store, err = NewStore(ctx, native.DB()); err != nil {
		t.Fatal(err)
	}
	got, err := store.Session(ctx, x.ID)
	if err != nil || got.Role != "default" || got.RoleRevision != "role-1" || got.ApprovalMode != "read_only" || got.ConfigVersion != 7 || got.EffortOverride != "high" {
		t.Fatalf("session config changed: %+v %v", got, err)
	}
	loaded, err := store.List(ctx, "", "", 10)
	if err != nil || len(loaded) != 1 || loaded[0].ReasoningEffort != "high" {
		t.Fatalf("list: %+v %v", loaded, err)
	}
	managed, err := store.ListForManagement(ctx, 10)
	if err != nil || len(managed) != 1 || managed[0].ReasoningEffort != "high" {
		t.Fatalf("management list: %+v %v", managed, err)
	}
}
