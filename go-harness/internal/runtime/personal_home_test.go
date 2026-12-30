package runtime

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Build test fixtures from existing rows; production topic creation always
// allocates its own ID. No equivalent management operation accepts these IDs.
func (s *Store) seedTopic(ctx context.Context, id string, expected int64) (PersonalHome, error) {
	return s.changePersonalTopic(ctx, expected, func(*sql.Tx, *PersonalHome) (string, error) { return id, nil })
}

func TestPersonalHomeOriginAndArchive(t *testing.T) {
	s, _ := newSessionTestStore(t)
	ctx := context.Background()
	x, err := s.CreateSession(ctx, t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	reject := func() {
		t.Helper()
		if _, err := s.seedTopic(ctx, x.ID, 0); !errors.Is(err, harness.ErrInvalidInput) {
			t.Fatalf("ineligible session: %v", err)
		}
	}
	reject() // no config
	for _, change := range []func(*harness.Session){
		func(s *harness.Session) { s.Team = &harness.TeamBinding{} },
		func(s *harness.Session) { s.ApprovalMode = harness.ApprovalTeamTools },
		func(s *harness.Session) { s.ApprovalMode = harness.ApprovalTeam },
		func(s *harness.Session) { s.AutomationScope = "schedule:1" },
		func(s *harness.Session) { s.AutomationScope = "channel:1" },
		func(s *harness.Session) { s.AutomationScope = "task:1" },
	} {
		y := x
		y.ApprovalMode = harness.ApprovalAuto
		change(&y)
		if err = s.SaveConfig(ctx, y); err != nil {
			t.Fatal(err)
		}
		reject()
	}
	x.ApprovalMode = harness.ApprovalAsk
	if err = s.SaveConfig(ctx, x); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"harness_channel_threads", "harness_schedule_occurrences", "harness_background_specs"} {
		col := "session_id"
		if table == "harness_background_specs" {
			col = "child_session_id"
		}
		if _, err = s.db.Exec("CREATE TABLE " + table + "(" + col + " TEXT)"); err != nil {
			t.Fatal(err)
		}
		if _, err = s.db.Exec("INSERT INTO "+table+" VALUES(?)", x.ID); err != nil {
			t.Fatal(err)
		}
		reject()
		if _, err = s.db.Exec("DROP TABLE " + table); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.seedTopic(ctx, x.ID, 0); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE harness_sessions SET archived_at=? WHERE id=?", timestamp(), x.ID); err != nil {
		t.Fatal(err)
	}
	home, err := s.PersonalHome(ctx)
	if err != nil || home.State != "archived" || home.MainSessionID != "" || home.Session != nil {
		t.Fatal(home, err)
	}
	if _, err = s.ResumePersonalTopic(ctx, x.ID, 1); !errors.Is(err, harness.ErrInvalidInput) {
		t.Fatal(err)
	}
	// Archived Bot main session can be explicitly restored and is exempt from retention.
	restored, err := s.RestorePersonalHome(ctx, 1)
	if err != nil || restored.State != "ready" || restored.MainSessionID != x.ID || restored.Revision != 2 {
		t.Fatalf("restore archived home: %+v %v", restored, err)
	}
	policy := harness.RetentionPolicy{Enabled: true, InactiveDays: 1, ClosedDays: 1, CheckInterval: time.Hour}
	future := time.Now().UTC().AddDate(0, 0, 30)
	if expired, err := s.IsExpiredSession(ctx, x.ID, future, policy); err != nil || expired {
		t.Fatalf("Bot main session was not exempt from retention: %v %v", expired, err)
	}
	if ids, _, err := s.ExpiredSessionIDsPage(ctx, future, policy, "", 10); err != nil || len(ids) != 0 {
		t.Fatalf("Bot main session listed for retention archive: %v %v", ids, err)
	}
	if archived, _, err := s.archiveSession(ctx, x.ID, future, policy); err != nil || archived {
		t.Fatalf("Bot main session was auto-archived: %v %v", archived, err)
	}
	if _, _, err = s.purgeSession(ctx, x.ID, false); err != nil {
		t.Fatal(err)
	}
	if home, err = s.PersonalHome(ctx); err != nil || home.State != "unset" || home.Revision != 3 {
		t.Fatal(home, err)
	}
}

