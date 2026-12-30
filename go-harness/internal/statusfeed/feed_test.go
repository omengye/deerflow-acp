package statusfeed

import (
	"context"
	"testing"
)

func TestRuntimeStatusUpgradePreservesRevisions(t *testing.T) {
	ctx := context.Background()
	db, feed, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer feed.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `CREATE TABLE harness_status_versions (
 session_id TEXT PRIMARY KEY, tree INTEGER NOT NULL DEFAULT 0, execution INTEGER NOT NULL DEFAULT 0, budget INTEGER NOT NULL DEFAULT 0);
 INSERT INTO harness_status_versions VALUES('s',8,5,2);`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = ensureVersions(ctx, tx); err != nil {
			t.Fatal(err)
		}
	}
	var got versions
	if err = tx.QueryRowContext(ctx, "SELECT tree,execution,budget,overview FROM harness_status_versions WHERE session_id='s'").Scan(&got.tree, &got.execution, &got.budget, &got.overview); err != nil {
		t.Fatal(err)
	}
	if got != (versions{tree: 8, execution: 5, budget: 2}) {
		t.Fatalf("unexpected versions after migration: %+v", got)
	}
}
