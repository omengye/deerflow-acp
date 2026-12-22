package service_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// Force the scheduler to claim completion when one piece of evidence is
// absent. These short drafts are delivered in the result, without a file grant.
func researchReply(t *testing.T, user string, n int, last string, tool func(string) string) (string, string, string) {
	var payload struct{ Team team.Context }
	if err := json.Unmarshal([]byte(user[strings.LastIndex(user, "\n{\n")+1:]), &payload); err != nil || payload.Team.Collaboration == nil {
		t.Errorf("research payload: %v", err)
		return "invalid", "", ""
	}
	c := payload.Team.Collaboration
	step := len(payload.Team.Previous)
	if c.Goal == "proof-weather" {
		if c.Coordinating {
			switch step {
			case 0:
				return `{"action":"dispatch","assignments":[{"member":"Developer","delivery":"text","task":"查询北京通州天气"}]}`, "", ""
			case 1:
				return `{"action":"dispatch","assignments":[{"member":"Reviewer","task":"独立核查来源"}]}`, "", ""
			default:
				return `{"action":"complete"}`, "", ""
			}
		}
		if c.Delivery != "text" {
			t.Error("text delivery mode missing")
		}
		if c.Purpose == "deliverable" {
			if n == 0 {
				return "", tool("web_search"), `{"query":"北京通州天气"}`
			}
			if !strings.Contains(last, citation) {
				t.Errorf("missing fixture result %.100s", last)
			}
			return "北京通州天气测试预报 " + citation, "", ""
		}
		if c.Purpose != "review" || c.Artifact == "" || len(c.Evidence) < 2 {
			t.Error("text review needs a version and verifiable evidence")
		}
		if n == 0 {
			v, _ := json.Marshal(team.Verdict{Verdict: "pass", Summary: "来源与答复一致", Evidence: c.Evidence, Revision: c.Artifact})
			return "", tool("submit_verdict"), string(v)
		}
		if !strings.Contains(last, "pending_settlement") {
			t.Errorf("text verdict %.100s", last)
		}
		return "核查通过", "", ""
	}
	if c.Coordinating {
		sequence := []string{"Researcher", "Writer", "FactChecker"}
		switch c.Goal {
		case "proof-early":
			sequence = []string{"Researcher", "FactChecker"}
		case "proof-source":
			sequence = sequence[:2]
		case "proof-revised":
			sequence = append(sequence, "Writer")
		}
		if step >= len(sequence) {
			return `{"action":"complete"}`, "", ""
		}
		return fmt.Sprintf(`{"action":"dispatch","assignments":[{"member":%q,"task":"check evidence %d"}]}`, sequence[step], step), "", ""
	}
	switch c.Purpose {
	case "research":
		if c.Goal != "proof-offline" {
			if n == 0 {
				return "", tool("web_search"), `{"query":"verified result"}`
			}
			if !strings.Contains(last, citation) {
				t.Errorf("missing network result: %.100s", last)
			}
		}
		return "Evidence " + citation, "", ""
	case "draft":
		draft := fmt.Sprintf("Draft number %d", step)
		if c.Goal != "proof-source" {
			draft += " " + citation
		}
		return draft, "", ""
	case "fact_check":
		if n == 0 {
			v, _ := json.Marshal(team.Verdict{Verdict: "pass", Summary: "Matched source", Evidence: c.Evidence, Revision: c.Artifact})
			return "", tool("submit_verdict"), string(v)
		}
		if !strings.Contains(last, "pending_settlement") {
			t.Errorf("missing verdict: %.120s", last)
		}
		return "Fact check accepted", "", ""
	}
	t.Errorf("unexpected step %s", c.Purpose)
	return "invalid", "", ""
}

func TestNativeTeamResearchBoundary(t *testing.T) {
	cfg, st := nativeFixture(t, "ok", "")
	var searches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		searches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"url":"https://research.example/source","title":"Verified report","content":"Sample evidence"}]}`)
	}))
	defer server.Close()
	p := cfg.Profiles["member"]
	p.Permission = config.PermissionAlways
	cfg.Profiles[p.Name] = p
	raw, err := os.ReadFile(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(p.Config, append(raw, []byte(`tools:
  - name: web_search