func TestPersonalHomeLegacyBinding(t *testing.T) {
	s, _ := newSessionTestStore(t)
	ctx := context.Background()
	x, err := s.CreateSession(ctx, t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	x.ApprovalMode = harness.ApprovalAuto
	if err = s.SaveConfig(ctx, x); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO harness_node_meta(key,value) VALUES(?,json_object('revision',7,'main_session_id',?))`, personalHomeKey, x.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		store, err := NewStore(ctx, s.db)
		if err != nil {
			t.Fatal(err)
		}
		h, err := store.PersonalHome(ctx)
		if err != nil || h.State != "unset" || h.Revision != 8 || len(h.PastSessions) != 0 {
			t.Fatal(h, err)
		}
		if _, err = store.Session(ctx, x.ID); err != nil {
			t.Fatal("lost local session", err)
		}
	}
}

func TestPersonalHomeTopicHistory(t *testing.T) {
	s, _ := newSessionTestStore(t)
	ctx := context.Background()
	dir := t.TempDir()
	create := func() string {
		x, err := s.CreateSession(ctx, dir, "test")
		if err != nil {
			t.Fatal(err)
		}
		x.ApprovalMode = harness.ApprovalAsk
		if err = s.SaveConfig(ctx, x); err != nil {
			t.Fatal(err)
		}
		return x.ID
	}
	var rev int64
	set := func(id string) PersonalHome {
		t.Helper()
		h, err := s.seedTopic(ctx, id, rev)
		if err != nil || h.Revision != rev+1 || h.MainSessionID != id {
			t.Fatalf("set %s: %+v %v", id, h, err)
		}
		rev = h.Revision
		return h
	}
	a, b, local := create(), create(), create()
	h := set(a)
	if h.Session == nil {
		t.Fatal("missing Bot session")
	}
	for _, stamp := range []string{h.Session.CreatedAt, h.Session.UpdatedAt} {
		if _, err := time.Parse(time.RFC3339Nano, stamp); err != nil {
			t.Fatal("missing Bot session time", err)
		}
	}
	if h.Unused == nil || !*h.Unused || h.MainOrigin != "bot" {
		t.Fatal(h)
	}
	if _, err := s.db.Exec("INSERT INTO harness_runs(id,session_id,input_id,status,created_at,updated_at) VALUES('r',?,'i','running','','')", a); err != nil {
		t.Fatal(err)
	}
	h, err := s.PersonalHome(ctx)
	if err != nil || h.Unused == nil || *h.Unused || h.Revision != rev || h.MainOrigin != "bot" {
		t.Fatal(h, err)
	}
	h = set(b)
	if len(h.PastSessions) != 1 || h.PastSessions[0].SessionID != a || h.PastSessions[0].Session.CWD != dir {
		t.Fatal(h)
	}
	if _, err = time.Parse(time.RFC3339Nano, h.PastSessions[0].EndedAt); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err = s.db.QueryRow("SELECT value FROM harness_node_meta WHERE key=?", personalHomeKey).Scan(&raw); err != nil || strings.Contains(raw, "cwd") || strings.Contains(raw, "unused") {
		t.Fatal(raw, err)
	}
	if _, err = s.ResumePersonalTopic(ctx, local, rev); !errors.Is(err, harness.ErrInvalidInput) {
		t.Fatal("local topic accepted", err)
	}
	h, err = s.ResumePersonalTopic(ctx, a, rev)
	if err != nil || h.MainOrigin != "bot" || len(h.PastSessions) != 1 || h.PastSessions[0].SessionID != b {
		t.Fatal(h, err)
	}
	rev = h.Revision
	if _, err = s.db.Exec("UPDATE harness_sessions SET archived_at=? WHERE id=?", timestamp(), b); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ResumePersonalTopic(ctx, b, rev); !errors.Is(err, harness.ErrInvalidInput) {
		t.Fatal(err)
	}
	if h, err = s.PersonalHome(ctx); err != nil || h.Revision != rev || len(h.PastSessions) != 0 {
		t.Fatal(h, err)
	}
	if _, _, err = s.purgeSession(ctx, b, false); err != nil {
		t.Fatal(err)
	}
	if h, err = s.PersonalHome(ctx); err != nil || h.Revision != rev+1 || len(h.PastSessions) != 0 {
		t.Fatal(h, err)
	}
	rev = h.Revision
	for range homeHistoryLimit + 1 {
		h = set(create())
	}
	if len(h.PastSessions) != homeHistoryLimit {
		t.Fatal(len(h.PastSessions))
	}
	for _, p := range h.PastSessions {
		if p.SessionID == a {
			t.Fatal("oldest reference retained")
		}
	}
	if _, err = s.ResumePersonalTopic(ctx, a, rev); !errors.Is(err, harness.ErrInvalidInput) {
		t.Fatal("oldest session deleted or hidden")
	}
}

func TestPersonalHomeConcurrentReplaceAndDelete(t *testing.T) {
	s, _ := newSessionTestStore(t)
	ctx := context.Background()
	ids := []string{}
	results := make(chan error, 2)
	for range 2 {
		x, err := s.CreateSession(ctx, t.TempDir(), "test")
		if err != nil {
			t.Fatal(err)
		}
		x.ApprovalMode = harness.ApprovalFullAccess
		if err = s.SaveConfig(ctx, x); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, x.ID)
	}
	for _, id := range ids {
		go func() { _, err := s.seedTopic(ctx, id, 0); results <- err }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrHomeChanged) {
		t.Fatal(first, second)
	}
	h, err := s.PersonalHome(ctx)
	if err != nil || h.Revision != 1 || h.State != "ready" {
		t.Fatal(h, err)
	}
	other := ids[0]
	if h.MainSessionID == other {
		other = ids[1]
	}
	if _, err = s.seedTopic(ctx, other, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.purgeSession(ctx, h.MainSessionID, false); err != nil {
		t.Fatal(err)
	}
	if h, err = s.PersonalHome(ctx); err != nil || h.MainSessionID != other || h.Revision != 3 {
		t.Fatal(h, err)
	}
}
