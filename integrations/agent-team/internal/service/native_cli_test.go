package service_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func TestNativeTeamCLI1A(t *testing.T)               { nativeCLIFlow(t, "direct") }
func TestNativeTeamCLI1B(t *testing.T)               { nativeCLIFlow(t, "verify") }
func TestNativeTeamReworkAndPagination(t *testing.T) { nativeCLIFlow(t, "rework") }

func TestNativeTeamStopRace(t *testing.T) { nativeCLIFlow(t, "stop-race") }

func TestNativeTeamReviewBoundary(t *testing.T) {
	for _, when := range []string{"before-job-settlement", "before-run-settlement", "cancel-review"} {
		t.Run(when, func(t *testing.T) { nativeCLIFlow(t, when) })
	}
}

// G01 requires more than 50 KiB with multibyte and escaped text. Keep the
// native path multi-page without replaying an oversized history on every call.
// TestReadTeamResultPagesTheFullAnswer exercises worst-case JSON expansion.
var longDelivery = "Completed update\n" + strings.Repeat("核查记录及证据\\\"\n", 2200) + "完毕"

func scriptedRework(t *testing.T, user string, n int, last string, tool func(string) string, tools int, expected *atomic.Int64) (string, string, string) {
	t.Helper()
	var payload struct{ Team team.Context }
	idx := strings.LastIndex(user, "\n{\n") + 1
	if idx < 0 || json.Unmarshal([]byte(user[idx:]), &payload) != nil || payload.Team.Collaboration == nil {
		t.Errorf("invalid collaboration prompt %.250s", user)
		return "invalid", "", ""
	}
	c, prev := payload.Team.Collaboration, payload.Team.Previous
	if c.Coordinating {
		if tools != 0 {
			t.Errorf("coordinator has %d tools", tools)
		}
		switch len(prev) {
		case 0, 2:
			if len(prev) == 2 && (prev[1].Verdict == nil || prev[1].Verdict.Verdict != "changes_requested") {
				t.Error("first verdict unavailable to lead")
			}
			return `{"action":"dispatch","assignments":[{"member":"Developer","task":"apply revision"}]}`, "", ""
		case 1, 3:
			return `{"action":"dispatch","assignments":[{"member":"Reviewer","task":"inspect revision"}]}`, "", ""
		default:
			return `{"action":"complete"}`, "", ""
		}
	}
	if n == 0 {
		return "", tool("read_file"), `{"path":"docs/report.md"}`
	}
	if c.Purpose == "deliverable" {
		before, after := "total 41", "total 42"
		if len(prev) > 0 {
			before, after = after, "total 43"
		}
		if n == 1 {
			if !strings.Contains(last, before) {
				t.Errorf("stale read %.150s", last)
			}
			return "", tool("str_replace"), fmt.Sprintf(`{"path":"docs/report.md","old_str":%q,"new_str":%q,"expected_version":"%x"}`, before, after, sha256.Sum256([]byte(before)))
		}
		if len(prev) > 0 {
			return longDelivery, "", ""
		}
		return "Developer revision one", "", ""
	}
	if strings.Contains(last, "pending_settlement") {
		return "Review recorded", "", ""
	}
	if c.Purpose != "review" || len(prev) == 0 {
		t.Error("unexpected assignment")
		return "invalid", "", ""
	}
	verdict := "changes_requested"
	if len(prev) > 1 {
		verdict = "pass"
		latest := prev[len(prev)-1]
		full := longDelivery
		if !latest.Truncated || latest.ResultJobID == "" || latest.TotalBytes != len(full) {
			t.Errorf("incorrect reference: %s %d", latest.ResultJobID, latest.TotalBytes)
			return "invalid", "", ""
		}
		offset := 0
		if n > 1 {
			var page struct {
				JobID  string `json:"job_id"`
				Result struct {
					Offset   int
					Text     string
					Next     int `json:"next_offset"`
					Complete bool
				}
			}
			var envelope struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			}
			if len(last) > 8<<10 || json.Unmarshal([]byte(last), &envelope) != nil || len(envelope.Content) != 1 {
				t.Errorf("invalid MCP page %d bytes %.120s", len(last), last)
				return "invalid", "", ""
			}
			last = envelope.Content[0].Text
			start, end := strings.Index(last, "{"), strings.LastIndex(last, "}")
			if start < 0 || end < start || json.Unmarshal([]byte(last[start:end+1]), &page) != nil || page.JobID != latest.ResultJobID || end-start+1 > team.ResponseBytes {
				t.Errorf("page %d invalid (%d bytes): %.160s", n, len(last), last)
				return "invalid", "", ""
			}
			r := page.Result
			offset = r.Offset + len(r.Text)
			if !expected.CompareAndSwap(int64(r.Offset), int64(offset)) || offset > len(full) || r.Text == "" || r.Offset < 0 || full[r.Offset:offset] != r.Text || r.Complete != (offset == len(full)) || !r.Complete && r.Next != offset {
				t.Errorf("corrupt page %d at %d", n, offset)
				return "invalid", "", ""
			}
		} else if !strings.Contains(last, "total 43") {
			t.Errorf("stale final version %.150s", last)
		}
		if offset < len(full) {
			return "", tool("read_team_result"), fmt.Sprintf(`{"job_id":%q,"offset":%d}`, latest.ResultJobID, offset)
		}
	} else if !strings.Contains(last, "total 42") {
		t.Errorf("missing first write %.150s", last)
	}
	raw, _ := json.Marshal(team.Verdict{Verdict: verdict, Revision: c.Artifact, Summary: "checked current file", Evidence: c.Evidence})
	return "", tool("submit_verdict"), string(raw)
}