search:
  default_provider: searxng
  providers:
    searxng:
      base_url: `+server.URL+"\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 110*time.Second)
	defer cancel()
	tm, err := st.CreateTeam(ctx, "proof", "Research", "", []store.NewMember{
		{Name: "Researcher", Seat: "lead", Slot: "researcher", Profile: p.Name, Permission: config.PermissionAlways},
		{Name: "Writer", Slot: "writer", Profile: p.Name},
		{Name: "FactChecker", Seat: "reviewer", Slot: "fact_checker", Profile: p.Name, Permission: config.PermissionDeny},
	}, store.TeamOptions{CompletionPolicy: "research_check"})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := st.Members(ctx, tm.ID)
	if err != nil {
		t.Fatal(err)
	}
	srv := service.New(cfg, st, nil, nil)
	srv.Tick, srv.Poll, srv.PlanEvery = 40*time.Millisecond, 40*time.Millisecond, 80*time.Millisecond
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	defer func() { cancel(); <-done }()
	t.Run("text-weather", func(t *testing.T) {
		weather, err := st.CreateTeam(ctx, "weather", "Weather", "", []store.NewMember{
			{Name: "Lead", Seat: "lead", Slot: "product-manager", Profile: p.Name},
			{Name: "Developer", Slot: "developer", Profile: p.Name},
			{Name: "Reviewer", Seat: "reviewer", Slot: "reviewer", Profile: p.Name},
		}, store.TeamOptions{CompletionPolicy: "implementation_review"})
		if err != nil {
			t.Fatal(err)
		}
		members, err := st.Members(ctx, weather.ID)
		if err != nil {
			t.Fatal(err)
		}
		dev := members[1].ID
		prepared := map[string]store.Prepared{dev: {Work: acp.Resolution{RoleGrant: &team.Grant{MemberID: dev, WebTools: []string{"web_search"}}}}}
		before := searches.Load()
		id, err := st.Collaborate(ctx, weather.ID, "", "weather", store.CollaborationRequest{Body: "proof-weather", Prepared: prepared}, cfg.GrantKey)
		if err != nil {
			t.Fatal(err)
		}
		for {
			ts, err := st.Timeline(ctx, id)
			if err != nil || len(ts) != 1 {
				t.Fatalf("timeline: %v", err)
			}
			turn := ts[0]
			if turn.Status != "running" {
				if turn.Status != "completed" || len(turn.Steps) != 2 || searches.Load() != before+1 {
					t.Fatalf("status=%s missing=%v steps=%+v", turn.Status, turn.Missing, turn.Steps)
				}
				a, b := turn.Steps[0], turn.Steps[1]
				if a.Evidence == nil || a.Evidence.Written || a.Evidence.TextDigest == "" || a.Artifact == "" || a.Artifact != b.Artifact || b.Evidence == nil || b.Evidence.Verdict == nil || b.Evidence.Verdict.Verdict != "pass" {
					t.Fatalf("wrong revision or verdict: %+v %+v", a, b)
				}
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(70 * time.Millisecond):
			}
		}
	})
	for _, tc := range []struct {
		goal, reason string
		searches     int32
		stages       int
	}{
		{"proof-offline", "检索", 0, 1},
		{"proof-source", "来源", 1, 2},
		{"proof-early", "先交付", 1, 1},
		{"proof-revised", "独立复核", 1, 4},
		{"proof-complete", "", 1, 3},
	} {
		t.Run(tc.goal, func(t *testing.T) {
			before := searches.Load()
			id, err := st.Collaborate(ctx, tm.ID, "", tc.goal, store.CollaborationRequest{Body: tc.goal, CompletionPolicy: "research_check", ExpectedTeamRevision: tm.Revision, Prepared: map[string]store.Prepared{ms[0].ID: {Work: acp.Resolution{RoleGrant: &team.Grant{MemberID: ms[0].ID, WebTools: []string{"web_search"}}}}}}, cfg.GrantKey)
			if err != nil {
				t.Fatal(err)
			}
			var turn store.Turn
			for {
				ts, err := st.Timeline(ctx, id)
				if err != nil || len(ts) != 1 {
					t.Fatalf("timeline %v %d", err, len(ts))
				}
				turn = ts[0]
				if turn.Status != "running" {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(70 * time.Millisecond):
				}
			}
			reason, stages := strings.Join(turn.Missing, ","), 0
			for _, step := range turn.Steps {
				reason += step.Error
				if !step.Coordinating {
					stages++
					if step.Status != team.StatusCompleted {
						t.Fatalf("step failed: %s %s", step.Status, step.Error)
					}
				}
			}
			want := "paused"
			if tc.reason == "" {
				want = "completed"
			}
			if turn.Status != want || !strings.Contains(reason, tc.reason) || searches.Load()-before != tc.searches || stages != tc.stages {
				t.Fatalf("status=%s stages=%d searches=%d reason=%s", turn.Status, stages, searches.Load()-before, reason)
			}
			if tc.goal == "proof-revised" && (turn.Steps[1].Artifact == turn.Steps[3].Artifact || turn.Steps[2].Artifact != turn.Steps[1].Artifact) {
				t.Fatal("review revision drift")
			}
			var effective int
			db := readOnlyDatabase(t, cfg.Database)
			if err := db.QueryRowContext(ctx, "SELECT count(*) FROM review_verdicts WHERE run_id=? AND effective=1", turn.ID).Scan(&effective); err != nil || (want == "completed" && effective != 1) || (want == "paused" && effective != 0) {
				t.Fatalf("effective=%d err=%v", effective, err)
			}
			t.Logf("%s stages=%d searches=%d effective=%d missing=%s", turn.Status, stages, tc.searches, effective, tc.reason)
		})
	}
}
