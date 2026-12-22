package store_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func testGrant(profile, target string) (string, error) { return target, nil }

func reply(t *testing.T, st *store.Store, id, answer string) {
	t.Helper()
	run(t, st, id)
	if _, err := st.Finish(t.Context(), id, team.StatusCompleted, answer, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.AdvancePlans(t.Context(), testGrant); err != nil {
		t.Fatal(err)
	}
}

func pendingJob(t *testing.T, st *store.Store) team.Job {
	t.Helper()
	pending, err := st.Unfinished(t.Context())
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending jobs: %d, %v", len(pending), err)
	}
	return pending[0]
}

func planContext(t *testing.T, st *store.Store, id string) team.Context {
	t.Helper()
	var shared team.Context
	if err := st.FillPlanContext(t.Context(), id, &shared); err != nil {
		t.Fatal(err)
	}
	return shared
}

func TestImplementationTextAndFileHandoff(t *testing.T) {
	for _, mode := range []string{"text", "files", "unspecified"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			st, _, _ := open(t)
			tm, err := st.CreateTeam(ctx, "weather", "Weather", "", []store.NewMember{
				{Name: "Lead", Seat: "lead", Slot: "product-manager", Profile: "p"},
				{Name: "Dev", Slot: "developer", Profile: "p"},
				{Name: "Review", Seat: "reviewer", Slot: "reviewer", Profile: "p"},
			}, store.TeamOptions{CompletionPolicy: "implementation_review"})
			if err != nil {
				t.Fatal(err)
			}
			ms, err := st.Members(ctx, tm.ID)
			if err != nil {
				t.Fatal(err)
			}
			dev := ms[1].ID
			grant := &team.Grant{MemberID: dev, WriteDirectories: []string{"."}}
			root, err := st.Collaborate(ctx, tm.ID, "", "query", store.CollaborationRequest{Body: "北京通州天气", Prepared: map[string]store.Prepared{dev: {Work: acp.Resolution{RoleGrant: grant}}}}, testGrant)
			if err != nil {
				t.Fatal(err)
			}
			const review = `{"action":"dispatch","assignments":[{"member":"Review","task":"Verify sources"}]}`
			const textTask = `{"action":"dispatch","assignments":[{"member":"Dev","delivery":"text","task":"Look up the weather"}]}`
			assign := textTask
			if mode == "files" {
				assign = `{"action":"dispatch","assignments":[{"member":"Dev","delivery":"files","task":"Save the forecast"}]}`
			}
			if mode == "unspecified" {
				assign = `{"action":"dispatch","assignments":[{"member":"Dev","task":"Look up the weather"}]}`
			}
			reply(t, st, root, assign)
			first := pendingJob(t, st)
			answer := strings.Repeat("a", team.ResultBytes+1) + " 北京通州 https://weather.example/forecast"
			reply(t, st, first.ID, answer)
			reply(t, st, pendingJob(t, st).ID, review)
			if mode != "text" {
				retry := pendingJob(t, st)
				c := planContext(t, st, retry.ID).Collaboration
				if !c.Coordinating || len(c.Missing) == 0 {
					t.Fatal("missing evidence was not sent back to the lead")
				}
				reply(t, st, retry.ID, textTask)
				if mode == "files" {
					turns, err := st.Timeline(ctx, root)
					if err != nil || len(turns) != 1 || turns[0].Status != "paused" || !strings.Contains(strings.Join(turns[0].Missing, ","), "文件交付不能改为文字交付") {
						t.Fatalf("file downgrade accepted: %+v %v", turns, err)
					}
					return
				}
				first = pendingJob(t, st)
				reply(t, st, first.ID, answer)
				reply(t, st, pendingJob(t, st).ID, review)
			}
			verify := pendingJob(t, st)
			c := planContext(t, st, verify.ID).Collaboration
			if c.Purpose != "review" || c.Artifact == "" || c.Delivery != "text" || len(c.Missing) != 0 || !strings.Contains(strings.Join(c.Evidence, ","), first.ID) {
				t.Fatalf("wrong review target: %+v", c)
			}
			turns, err := st.Timeline(ctx, root)
			if err != nil || len(turns) != 1 {
				t.Fatal(err)
			}
			steps := turns[0].Steps
			a := steps[len(steps)-2]
			if a.Artifact != c.Artifact || a.Evidence.TextDigest != fmt.Sprintf("%x", sha256.Sum256([]byte(answer))) || a.Evidence.Written {
				t.Fatalf("full reply was not bound: %+v", a.Evidence)
			}
			reply(t, st, verify.ID, "looks fine")
			reply(t, st, pendingJob(t, st).ID, `{"action":"complete"}`)
			if got := planContext(t, st, pendingJob(t, st).ID).Collaboration; len(got.Missing) == 0 {
				t.Fatal("accepted an unstructured review")
			}
		})
	}
}

