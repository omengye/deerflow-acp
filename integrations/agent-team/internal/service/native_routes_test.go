package service_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func TestNativeTeamModelRouting(t *testing.T) {
	cfg, st := nativeFixture(t, "unused", "")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var calls [2]atomic.Int32
	endpoint := func(n int) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls[n].Add(1)
			var body struct {
				Model    string
				Effort   string `json:"reasoning_effort"`
				Messages []struct {
					Role    string
					Content json.RawMessage
				}
				Tools []struct{ Function struct{ Name string } }
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			var system, user string
			for _, m := range body.Messages {
				if m.Role == "system" {
					system += string(m.Content)
				} else if m.Role == "user" {
					user += string(m.Content)
				}
			}
			role, effort := "ROLE_ALPHA", ""
			if strings.Contains(user, "route-beta") {
				role = "ROLE_BETA"
			}
			if strings.Contains(user, "route-override") {
				effort = "high"
			}
			if body.Model != "same-public-id" || !strings.Contains(system, role) || effort != body.Effort || (n == 0) != strings.Contains(user, "route-alpha") {
				t.Errorf("endpoint %d model=%s role=%s present=%v effort=%q", n, body.Model, role, strings.Contains(system, role), body.Effort)
			}
			if strings.Contains(system, "ROLE_ALPHA") && strings.Contains(system, "ROLE_BETA") {
				t.Error("role leak")
			}
			for _, tool := range body.Tools {
				switch tool.Function.Name {
				case "task", "background_agent", "write_file", "edit_file", "str_replace", "write_todos", "skill", "bash", "generate_image", "web_search":
					t.Errorf("role received %s", tool.Function.Name)
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"answer-%d\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", n)
		}))
		t.Cleanup(server.Close)
		return server.URL + "/v1"
	}
	p := cfg.Profiles["member"]
	p.Permission = config.PermissionAlways
	cfg.Profiles[p.Name] = p
	source := fmt.Sprintf(`config_version: eino-harness-v1
local_acp:
  permission_mode: dangerous
  session_cleanup_enabled: false
models:
  - name: first
    model: same-public-id
    provider: openai
    api_key: fixture-a
    base_url: %s
    context_window: 131072
  - name: second
    model: same-public-id
    provider: openai
    api_key: fixture-b
    base_url: %s
    context_window: 131072
    reasoning_efforts: [high]
default_model: first
subagents:
  enabled: true
  custom_agents:
    alpha:
      description: Reader A
      system_prompt: ROLE_ALPHA
      usage: team_only
      model: first
      tools: [read_file]
      skills: []
    beta:
      description: Reader B
      system_prompt: ROLE_BETA
      usage: team_only
      model: second
      tools: [read_file]
      skills: []
skills:
  enabled: true
  path: ./skills
summarization:
  enabled: false
memory:
  enabled: true
  single_user: true
`, endpoint(0), endpoint(1))
	if err := os.MkdirAll(filepath.Join(filepath.Dir(p.Config), "skills"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.Config, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	var first, second string
	for i := 0; i < 2; i++ {
		offline := p
		offline.Name = "offline"
		offline.Bridge = filepath.Join(filepath.Dir(p.Config), "offline-bridge")
		if _, err := service.InspectProfile(ctx, cfg, offline); err == nil {
			t.Fatal("offline node reported available")
		}
		node, err := service.InspectProfile(ctx, cfg, p)
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		for _, option := range node["models"].([]any) {
			info := option.(map[string]any)
			switch info["name"] {
			case "first":
				first = info["value"].(string)
			case "second":
				second = info["value"].(string)
			}
		}
	}
	if first == "" || second == "" || first == second {
		t.Fatalf("ambiguous routes %q %q", first, second)
	}
	tm, err := st.CreateTeam(ctx, "route", "Routing", "", []store.NewMember{{Name: "Alpha", Profile: p.Name, Role: "alpha"}, {Name: "Beta", Profile: p.Name, Role: "beta"}, {Name: "Override", Profile: p.Name, Role: "alpha", Model: second, ReasoningEffort: "high"}})
	if err != nil {
		t.Fatal(err)
	}
	members, err := st.Members(ctx, tm.ID)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{members[0].ID, members[1].ID, members[2].ID}
	input := store.RunInput{MemberIDs: ids}
	for _, field := range []string{"role", "model", "effort"} {
		bad := append([]team.Member(nil), members...)
		switch field {
		case "role":
			bad[1].Role = "missing"
		case "model":
			bad[1].Model = "missing"
		case "effort":
			bad[1].ReasoningEffort = "low"
		}
		if _, err := service.Preflight(ctx, cfg, bad, input, false); err == nil {
			t.Fatalf("invalid %s preflight accepted", field)
		}
	}
	input.Prepared, err = service.Preflight(ctx, cfg, members, input, false)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		actual := input.Prepared[id].Work.Effective
		if actual.Model != []string{first, second, second}[i] || actual.ModelSource != []string{"role", "role", "member"}[i] || actual.ReasoningEffort != []string{"", "", "high"}[i] || actual.Subagents {
			t.Fatalf("route %d %v", i, actual)
		}
	}
	if input.Prepared[ids[0]].Work.Effective.RouteRevision == input.Prepared[ids[1]].Work.Effective.RouteRevision {
		t.Fatal("provider identity omitted")
	}
	count := func(table string) int {
		t.Helper()
		db := readOnlyDatabase(t, filepath.Join(p.DataDir, "harness.db"))
		defer db.Close()
		var n int
		if err = db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count("harness_sessions") != 0 || count("harness_tool_receipts") != 0 || calls[0].Load()+calls[1].Load() != 0 {
		t.Fatal("probe side effects")
	}
	enqueue := func(i int, key string) team.Job {
		t.Helper()
		j, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: ids[i], Text: key, RequestKey: key, Input: input, Access: "review"})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	run := func(jobs []team.Job) {
		t.Helper()
		runctx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		srv := service.New(cfg, st, nil, nil)
		srv.Tick = 50 * time.Millisecond
		go func() { done <- srv.Run(runctx) }()
		defer func() { stop(); <-done }()
		for i, j := range jobs {
			for {
				current, e := st.Job(ctx, j.ID)
				if e != nil || current.Status == team.StatusBlocked {
					t.Fatalf("route execution %v %s", e, current.Error)
				}
				if team.Terminal(current.Status) {
					jobs[i] = current
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(100 * time.Millisecond):
				}
			}
		}
	}
	jobs := []team.Job{enqueue(0, "route-alpha"), enqueue(1, "route-beta"), enqueue(2, "route-override")}
	run(jobs)
	for i, j := range jobs {
		if j.Status != team.StatusCompleted || result(j) != []string{"answer-0", "answer-1", "answer-1"}[i] {
			t.Fatalf("route %d status=%s %s %s", i, j.Status, j.Error, result(j))
		}
	}
	if jobs[0].SessionID == jobs[1].SessionID || jobs[0].ScopeID == jobs[1].ScopeID || calls[0].Load() != 1 || calls[1].Load() != 2 {
		t.Fatal("route or isolation mismatch")
	}
	assertNoPersonalCapture(t, p.DataDir)
	queued := []team.Job{enqueue(2, "stale-route")}
	if out, err := exec.CommandContext(ctx, p.Bridge, "--stop-daemon", "--config", p.Config, "--runtime-dir", p.RuntimeDir).CombinedOutput(); err != nil {
		t.Fatalf("daemon stop %v %.180s", err, out)
	}
	if err = os.WriteFile(p.Config, []byte(strings.Replace(source, "default_model: first", "default_model: second", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	run(queued)
	if queued[0].Status != team.StatusFailed || !strings.Contains(queued[0].Error, "invalid_selection") || queued[0].MessageID != "" || calls[0].Load() != 1 || calls[1].Load() != 2 {
		t.Fatalf("stale queued route ran %s %s", queued[0].Status, queued[0].Error)
	}
	t.Logf("two routes, model calls %d and %d, stale queued selection rejected before prompt", calls[0].Load(), calls[1].Load())
}
