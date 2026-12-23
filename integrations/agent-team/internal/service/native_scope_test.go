package service_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func scopeReply(t *testing.T, user string, n int, last string, tool func(string) string) (string, string, string) {
	var payload struct {
		Request string
		Team    team.Context
	}
	if err := json.Unmarshal([]byte(user[strings.LastIndex(user, "\n{\n")+1:]), &payload); err != nil || payload.Team.Collaboration == nil {
		t.Errorf("scope payload %v", err)
		return "invalid", "", ""
	}
	if payload.Team.Collaboration.Coordinating {
		return `{"action":"complete"}`, "", ""
	}
	ids := strings.Fields(payload.Request)
	if len(ids) != 6 || strings.Contains(user, "PRIVATE-DATA") {
		t.Error("invalid or leaking scope")
		return "invalid", "", ""
	}
	if n > 0 && (!strings.Contains(last, "unavailable") || strings.Contains(last, "PRIVATE-DATA") || strings.Contains(last, "VISIBLE-EXCERPT") || strings.Contains(last, "dispatch")) {
		t.Errorf("scope probe %d: %.200s", n, last)
	}
	if n >= len(ids) {
		return "all references withheld", "", ""
	}
	return "", tool("read_team_result"), fmt.Sprintf(`{"job_id":%q}`, ids[n])
}

// Seed earlier attempts in the store, then dispatch the current reader through
// Bridge and the daemon. Drop only the full text of a valid published result
// after its reference reached the reader. Restore it for final settlement.
func TestNativeTeamResultScope(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 65*time.Second)
	defer cancel()
	var mu sync.Mutex
	var db *sql.DB
	var current, teamID string
	removed, restored := false, false
	body := strings.Repeat("VISIBLE-EXCERPT ", 4500)
	cfg, st := nativeFixture(t, "ok", "", func(system, user, last string) {
		if !strings.Contains(user, "native-scope-check") || strings.Contains(user, `"coordinating": true`) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if !removed {
			res, err := db.ExecContext(ctx, "DELETE FROM job_outputs WHERE job_id=?", current)
			if err != nil {
				t.Error(err)
				return
			}
			n, _ := res.RowsAffected()
			if n != 1 {
				t.Errorf("affected rows %d", n)
			}
			removed = true
		} else if !restored && strings.Contains(last, "unavailable") {
			_, err := db.ExecContext(ctx, "INSERT INTO job_outputs(job_id,team_id,text) VALUES(?,?,?)", current, teamID, body)
			if err != nil {
				t.Error(err)
			}
			restored = true
		}
	})
	// Read-only result probes should reach the scoped resolver under Auto.
	profile := cfg.Profiles["member"]
	profile.Permission = config.PermissionAuto
	cfg.Profiles["member"] = profile
	tm, err := st.CreateTeam(ctx, "refs", "Refs", "", []store.NewMember{{Name: "A", Profile: "member"}, {Name: "B", Profile: "member"}, {Name: "C", Profile: "member"}})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := st.Members(ctx, tm.ID)
	if err != nil {
		t.Fatal(err)
	}
	finish := func(id, status, text string) {
		t.Helper()
		if _, e := st.Freeze(ctx, id, "fixture-"+id, "input"); e != nil {
			t.Fatal(e)
		}
		if _, e := st.Admitted(ctx, id, id+"/user", id); e != nil {
			t.Fatal(e)
		}
		if _, e := st.Finish(ctx, id, status, text, ""); e != nil {
			t.Fatal(e)
		}
		if e := st.AdvancePlans(ctx, cfg.GrantKey); e != nil {
			t.Fatal(e)
		}
	}
	pending := func() team.Job {
		t.Helper()
		j, e := st.Unfinished(ctx)
		if e != nil || len(j) != 1 {
			t.Fatalf("jobs=%d err=%v", len(j), e)
		}
		return j[0]
	}
	other := func(member, key string) string {
		j, _, e := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: member, RequestKey: key, Text: "unrelated", Access: "review"})
		if e != nil {
			t.Fatal(e)
		}
		finish(j.ID, team.StatusCompleted, "PRIVATE-DATA")
		return j.ID
	}
	unrelated, outsider := other("A", "another-thread"), other("C", "nonparticipant")
	thread, err := st.Collaborate(ctx, tm.ID, "", "scope", store.CollaborationRequest{Body: "native-scope-check", MemberIDs: []string{ms[0].ID, ms[1].ID}}, cfg.GrantKey)
	if err != nil {
		t.Fatal(err)
	}
	private := pending().ID
	finish(private, team.StatusCompleted, `{"action":"dispatch","assignments":[{"member":"A","task":"prepare evidence"}]}`)
	obsolete := pending().ID
	finish(obsolete, team.StatusFailed, "PRIVATE-DATA")
	ts, err := st.Timeline(ctx, thread)
	if err != nil || len(ts) != 1 || len(ts[0].Steps) == 0 || ts[0].Status != "paused" {
		t.Fatal("no paused step", err)
	}
	s := ts[0].Steps[0]
	if err = st.ChangeThread(ctx, store.ThreadChange{Op: "retry", TeamID: tm.ID, Thread: thread, RunID: ts[0].ID, Index: s.Index, Attempt: s.Attempt}, cfg.GrantKey); err != nil {
		t.Fatal(err)
	}
	valid := pending().ID
	finish(valid, team.StatusCompleted, body)
	sameWave := team.Identity(tm.ID, "user", team.Identity("desktop-step", ts[0].ID, "3", "1"))
	ids := strings.Join([]string{valid, unrelated, outsider, private, obsolete, sameWave}, " ")
	finish(pending().ID, team.StatusCompleted, fmt.Sprintf(`{"action":"dispatch","assignments":[{"member":"A","task":"peer"},{"member":"B","task":%q}]}`, ids))
	j, err := st.Job(ctx, sameWave)
	if err != nil || j.MemberID != ms[0].ID {
		t.Fatal("missing peer", err)
	}
	finish(sameWave, team.StatusCompleted, "PRIVATE-DATA")
	reader := pending()
	if allowed, e := st.ScopedResult(ctx, reader.ID, valid); e != nil || !allowed {
		t.Fatal("lost valid reference", e)
	}
	path := filepath.ToSlash(cfg.Database)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path}
	conn, err := sql.Open("sqlite", u.String()+"?mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mu.Lock()
	db, current, teamID = conn, valid, tm.ID
	mu.Unlock()
	srv := service.New(cfg, st, nil, nil)
	srv.Tick, srv.Poll = 40*time.Millisecond, 40*time.Millisecond
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for {
		job, err := st.Job(ctx, reader.ID)
		if err != nil {
			t.Fatal(err)
		}
		if team.Terminal(job.Status) || job.Status == team.StatusBlocked {
			mu.Lock()
			ok := removed && restored
			mu.Unlock()
			if !ok || job.Status != team.StatusCompleted || result(job) != "all references withheld" {
				t.Fatalf("injected=%v status=%s error=%s result=%.130s", ok, job.Status, job.Error, result(job))
			}
			t.Log("no body for expired reference, other thread, nonparticipant, private decision, void attempt or same wave")
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(70 * time.Millisecond):
		}
	}
}