func TestDynamicAssignmentsShareOnlyActualRepliesAndKeepOneThread(t *testing.T) {
	ctx := context.Background()
	st, tm, m := open(t)
	request := store.CollaborationRequest{Body: "@A check, then @B summarize", MemberIDs: []string{m[0].ID, m[1].ID}}
	root, err := st.Collaborate(ctx, tm.ID, "", "request", request, testGrant)
	if err != nil {
		t.Fatal(err)
	}
	again, err := st.Collaborate(ctx, tm.ID, "", "request", request, testGrant)
	if err != nil || again != root {
		t.Fatalf("replay: %s %v", again, err)
	}
	timeline, err := st.Timeline(ctx, root)
	if err != nil || len(timeline) != 1 || !timeline[0].Planning || timeline[0].PlanningSince == "" || len(timeline[0].Steps) != 0 {
		t.Fatalf("planning %#v %v", timeline, err)
	}
	shared := planContext(t, st, root)
	if shared.Collaboration == nil || !shared.Collaboration.Coordinating || shared.Collaboration.Goal != request.Body {
		t.Fatal("lost full goal")
	}
	reply(t, st, root, `{"action":"dispatch","assignments":[{"member":"A","task":"check"}]}`)
	first := pendingJob(t, st)
	if first.MemberID != m[0].ID || first.Text != "check" {
		t.Fatal("first assignment")
	}
	answer := strings.Repeat("a", team.ResultBytes+1) + " final data"
	reply(t, st, first.ID, answer)
	coord := pendingJob(t, st)
	shared = planContext(t, st, coord.ID)
	if !shared.Collaboration.Coordinating || len(shared.Previous) != 1 || shared.Previous[0].Answer != answer {
		t.Fatal("coordination lacks full result")
	}
	reply(t, st, coord.ID, `{"action":"dispatch","assignments":[{"member":"B","task":"summarize"}]}`)
	next := pendingJob(t, st)
	history := planContext(t, st, next.ID).Previous
	if next.MemberID != m[1].ID || len(history) != 1 || history[0].Answer != answer {
		t.Fatal("handoff did not use actual output")
	}
	if count, err := st.Purge(ctx, time.Now().Add(time.Hour)); err != nil || count != 0 {
		t.Fatalf("active purge %d %v", count, err)
	}
	reply(t, st, next.ID, "report")
	reply(t, st, pendingJob(t, st).ID, `{"action":"complete"}`)
	one := store.CollaborationRequest{Body: "explain", MemberIDs: []string{m[1].ID}}
	if got, err := st.Collaborate(ctx, tm.ID, root, "question", one, testGrant); err != nil || got != root {
		t.Fatalf("follow-up %s %v", got, err)
	}
	timeline, err = st.Timeline(ctx, root)
	if err != nil || len(timeline) != 2 || len(timeline[0].Steps) != 2 {
		t.Fatalf("timeline %v %v", timeline, err)
	}
	for _, step := range timeline[0].Steps {
		if step.Task == nil || step.Task.Policy.Acceptance != "" || step.Task.Policy.Evidence != "" || step.Task.Policy.ArtifactSHA256 != "" {
			t.Fatal("chat replies must not carry per-task verification fields")
		}
	}
	follow := timeline[1].Steps[0].Task.Root
	history = planContext(t, st, follow).Previous
	if len(history) != 2 || history[1].Answer != "report" || !history[1].Earlier {
		t.Fatal("follow-up context")
	}
	change := store.ThreadChange{TeamID: tm.ID, Thread: root, Op: "delete"}
	if st.ChangeThread(ctx, change, testGrant) == nil {
		t.Fatal("allowed live thread deletion")
	}
	reply(t, st, follow, "details")
	change.Op, change.Title = "rename", "New name"
	if err = st.ChangeThread(ctx, change, testGrant); err != nil {
		t.Fatal(err)
	}
	rows, err := st.Threads(ctx)
	if err != nil || len(rows) != 1 || rows[0].Title != "New name" || rows[0].MemberID != m[1].ID {
		t.Fatalf("threads %+v %v", rows, err)
	}
	if j, _ := st.Job(ctx, first.ID); j.Text != "check" {
		t.Fatal("rename changed original prompt")
	}
	change.Op = "delete"
	if err = st.ChangeThread(ctx, change, testGrant); err != nil {
		t.Fatal(err)
	}
	if jobs, err := st.Jobs(ctx, tm.ID); err != nil || len(jobs) != 0 {
		t.Fatalf("remaining jobs %d %v", len(jobs), err)
	}
	if _, err = st.Collaborate(ctx, tm.ID, "", "request", request, testGrant); err == nil {
		t.Fatal("deleted plan was replayed")
	}
}

