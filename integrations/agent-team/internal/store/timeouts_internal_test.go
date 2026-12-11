package store

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTimeoutSweepUsesTwoBoundedIndexSearches(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "team.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.db.Query("EXPLAIN QUERY PLAN "+dueHandoffChains, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var searches []string
	for rows.Next() {
		var id, parent, unused int
		var operation string
		if err := rows.Scan(&id, &parent, &unused, &operation); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(operation, "SCAN jobs") {
			t.Fatal(operation)
		}
		if strings.Contains(operation, "SEARCH jobs") {
			searches = append(searches, operation)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(searches, "\n")
	for _, index := range []string{"handoff_deadline", "handoff_default"} {
		if !strings.Contains(plan, index) {
			t.Fatalf("missing bounded search on %s: %s", index, plan)
		}
	}
}
