package service_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func TestNativeTeamWriterLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cfg, st := nativeFixture(t, "ok", "")
	cfg.MaxActive = 10
	base := cfg.Profiles["member"]
	child := filepath.Join(base.Workspace, "sub")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	domain := func(p config.Profile, id string) {
		raw, err := os.ReadFile(p.Config)
		if err != nil {
			t.Fatal(err)
		}
		updated := strings.Replace(string(raw), "local_acp:\n", "local_acp:\n  storage_domain: "+id+"\n", 1)
		if err = os.WriteFile(p.Config, []byte(updated), 0600); err != nil {
			t.Fatal(err)
		}
	}
	domain(base, "shared")
	alias := base
	alias.Name = "alias"
	cfg.Profiles[alias.Name] = alias
	for _, spec := range []struct{ name, root, domain string }{
		{"same", base.Workspace, "other"}, {"nested", child, "child"}, {"mount", "", "shared"}, {"separate", "", "independent"},
	} {
		other, _ := nativeFixture(t, "ok", "")
		p := other.Profiles["member"]
		p.Name = spec.name
		if spec.root != "" {
			p.Workspace = spec.root
		}
		domain(p, spec.domain)
		cfg.Profiles[p.Name] = p
	}
	send := func(name, profile string, write bool) team.Job {
		t.Helper()
		tm, err := st.CreateTeam(ctx, name, name, "", []store.NewMember{{Name: "A", Profile: profile}})
		if err != nil {
			t.Fatal(err)
		}
		members, err := st.Members(ctx, tm.ID)
		if err != nil {
			t.Fatal(err)
		}
		id := members[0].ID
		input := store.RunInput{MemberIDs: []string{id}}
		text := "reader"
		if write {
			text = "restart-write"
			input.Grants = []team.Grant{{MemberID: id, WriteFiles: []string{"restarted.txt"}}}
		}
		j, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: id, Text: text, RequestKey: name, Access: "review", Input: input})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	var stop context.CancelFunc
	start := func() {
		srv := service.New(cfg, st, nil, nil)
		srv.Tick, srv.Poll, srv.RetryBackoff = 40*time.Millisecond, 40*time.Millisecond, 250*time.Millisecond
		c, quit := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- srv.Serve(c, ctx) }()
		stop = func() {
			quit()
			if e := <-done; e != nil && ctx.Err() == nil {
				t.Error(e)
			}
			stop = nil
		}
	}
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	read := func(id string) team.Job {
		t.Helper()
		j, err := st.Job(ctx, id)
		if err != nil || j.Status == team.StatusBlocked || j.Status == team.StatusFailed {
			t.Fatalf("job %s %s %v", j.Status, j.Error, err)
		}
		return j
	}
	wait := func(j team.Job, status string, version int64) team.Job {
		t.Helper()
		for {
			j = read(j.ID)
			if j.Status == status && j.ApprovalVersion > version {
				return j
			}
			if team.Terminal(j.Status) || ctx.Err() != nil {
				t.Fatalf("%s instead of %s", j.Status, status)
			}
			time.Sleep(60 * time.Millisecond)
		}
	}
	start()
	first := wait(send("first", "member", true), team.StatusWaitingInput, 0)
	stop()
	conflicts := map[string]team.Job{}
	for _, profile := range []string{"alias", "same", "nested", "mount"} {
		conflicts[profile] = send(profile, profile, true)
	}
	independent := send("separate", "separate", true)
	reader := send("reader", "member", false)
	start()
	resumed := wait(first, team.StatusWaitingInput, first.ApprovalVersion)
	if first.RunID != resumed.RunID {
		t.Fatal("lease owner changed")
	}
	other := wait(independent, team.StatusWaitingInput, 0)
	wait(reader, team.StatusCompleted, -1)
	// A queued status alone is inconclusive. Check each losing writer reached
	// the host and bound its scope before asserting admission was withheld.
	for name, j := range conflicts {
		path := filepath.Join(cfg.Profiles[name].DataDir, "harness.db")
		for {
			if _, err := os.Stat(path); err == nil {
				break
			}
			if ctx.Err() != nil {
				t.Fatal(name, ctx.Err())
			}
			time.Sleep(60 * time.Millisecond)
		}
		db := readOnlyDatabase(t, path)
		for {
			var n int
			err := db.QueryRowContext(ctx, "SELECT count(*) FROM harness_session_configs WHERE json_extract(role_config,'$.team.scopeId')=? AND json_extract(role_config,'$.team.bindingId') IS NOT NULL", j.ScopeID).Scan(&n)
			if err == nil && n == 1 {
				break
			}
			if ctx.Err() != nil {
				t.Fatalf("%s no binding %v", name, err)
			}
			time.Sleep(80 * time.Millisecond)
		}
		if current := read(j.ID); current.Status != team.StatusQueued || current.MessageID != "" {
			t.Fatalf("overlap %s %s", name, current.Status)
		}
	}
	db := readOnlyDatabase(t, cfg.Database)
	leases := func(want int) {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM workspace_leases").Scan(&n); err != nil || n != want {
			t.Fatalf("leases=%d want=%d %v", n, want, err)
		}
	}
	leases(2)
	for name, j := range conflicts {
		if name != "same" {
			if _, err := st.Cancel(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, j := range []team.Job{resumed, other} {
		if _, err := st.Decide(ctx, j.ID, "allow_once", j.ApprovalVersion); err != nil {
			t.Fatal(err)
		}
		wait(j, team.StatusCompleted, -1)
	}
	next := wait(conflicts["same"], team.StatusWaitingInput, 0)
	if _, err := st.Decide(ctx, next.ID, "reject", next.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	wait(next, team.StatusCompleted, -1)
	leases(0)
	for _, p := range []config.Profile{base, cfg.Profiles["separate"]} {
		data, err := os.ReadFile(filepath.Join(p.Workspace, "restarted.txt"))
		if err != nil || string(data) != "after restart" {
			t.Fatalf("file %s %v", p.Name, err)
		}
	}
	t.Log("four bound competitors queued across restart, two independent leases, reader completed, zero leases after settlement")
}