func TestSmartRetrySkipCancelAndIndependentAssignments(t *testing.T) {
	ctx := t.Context()
	st, tm, m := open(t)
	req := store.CollaborationRequest{Body: "review both results", MemberIDs: []string{m[0].ID, m[1].ID}}
	root, err := st.Collaborate(ctx, tm.ID, "", "r1", req, testGrant)
	if err != nil {
		t.Fatal(err)
	}
	reply(t, st, root, `{"action":"dispatch","assignments":[{"member":"A","task":"first"},{"member":"B","task":"second"}]}`)
	jobs, err := st.Unfinished(ctx)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("planned jobs %d %v", len(jobs), err)
	}
	reply(t, st, jobs[0].ID, "first answer")
	if len(planContext(t, st, jobs[1].ID).Previous) != 0 {
		t.Fatal("a sibling leaked into the same batch")
	}
	fail := func(id string) store.Turn {
		t.Helper()
		run(t, st, id)
		if _, err := st.Finish(ctx, id, team.StatusFailed, "", "failure"); err != nil {
			t.Fatal(err)
		}
		if err := st.AdvancePlans(ctx, testGrant); err != nil {
			t.Fatal(err)
		}
		turns, err := st.Timeline(ctx, root)
		if err != nil || len(turns) != 1 || turns[0].Status != "paused" || len(turns[0].Steps) != 2 {
			t.Fatalf("bad pause %+v %v", turns, err)
		}
		return turns[0]
	}
	turn := fail(jobs[1].ID)
	op := store.ThreadChange{Op: "retry", TeamID: tm.ID, Thread: root, RunID: turn.ID, Index: turn.Steps[1].Index, Attempt: 1}
	if err = st.ChangeThread(ctx, op, testGrant); err != nil {
		t.Fatal(err)
	}
	retried := pendingJob(t, st)
	if retried.ID == jobs[1].ID || retried.MemberID != jobs[1].MemberID {
		t.Fatal("wrong retry")
	}
	turn = fail(retried.ID)
	if st.ChangeThread(ctx, op, testGrant) == nil {
		t.Fatal("stale retry accepted")
	}
	op.Op, op.Attempt = "skip", turn.Steps[1].Attempt
	if err = st.ChangeThread(ctx, op, testGrant); err != nil {
		t.Fatal(err)
	}
	coord := pendingJob(t, st)
	prev := planContext(t, st, coord.ID).Previous
	if len(prev) != 2 || prev[1].Status != "skipped" || prev[1].Answer != "" {
		t.Fatalf("skip: %+v", prev)
	}
	op.Op = "stop"
	if err = st.ChangeThread(ctx, op, testGrant); err != nil {
		t.Fatal(err)
	}
	if jobs, err = st.Unfinished(ctx); err != nil || len(jobs) != 0 {
		t.Fatalf("uncancelled %v %v", jobs, err)
	}
	if n, err := st.Purge(ctx, time.Now().Add(time.Hour)); err != nil || n != 5 {
		t.Fatalf("purge %d %v", n, err)
	}
}

