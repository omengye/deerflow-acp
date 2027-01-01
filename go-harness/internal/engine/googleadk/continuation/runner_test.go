package continuation

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/session"
)

func TestEqualMicrosecondsKeepAppendOrder(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "order.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := sessiondb.New(db.DB())
	if err != nil {
		t.Fatal(err)
	}
	created, err := svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "native"})
	if err != nil {
		t.Fatal(err)
	}
	ordered := orderedService{svc}
	now := time.Now().Truncate(time.Microsecond)
	// Force IDs in reverse sort order within one SQL microsecond.
	for i, id := range []string{"z", "m", "a"} {
		ev := session.NewEvent(ctx, "invoke")
		ev.ID, ev.Author, ev.Timestamp = id, "model", now.Add(time.Duration(i))
		if i == 1 {
			ev.Author = "user"
		}
		if err = ordered.AppendEvent(ctx, created.Session, ev); err != nil {
			t.Fatal(err)
		}
	}
	got, err := svc.Get(ctx, &session.GetRequest{AppName: "app", UserID: "user", SessionID: "native"})
	if err != nil {
		t.Fatal(err)
	}
	events := got.Session.Events()
	if events.Len() != 3 {
		t.Fatal("missing event")
	}
	for i, id := range []string{"z", "m", "a"} {
		ev := events.At(i)
		if ev.ID != id || ev.Timestamp.UnixMicro() != now.UnixMicro()+int64(i) {
			t.Fatalf("at %d got %q timestamp %v", i, ev.ID, ev.Timestamp)
		}
	}
}