func nativeCLIFlow(t *testing.T, scenario string) {
	collaborate, rework := scenario != "direct" && scenario != "stop-race", scenario == "rework"
	fault := collaborate && !rework && scenario != "verify"
	bridge, daemon, cli := os.Getenv("DEERFLOW_TEST_BRIDGE"), os.Getenv("DEERFLOW_TEST_GO_DAEMON"), os.Getenv("DEERFLOW_TEST_TEAM_MCP")
	if cli == "" || daemon == "" || bridge == "" || testing.Short() {
		t.Skip("requires packaged CLI, native Bridge and daemon")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	dir := t.TempDir()
	ws, rt, data := filepath.Join(dir, "project"), filepath.Join(dir, "runtime"), filepath.Join(dir, "data")
	for _, d := range []string{filepath.Join(ws, "docs"), filepath.Join(dir, "skills"), rt, data} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(ws, "docs", "report.md")
	yaml, toml := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "agent-team.toml")
	write := func(name, body string) {
		if err := os.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(file, "total 41")
	var injected atomic.Bool
	var cancelReview atomic.Pointer[func() error]
	model := nativeModel(t, "ok", func(system, user, last string) {
		private := strings.Contains(user, `"coordinating": true`)
		if private {
			if !strings.Contains(system, "Coordinate only.") || strings.Contains(system, "MARKDOWN-ONLY") || strings.Contains(system, "CODE-ONLY") {
				t.Error("business role reached the private coordinator")
			}
		} else if strings.Contains(user, `"stepPurpose": "deliverable"`) && !strings.Contains(system, "CODE-ONLY") {
			t.Error("developer lost business instruction")
		}
		if !fault || injected.Load() {
			return
		}
		pending := strings.Contains(last, "pending_settlement")
		settled := private && strings.Contains(user, "Review recorded")
		if scenario == "before-run-settlement" && settled || scenario != "before-run-settlement" && pending {
			if !injected.CompareAndSwap(false, true) {
				t.Error("duplicate fault")
				return
			}
			if scenario == "cancel-review" {
				f := cancelReview.Load()
				if f == nil {
					t.Error("missing review cancellation handle")
				} else if err := (*f)(); err != nil {
					t.Errorf("cancel review: %v", err)
				}
				return
			}
			if err := os.WriteFile(file, []byte("external revision"), 0600); err != nil {
				t.Errorf("cannot inject external change: %v", err)
			}
		}
	})
	defer model.Close()
	write(yaml, `config_version: eino-harness-v1
local_acp:
  permission_mode: auto
  permission_rules:
    - action: ask
      tool: str_replace
  session_cleanup_enabled: false
models:
  - name: fixture
    provider: openai
    model: fixture
    api_key: fixture-only-key
    base_url: `+model.URL+`/v1
    context_window: 131072
default_model: fixture
subagents:
  enabled: false
  custom_agents:
    developer:
      description: Edit reports
      usage: team_only
      system_prompt: CODE-ONLY. Read, then correct the file. Output only source code.
      tools: [read_file, str_replace]
      skills: []
    architect:
      description: Design reports
      usage: team_only
      system_prompt: MARKDOWN-ONLY. Always output a Markdown document.
      tools: [read_file]
      skills: []
    reviewer:
      description: Check reports
      usage: team_only
      system_prompt: Inspect the real file.
      tools: [read_file]
      skills: []
tools:
  - name: read_file
  - name: str_replace
  - name: write_file
skills:
  enabled: true
  path: ./skills
summarization:
  enabled: false
memory:
  enabled: true
  single_user: true
`)
	write(toml, fmt.Sprintf(`database = %q
mcp_command = %q
[profiles.local]
bridge = %q
daemon = %q
config = %q
runtime_dir = %q
data_dir = %q
workspace = %q
permission = "auto"
start_timeout_seconds = 45
`, filepath.Join(dir, "team.db"), cli, bridge, daemon, yaml, rt, data, ws))
	defer func() { _ = exec.Command(bridge, "--stop-daemon", "--config", yaml, "--runtime-dir", rt).Run() }()
	run := func(in string, dst any, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, cli, append([]string{"--config", toml}, args...)...)
		cmd.Stdin = strings.NewReader(in)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("CLI %s %v %s", args, err, stderr.String())
		}
		if dst != nil {
			if err = json.Unmarshal(raw, dst); err != nil {
				t.Fatalf("CLI %s: %s %v", args, raw, err)
			}
		}
	}
	cfg, err := config.Load(toml)
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		TeamID   string
		Revision int64
		Created  bool
		Members  []team.Member
	}
	input := `{"members":[{"name":"Developer","slot":"developer","profile":"local","role":"developer"},{"name":"Reviewer","slot":"reviewer","profile":"local","role":"reviewer","seat":"reviewer","permission":"deny"}]}`
	count := 2
	if rework {
		input = strings.TrimSuffix(input, "]}") + `,{"name":"ArchitectLead","profile":"local","role":"architect","seat":"lead"}]}`
		count++
	}
	create := []string{"team", "create", "--name", "Reports", "--goal", "Verify totals", "--request-id", "create", "--members-json", "-", "--json"}
	run(input, &created, create...)
	if !created.Created || created.Revision != 1 || len(created.Members) != count {
		t.Fatalf("create %+v", created)
	}
	id := created.TeamID
	run(input, &created, create...)
	if created.Created || created.TeamID != id {
		t.Fatal("create not idempotent")
	}
	st, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	start := func() func() {
		srv := service.New(cfg, st, nil, nil)
		srv.Tick, srv.Poll = 50*time.Millisecond, 50*time.Millisecond
		stopCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- srv.Run(stopCtx) }()
		return func() { cancel(); <-done }
	}
	stop := start()
	defer func() { stop() }()
	send := func(index int, body string) string {
		m := created.Members[index]
		g := team.Grant{MemberID: m.ID}
		if index == 0 {
			g.WriteFiles = []string{"docs/report.md"}
		}
		raw, _ := json.Marshal(store.RunInput{MemberIDs: []string{m.ID}, ExpectedTeamRevision: 1, Grants: []team.Grant{g}})
		var out struct{ Root string }
		run(string(raw), &out, "send", "--request-id", body, "--grant-json", "-", "--json", id, m.ID, body)
		return out.Root
	}
	wait := func(root, want string) team.Job {
		t.Helper()
		for n := 0; n < 600; n++ {
			j, e := st.Job(ctx, root)
			if e != nil {
				t.Fatal(e)
			}
			if j.Status == want {
				return j
			}
			if team.Terminal(j.Status) || j.Status == team.StatusBlocked || n == 599 {
				t.Fatalf("want %s, got %s %s %s", want, j.Status, j.Error, result(j))
			}
			time.Sleep(50 * time.Millisecond)
		}
		panic("unreachable")
	}
	check := func(want string) {
		b, e := os.ReadFile(file)
		if e != nil || string(b) != want {
			t.Fatalf("file=%q, %v", b, e)
		}
	}
	if collaborate {
		devID, reviewID := created.Members[0].ID, created.Members[1].ID
		cancelCurrent := func() error {
			jobs, err := st.Unfinished(ctx)
			if err != nil {
				return err
			}
			for _, j := range jobs {
				if j.TeamID == id && j.MemberID == reviewID {
					return st.CancelTask(ctx, j.Root)
				}
			}
			return fmt.Errorf("review is not active")
		}
		cancelReview.Store(&cancelCurrent)
		goal := "1B-verify"
		if scenario == "verify" {
			goal += "-repeat"
		}
		lead, participantIDs := devID, []string{devID, reviewID}
		if rework {
			goal = "1B-rework"
			lead = created.Members[2].ID
			participantIDs = append(participantIDs, lead)
		}
		input, _ := json.Marshal(store.CollaborationRequest{ExpectedTeamRevision: 1, MemberIDs: participantIDs, Body: goal, CompletionPolicy: "implementation_review"})
		var turn store.RunSummary
		run(string(input), &turn, "task", "collaborate", "--request-id", "cli-run", id)
		if turn.Lead != lead || turn.CompletionPolicy != "implementation_review" {
			t.Fatalf("unexpected run: %+v", turn)
		}
		restarted := false
		approved := 0
		wantApprovals := 1
		if rework {
			wantApprovals = 2
			if len(longDelivery) <= 50<<10 {
				t.Fatal("pagination fixture must exceed 50 KiB")
			}
		}
		for i := 0; i < 700; i++ {
			// After the last write only the review and settlement remain.
			// Avoid reconstructing the full history in a write transaction
			// for every poll while the reviewer is consuming result pages.
			if approved == wantApprovals && i < 699 {
				state, err := st.RunSummary(ctx, turn.ID)
				if err != nil {
					t.Fatal(err)
				}
				if state.Status == team.StatusRunning {
					time.Sleep(60 * time.Millisecond)
					continue
				}
			}
			turns, e := st.Timeline(ctx, turn.Root)
			if e != nil || len(turns) != 1 {
				t.Fatal(turns, e)
			}
			cur := turns[0]
			for _, s := range cur.Steps {
				if s.Task == nil {
					continue
				}
				for _, pending := range s.Task.Waiting {
					j, err := st.Job(ctx, pending.ID)
					if err != nil {
						t.Fatal(err)
					}
					if j.Status != team.StatusWaitingInput || j.Decision != "" {
						continue
					}
					if j.MemberID != devID || !strings.Contains(j.Permission, "str_replace") {
						t.Fatal("unexpected approval", j.Permission)
					}
					if approved == 0 {
						check("total 41")
					} else {
						check("total 42")
					}
					if rework && approved == 1 && !restarted {
						stop()
						restarted = true
						stop = start()
						continue
					}
					if restarted && j.ApprovalVersion < 2 {
						continue
					}
					run("", nil, "task", "approve", "--version", strconv.FormatInt(j.ApprovalVersion, 10), "--option", "allow_once", j.ID)
					approved++
				}
			}
			if fault && (cur.Status == "paused" || cur.Status == team.StatusCancelled) {
				for _, stage := range cur.Steps {
					if stage.Coordinating && (stage.Text != "" || stage.Task != nil) {
						t.Fatal("private coordinator contents leaked in a paused turn")
					}
				}
				if !injected.Load() || approved != 1 || len(cur.Steps) < 2 || cur.Steps[1].Purpose != "review" {
					t.Fatalf("premature stop: %s, approvals %d steps %d", cur.Status, approved, len(cur.Steps))
				}
				review := cur.Steps[1]
				hasVerdict := review.Evidence != nil && review.Evidence.Verdict != nil
				if hasVerdict != (scenario == "before-run-settlement") {
					t.Fatalf("incorrect review at %s: effective=%t", scenario, hasVerdict)
				}
				if scenario == "cancel-review" {
					check("total 42")
				} else {
					check("external revision")
				}
				t.Logf("%s: %s, prior review effective=%t, no delivery", scenario, cur.Status, hasVerdict)
				return
			}
			if cur.Status == team.StatusCompleted {
				if fault {
					t.Fatalf("invalid completion after %s", scenario)
				}
				assertNoPersonalCapture(t, data)
				if rework {
					check("total 43")
					jobs, err := st.Jobs(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					coordinations := 0
					for _, job := range jobs {
						sc, err := st.Scope(ctx, job.ScopeID)
						if err != nil {
							t.Fatal(err)
						}
						if sc.Kind != "coordinate" {
							continue
						}
						coordinations++
						if job.MemberID != lead || sc.Member.ID != lead || sc.Member.Role != "architect" || sc.Binding.Effective.ExecutionKind != "coordinate" || sc.RunID != turn.ID {
							t.Fatalf("lead identity changed in %s", job.ID)
						}
					}
					raw, _ := json.Marshal(cur)
					if !restarted || coordinations != 5 || strings.Contains(string(raw), "dispatch") {
						t.Fatalf("coordination count=%d, restart=%t or private decision leaked", coordinations, restarted)
					}
					t.Log("five private decisions by ArchitectLead across coordinator restart")
					if approved != 2 || len(cur.Steps) != 4 {
						t.Fatalf("approvals %d steps %d", approved, len(cur.Steps))
					}
					a, b, c, d := cur.Steps[0], cur.Steps[1], cur.Steps[2], cur.Steps[3]
					if a.Artifact == "" || a.Artifact != b.Artifact || b.Artifact == c.Artifact || c.Artifact == "" || c.Artifact != d.Artifact || b.Evidence == nil || d.Evidence == nil || b.Evidence.Verdict == nil || d.Evidence.Verdict == nil || b.Evidence.Verdict.Verdict != "changes_requested" || d.Evidence.Verdict.Verdict != "pass" {
						t.Fatal("stale or missing review evidence")
					}
					t.Logf("two confirmed writes, revisions %s -> %s, paged %d bytes", a.Artifact, c.Artifact, len(longDelivery))
					return
				}
				check("total 42")
				if len(cur.Steps) != 2 || approved != 1 {
					t.Fatalf("steps %d approvals %d", len(cur.Steps), approved)
				}
				a, b := cur.Steps[0], cur.Steps[1]
				if a.Artifact == "" || a.Artifact != b.Artifact || a.Evidence == nil || len(a.Evidence.Files) != 1 || b.Evidence == nil || b.Evidence.Verdict == nil || b.Evidence.Verdict.Verdict != "pass" {
					t.Fatalf("missing review evidence: %+v %+v", a, b)
				}
				return
			}
			if cur.Status == "paused" || cur.Status == team.StatusBlocked || i == 699 {
				raw, _ := json.Marshal(cur)
				t.Fatalf("collaboration %s: %.2500s", cur.Status, raw)
			}
			time.Sleep(60 * time.Millisecond)
		}
	}
	dev := send(0, "phase1-develop")
	j := wait(dev, team.StatusWaitingInput)
	check("total 41")
	if !strings.Contains(j.Permission, "str_replace") || !strings.Contains(j.Permission, "docs/report.md") {
		t.Fatal(j.Permission)
	}
	if scenario == "stop-race" {
		if _, err = st.Decide(ctx, j.ID, "allow_once", j.ApprovalVersion-1); err == nil {
			t.Fatal("stale approval accepted")
		}
		start := make(chan struct{})
		approvals := make(chan error, 2)
		cancelled := make(chan error, 1)
		for range 2 {
			go func() { <-start; _, err := st.Decide(ctx, j.ID, "allow_once", j.ApprovalVersion); approvals <- err }()
		}
		go func() { <-start; cancelled <- st.CancelTask(ctx, j.Root) }()
		close(start)
		approved := 0
		for range 2 {
			if e := <-approvals; e == nil {
				approved++
			}
		}
		if e := <-cancelled; e != nil || approved > 1 {
			t.Fatalf("cancel=%v approvals=%d", e, approved)
		}
		for {
			end, err := st.Job(ctx, j.ID)
			if err != nil || end.Status == team.StatusBlocked {
				t.Fatalf("stop: %s %s %v", end.Status, end.Error, err)
			}
			if team.Terminal(end.Status) {
				db := readOnlyDatabase(t, filepath.Join(data, "harness.db"))
				var effects, inputs, waiting int
				if err := db.QueryRow("SELECT (SELECT count(*) FROM harness_tool_receipts WHERE state='completed' AND json_extract(receipt,'$.toolName')='str_replace'), (SELECT count(*) FROM harness_inputs), (SELECT count(*) FROM harness_executions WHERE status='waiting_input')").Scan(&effects, &inputs, &waiting); err != nil {
					t.Fatal(err)
				}
				if effects > approved || inputs != 1 || waiting != 0 {
					t.Fatalf("effects=%d approvals=%d inputs=%d waits=%d", effects, approved, inputs, waiting)
				}
				if effects == 0 {
					check("total 41")
				} else {
					check("total 42")
				}
				if _, err = st.Decide(ctx, j.ID, "allow_once", j.ApprovalVersion); err == nil {
					t.Fatal("late approval accepted")
				}
				t.Logf("stop and two approvals: accepted=%d writes=%d state=%s", approved, effects, end.Status)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	run("", nil, "task", "approve", "--version", strconv.FormatInt(j.ApprovalVersion, 10), "--option", "allow_once", j.ID)
	j = wait(dev, team.StatusCompleted)
	check("total 42")
	if j.ApprovalVersion != 1 {
		t.Fatal("unexpected approval count")
	}
	review := wait(send(1, "phase1-check"), team.StatusCompleted)
	if review.SessionID == j.SessionID || review.ApprovalVersion != 0 || result(review) != "Read back total 42" {
		t.Fatalf("review: %s", result(review))
	}
	check("total 42")
	assertNoPersonalCapture(t, data)
}