func TestCollaborationRejectsToolOverrides(t *testing.T) {
	for _, key := range []string{"approvalLimit", "grants", "prepared", "roleGrant", "extraTools", "readWorkspace", "inheritRole"} {
		var req store.CollaborationRequest
		if team.DecodeRequest(strings.NewReader(fmt.Sprintf(`{"body":"x","%s":null}`, key)), &req) == nil {
			t.Errorf("accepted %s", key)
		}
	}
}
func TestNodeCeilingAndWorkspaceRevision(t *testing.T) {
	ctx := t.Context()
	st, tm, ms := open(t)
	m := ms[0]
	req := store.CollaborationRequest{
		Body: "test", MemberIDs: []string{m.ID},
		Prepared:         map[string]store.Prepared{m.ID: {Key: "node-b", Ceiling: "ask", Work: acp.Resolution{RoleGrant: &team.Grant{MemberID: m.ID, WriteFiles: []string{"result.md"}}}}},
		ExpectedProfiles: map[string]string{m.Profile: "node-a"},
	}
	submit := func() error {
		_, err := st.Collaborate(ctx, tm.ID, "", "test", req, testGrant)
		return err
	}
	if err := submit(); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("accepted a different workspace: %v", err)
	}
	req.ExpectedProfiles[m.Profile] = "node-b"
	if err := submit(); err != nil {
		t.Fatal(err)
	}
	sc, err := st.ObserveCeiling(ctx, pendingJob(t, st).ScopeID, "allow_always")
	if err != nil || sc.Ceiling != "ask" || !sc.Grant.ContainsPath("result.md") || sc.Grant.ContainsPath("other.md") {
		t.Fatalf("incorrect turn ceiling or grant: %+v %v", sc, err)
	}
	req.ExpectedProfiles[m.Profile] = "node-c"
	if err := submit(); err == nil {
		t.Fatal("replayed a different workspace")
	}
}

