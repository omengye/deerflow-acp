package sessiondb

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestOrderedUTCServiceAndLegacyTimestampMigration(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "utc.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	svc, err := New(db.DB())
	if err != nil {
		t.Fatal(err)
	}
	created, err := svc.Create(ctx, &session.CreateRequest{AppName: "deerflow", UserID: "u1", SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate legacy rows written with mixed UTC+8 (+0800 +08), UTC-5 (-0500 EST),
	// and canonical +0000 UTC timestamps.
	// Real chronological order:
	//   e1: 2027-01-01 07:09:45.850622 UTC (imported UTC)
	//   e2: 2027-01-01 15:09:46.100000 +0800 +08 (= 07:09:46.100000 UTC)
	//   e3: 2027-01-01 02:09:47.200000 -0500 EST (= 07:09:47.200000 UTC)
	for _, row := range []struct {
		id, ts, text string
	}{
		{"e1", "2027-01-01 07:09:45.850622 +0000 UTC", "first"},
		{"e2", "2027-01-01 15:09:46.100000 +0800 +08", "second"},
		{"e3", "2027-01-01 02:09:47.200000 -0500 EST", "third"},
	} {
		if _, err := db.DB().ExecContext(ctx,
			`INSERT INTO events (id,app_name,user_id,session_id,invocation_id,author,actions,timestamp,content,partial,turn_complete,interrupted) VALUES (?,?,?,?,?,?,?,?,?,0,0,0)`,
			row.id, "deerflow", "u1", "s1", "inv", "user", []byte(`{"stateDelta":{},"artifactDelta":{}}`), row.ts, `{"parts":[{"text":"`+row.text+`"}],"role":"user"}`,
		); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.DB().ExecContext(ctx,
		`UPDATE sessions SET create_time='2027-01-01 15:09:45.853642 +0800 +08', update_time='2027-01-01 02:09:47.200000 -0500 EST' WHERE id='s1'`,
	); err != nil {
		t.Fatal(err)
	}

	// Re-open via sessiondb.New: must migrate all non-UTC rows idempotently.
	for range 2 {
		svc, err = New(db.DB())
		if err != nil {
			t.Fatal(err)
		}
	}

	// Verify all raw stored timestamps end with "+0000 UTC".
	rows, err := db.DB().QueryContext(ctx, `SELECT id, CAST(timestamp AS TEXT) FROM events WHERE session_id='s1' ORDER BY timestamp ASC, id ASC`)
	if err != nil {
		t.Fatal(err)
	}
	var gotIDs []string
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(raw, " +0000 UTC") {
			t.Fatalf("event %s not converted to UTC: %q", id, raw)
		}
		gotIDs = append(gotIDs, id)
	}
	rows.Close()
	if strings.Join(gotIDs, ",") != "e1,e2,e3" {
		t.Fatalf("expected chronological order e1,e2,e3 after UTC migration, got %v", gotIDs)
	}

	// Append two new events with identical non-UTC local timestamp; orderedUTCService
	// must convert to UTC and advance monotonically by >= 1us per event.
	loaded, err := svc.Get(ctx, &session.GetRequest{AppName: "deerflow", UserID: "u1", SessionID: created.Session.ID()})
	if err != nil {
		t.Fatal(err)
	}
	locPlus8 := time.FixedZone("+08", 8*3600)
	sameLocal := time.Date(2027, 1, 1, 15, 9, 47, 200000000, locPlus8) // == e3 UTC!
	for _, id := range []string{"e4", "e5"} {
		ev := session.NewEvent(ctx, "inv2")
		ev.ID = id
		ev.Author = "model"
		ev.Timestamp = sameLocal
		ev.Content = genai.NewContentFromText(id, genai.RoleModel)
		if err := svc.AppendEvent(ctx, loaded.Session, ev); err != nil {
			t.Fatal(err)
		}
	}

	reloaded, err := svc.Get(ctx, &session.GetRequest{AppName: "deerflow", UserID: "u1", SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Session.Events().Len() != 5 {
		t.Fatalf("expected 5 events, got %d", reloaded.Session.Events().Len())
	}
	want := []string{"e1", "e2", "e3", "e4", "e5"}
	var prev time.Time
	for i, wantID := range want {
		ev := reloaded.Session.Events().At(i)
		if ev.ID != wantID {
			t.Fatalf("event[%d] id=%q want %q", i, ev.ID, wantID)
		}
		if i > 0 && !ev.Timestamp.After(prev) {
			t.Fatalf("non-monotonic timestamps at %d: %v <= %v", i, ev.Timestamp, prev)
		}
		prev = ev.Timestamp
	}
}