func TestReplyCannotEscalateOrChangeIdentity(t *testing.T) {
	ctx := t.Context()
	st, tm, m := open(t)
	req := store.CollaborationRequest{Body: "Clarify", MemberIDs: []string{m[0].ID, m[1].ID}, Prepared: map[string]store.Prepared{m[0].ID: {Work: acp.Resolution{RoleGrant: &team.Grant{MemberID: m[0].ID, WebTools: []string{"web_search"}}}}}}
	root, err := st.Collaborate(ctx, tm.ID, "", "q", req, testGrant)
	if err != nil {
		t.Fatal(err)
	}
	reply(t, st, pendingJob(t, st).ID, `{"action":"ask","message":"Which city?"}`)
	turns, err := st.Timeline(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	answer := store.CollaborationRequest{Body: "Hangzhou", ReplyTo: turns[0].ID}
	scope, err := st.ReplyInput(ctx, tm.ID, root, answer)
	if err != nil || len(scope.Grants) != 2 || len(scope.Grants[0].WebTools) != 1 {
		t.Fatalf("missing scope %+v %v", scope, err)
	}
	if _, err = st.Restrict(ctx, turns[0].ID, 1, team.Grant{MemberID: m[0].ID}); err != nil {
		t.Fatal(err)
	}
	scope, err = st.ReplyInput(ctx, tm.ID, root, answer)
	if err != nil || len(scope.Grants) != 2 || len(scope.Grants[0].WebTools) != 0 {
		t.Fatal("reply restored revoked grant", err)
	}
	if _, err = st.RemoveMember(ctx, tm.ID, m[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.AddMember(ctx, tm.ID, store.NewMember{Name: m[0].Name, Profile: m[0].Profile}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.Collaborate(ctx, tm.ID, root, "stale", answer, testGrant); err == nil {
		t.Fatal("replacement answered an earlier question")
	}
	if turns, err = st.Timeline(ctx, root); err != nil || len(turns) != 1 {
		t.Fatal("invalid reply created a turn")
	}
}

func TestCoordinatorValidatesRosterAndRequestsClarification(t *testing.T) {
	ctx := t.Context()
	st, tm, m := open(t)
	req := store.CollaborationRequest{Body: "ask for missing information", MemberIDs: []string{m[0].ID, m[1].ID}}
	root, err := st.Collaborate(ctx, tm.ID, "", "r1", req, testGrant)
	if err != nil {
		t.Fatal(err)
	}
	reply(t, st, root, `{"action":"dispatch","assignments":[{"member":"C","task":"uninvited"}]}`)
	turns, err := st.Timeline(ctx, root)
	if err != nil || len(turns) != 1 || turns[0].Status != "paused" || !turns[0].Steps[0].Coordinating {
		t.Fatalf("unapproved member dispatched: %+v", turns)
	}
	op := store.ThreadChange{Op: "retry", TeamID: tm.ID, Thread: root, RunID: turns[0].ID, Index: 0, Attempt: 1}
	if err = st.ChangeThread(ctx, op, testGrant); err != nil {
		t.Fatal(err)
	}
	reply(t, st, pendingJob(t, st).ID, `{"action":"ask","message":"Which file?"}`)
	turns, err = st.Timeline(ctx, root)
	if err != nil || turns[0].Status != "needs_reply" || turns[0].Note != "Which file?" || len(turns[0].Steps) != 0 {
		t.Fatal("clarification unavailable")
	}
	if ids := turns[0].MemberIDs; len(ids) != 2 || ids[0] != m[0].ID || ids[1] != m[1].ID {
		t.Fatalf("missing participants on a turn without public steps: %v", ids)
	}
	answer := store.CollaborationRequest{Body: "report.md", ReplyTo: turns[0].ID}
	if _, err = st.Collaborate(ctx, tm.ID, root, "r2", answer, testGrant); err != nil {
		t.Fatal(err)
	}
	if _, err = st.Collaborate(ctx, tm.ID, root, "r2", answer, testGrant); err != nil {
		t.Fatalf("idempotent reply: %v", err)
	}
	info := planContext(t, st, pendingJob(t, st).ID).Collaboration
	if info.PreviousNote != "Which file?" || len(info.Members) != 2 {
		t.Fatal("lost original participants or question")
	}
	reply(t, st, pendingJob(t, st).ID, `{"action":"ask","message":"Which folder?"}`)
	if _, err = st.Collaborate(ctx, tm.ID, root, "r3", answer, testGrant); err == nil {
		t.Fatal("answered a newer question with a stale card")
	}
}

// A team can be created with just a name, gain members later, and lose its
// last member again. Work needs at least one member.
func TestTeamStartsEmptyAndMembersComeLater(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "team.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	tm, err := st.CreateTeam(ctx, "empty", "Docs", "", nil)
	if err != nil || tm.Goal != "" {
		t.Fatalf("create empty team = %+v, %v", tm, err)
	}
	again, err := st.CreateTeam(ctx, "empty", "Docs", "", nil)
	if err != nil || again.ID != tm.ID {
		t.Fatalf("idempotent create = %+v, %v", again, err)
	}
	request := store.CollaborationRequest{Body: "write the docs"}
	if _, err := st.Collaborate(ctx, tm.ID, "", "no-members", request, testGrant); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("work for a team without members = %v", err)
	}

	if _, _, err := st.AddMember(ctx, tm.ID, store.NewMember{Name: "A", Profile: "p"}); err != nil {
		t.Fatal(err)
	}
	if replay, err := st.CreateTeam(ctx, "empty", "Docs", "", nil); err != nil || replay.ID != tm.ID {
		t.Fatalf("retry after adding a member: %+v, %v", replay, err)
	}
	if _, err := st.RemoveMember(ctx, tm.ID, "A"); err != nil {
		t.Fatalf("removing the last idle member = %v", err)
	}
	if members, err := st.Members(ctx, tm.ID); err != nil || len(members) != 0 {
		t.Fatalf("members after removing the last = %+v, %v", members, err)
	}
	if _, _, err := st.AddMember(ctx, tm.ID, store.NewMember{Name: "A", Profile: "p"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Collaborate(ctx, tm.ID, "", "one-member", request, testGrant); err != nil {
		t.Fatalf("work for a one-member team = %v", err)
	}

	goal := "ship the new docs site"
	if got, err := st.UpdateTeam(ctx, tm.ID, nil, &goal); err != nil || got.Goal != goal {
		t.Fatalf("set goal = %+v, %v", got, err)
	}
	cleared := ""
	if got, err := st.UpdateTeam(ctx, tm.ID, nil, &cleared); err != nil || got.Goal != "" {
		t.Fatalf("clear goal = %+v, %v", got, err)
	}

	var nine []store.NewMember
	for i := range 9 {
		nine = append(nine, store.NewMember{Name: fmt.Sprintf("M%d", i), Profile: "p"})
	}
	if _, err := st.CreateTeam(ctx, "too-many", "Big", "", nine); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("nine members = %v", err)
	}
}

func TestHistoryAfterReplacingLastMember(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "history.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tm, err := st.CreateTeam(ctx, "team", "Docs", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := st.AddMember(ctx, tm.ID, store.NewMember{Name: "A", Profile: "p"})
	if err != nil {
		t.Fatal(err)
	}
	req := store.CollaborationRequest{Body: "draft"}
	root, err := st.Collaborate(ctx, tm.ID, "", "first", req, testGrant)
	if err != nil {
		t.Fatal(err)
	}
	reply(t, st, pendingJob(t, st).ID, "first result")
	if _, err = st.RemoveMember(ctx, tm.ID, old.ID); err != nil {
		t.Fatal(err)
	}
	next, _, err := st.AddMember(ctx, tm.ID, store.NewMember{Name: "B", Profile: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Collaborate(ctx, tm.ID, root, "implicit", req, testGrant); !errors.Is(err, team.ErrInvalid) {
		t.Fatal("implicitly switched participants", err)
	}
	req.MemberIDs = []string{next.ID}
	if _, err = st.Collaborate(ctx, tm.ID, root, "explicit", req, testGrant); err != nil {
		t.Fatal(err)
	}
	reply(t, st, pendingJob(t, st).ID, "second result")
	turns, err := st.Timeline(ctx, root)
	if err != nil || len(turns) != 2 || len(turns[0].MemberIDs) != 1 || turns[0].MemberIDs[0] != old.ID || len(turns[1].MemberIDs) != 1 || turns[1].MemberIDs[0] != next.ID || turns[1].Status != team.StatusCompleted {
		t.Fatalf("wrong participant history: %+v, %v", turns, err)
	}
}
