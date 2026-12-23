package service_test

import (
	"bufio"
	"context"
	"encoding/json"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/testfixture"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/fakeacp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

type harness struct {
	t      *testing.T
	daemon *fakeacp.Daemon
	store  *store.Store
	cfg    *config.Config
	ws     string
	team   team.Team
	a, b   team.Member
	tune   func(*service.Service) // adjusts timings after the test defaults
	cancel context.CancelFunc
	done   chan struct{}
}

func newHarness(t *testing.T, permission string) *harness {
	t.Helper()
	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Database: filepath.Join(dir, "team.sqlite3"), MaxActive: 4, MCPCommand: "/opt/agent-team/agent-team", Profiles: map[string]config.Profile{}}
	for _, name := range []string{"alpha", "beta"} {
		cfg.Profiles[name] = config.Profile{Name: name, Workspace: ws, Permission: permission}
	}
	st, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tm, err := st.CreateTeam(context.Background(), "key", "Research", "Answer questions with checked facts", []store.NewMember{{Name: "A", Profile: "alpha"}, {Name: "B", Profile: "beta"}})
	if err != nil {
		t.Fatal(err)
	}
	members, _ := st.Members(context.Background(), tm.ID)
	h := &harness{t: t, daemon: fakeacp.New(), store: st, cfg: cfg, ws: ws, team: tm, a: members[0], b: members[1]}
	t.Cleanup(h.stop)
	return h
}

// start runs a scheduler against the fake daemon; each call is a fresh
// coordinator process with new connections.
func (h *harness) start() {
	h.t.Helper()
	dial := func(ctx context.Context, p config.Profile) (*acp.Client, error) {
		r, w := h.daemon.Connect()
		return acp.Connect(ctx, r, w)
	}
	h.startWith(dial)
}

func (h *harness) startWith(dial service.Dialer) {
	h.t.Helper()
	s := service.New(h.cfg, h.store, dial, nil)
	s.Tick, s.Poll, s.ExecPoll, s.RetryBackoff = 5*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond, 20*time.Millisecond
	s.ExpireEvery = 5 * time.Millisecond
	if h.tune != nil {
		h.tune(s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel, h.done = cancel, make(chan struct{})
	go func(done chan struct{}) {
		_ = s.Run(ctx)
		close(done)
	}(h.done)
}

func (h *harness) stop() {
	if h.cancel != nil {
		h.cancel()
		<-h.done
		h.cancel = nil
	}
}

// send submits a read-only review task, keyed by its text.
func (h *harness) send(member, text string) team.Job {
	h.t.Helper()
	return h.sendWith(member, text, store.RunInput{})
}
func (h *harness) sendWith(member, text string, in store.RunInput) team.Job {
	h.t.Helper()
	j, _, err := h.store.Enqueue(context.Background(), store.EnqueueRequest{Input: in, TeamID: h.team.ID, Member: member, Text: text, RequestKey: text, Access: "review"})
	if err != nil {
		h.t.Fatal(err)
	}
	return j
}

// sendEdit submits a task that may write one workspace file.
func (h *harness) sendEdit(member, text, target string) team.Job {
	h.t.Helper()
	key, err := team.ArtifactKey(h.ws, target)
	if err != nil {
		h.t.Fatal(err)
	}
	j, _, err := h.store.Enqueue(context.Background(), store.EnqueueRequest{TeamID: h.team.ID, Member: member, Text: text, RequestKey: text, Access: "edit", Target: target, WriteKey: key})
	if err != nil {
		h.t.Fatal(err)
	}
	return j
}

func (h *harness) waitJob(id string, ok func(team.Job) bool) team.Job {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		j, err := h.store.Job(context.Background(), id)
		if err != nil {
			h.t.Fatal(err)
		}
		if ok(j) {
			return j
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("job %s stuck in %s (error %q)", id, j.Status, j.Error)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func status(s string) func(team.Job) bool { return func(j team.Job) bool { return j.Status == s } }

func result(j team.Job) string {
	if j.Result == nil {
		return ""
	}
	return *j.Result
}

func isMember(prompt, name string) bool { return strings.Contains(prompt, `"your_name": "`+name+`"`) }

// A user's request runs in a new team-controlled session with team tools
// bound to that member and task, and the member's last message becomes the
// result.
func TestUserRequestReturnsTheMembersFinalMessage(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string { r.Say("Let me look."); r.Say("Paris is the capital."); return "end_turn" }
	}
	h.start()
	j := h.waitJob(h.send("A", "What is the capital of France?").ID, status(team.StatusCompleted))
	if result(j) != "Paris is the capital." {
		t.Fatalf("result = %q", result(j))
	}
	args := strings.Join(h.daemon.SessionMCP(j.SessionID), " ")
	if !strings.Contains(args, "--team "+h.team.ID) || !strings.Contains(args, "--member "+h.a.ID) || !strings.Contains(args, "--scope "+j.ID) || !strings.HasPrefix(args, h.cfg.MCPCommand+" mcp --db ") {
		t.Fatalf("member session tools are not bound to member A's task: %s", args)
	}
	if mode := h.daemon.Approval(j.SessionID); mode != "team_controlled" {
		t.Fatalf("session approval mode = %q", mode)
	}
	jobs, _ := h.store.Jobs(context.Background(), h.team.ID)
	if len(jobs) != 1 {
		t.Fatalf("a user request must not create a receipt: %d jobs", len(jobs))
	}
	// The idle session is detached so the desktop can open it.
	deadline := time.Now().Add(5 * time.Second)
	for h.daemon.Closes() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.daemon.Closes() == 0 {
		t.Fatal("finished member session stayed attached")
	}
}

// A member's send_member request runs on the peer and its result comes back
// to the requester as a receipt in a later turn of the same chain.
func TestPeerHandoffReturnsAReceiptToTheRequester(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	var receiptPrompt atomic.Value
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		switch {
		case isMember(prompt, "A") && strings.Contains(prompt, "Team result receipt"):
			receiptPrompt.Store(prompt)
			return func(r *fakeacp.Run) string { r.Say("Final: Paris, checked by B."); return "end_turn" }
		case isMember(prompt, "A"):
			return func(r *fakeacp.Run) string {
				out, isErr, err := r.Tool("send_member", map[string]any{"member": "B", "text": "Check: is Paris the capital?", "request_id": "check-1"})
				if err != nil || isErr {
					r.Say("tool failed: " + out)
					return "end_turn"
				}
				r.Say("Asked B to check.")
				return "end_turn"
			}
		default:
			return func(r *fakeacp.Run) string { r.Say("Confirmed: Paris."); return "end_turn" }
		}
	}
	h.start()
	first := h.sendWith("A", "Capital of France?", testfixture.Peer(h.team.ID))
	h.waitJob(first.ID, status(team.StatusCompleted))
	var peer, receipt team.Job
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		jobs, _ := h.store.Jobs(context.Background(), h.team.ID)
		if len(jobs) == 3 && jobs[2].Status == team.StatusCompleted {
			peer, receipt = jobs[1], jobs[2]
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if receipt.ID == "" {
		t.Fatal("the receipt never completed")
	}
	if peer.SourceMemberID != h.a.ID || peer.MemberID != h.b.ID || peer.ParentID != first.ID || peer.Root != first.Root || result(peer) != "Confirmed: Paris." {
		t.Fatalf("peer request = %+v", peer)
	}
	if receipt.Kind != team.KindReceipt || receipt.MemberID != h.a.ID || receipt.ParentID != peer.ID || result(receipt) != "Final: Paris, checked by B." {
		t.Fatalf("receipt = %+v", receipt)
	}
	// The peer works in a conversation of its own; the receipt returns to
	// the requester's.
	first, _ = h.store.Job(context.Background(), first.ID)
	if peer.SessionID == "" || peer.SessionID == first.SessionID || receipt.SessionID != first.SessionID {
		t.Fatalf("sessions: request %q, peer %q, receipt %q", first.SessionID, peer.SessionID, receipt.SessionID)
	}
	if p, _ := receiptPrompt.Load().(string); !strings.Contains(p, "Confirmed: Paris.") {
		t.Fatalf("the requester never saw the peer's result: %q", p)
	}
}

func TestNestedHandoffReturnsTheReviewedAnswerToTheRoot(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	ctx := context.Background()
	if _, _, err := h.store.AddMember(ctx, h.team.ID, store.NewMember{Name: "C", Profile: "beta"}); err != nil {
		t.Fatal(err)
	}
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			switch {
			case strings.HasPrefix(prompt, "Team result receipt."):
				var data struct {
					Receipt struct{ Result string }
				}
				_, payload, _ := strings.Cut(prompt, "\n")
				if err := json.Unmarshal([]byte(payload), &data); err != nil {
					t.Errorf("decode receipt: %v", err)
				}
				r.Say("Reviewed: " + data.Receipt.Result)
			case isMember(prompt, "C"):
				r.Say("Verified 42.")
			default:
				target := "B"
				if isMember(prompt, "B") {
					target = "C"
				}
				out, isErr, err := r.Tool("send_member", map[string]any{"member": target, "text": "Verify the number", "request_id": "ask-" + target})
				if err != nil || isErr {
					t.Errorf("send to %s: %s, %v", target, out, err)
				}
				r.Say("Asked " + target + " to check.")
			}
			return "end_turn"
		}
	}
	h.start()
	root := h.sendWith("A", "Get a reviewed number", testfixture.Chain(h.team.ID))
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		task, err := h.store.Task(ctx, root.ID)
		if err != nil {
			t.Fatal(err)
		}
		if task.Answer != nil {
			if task.Status != team.StatusCompleted || task.Jobs != 5 || result(*task.Answer) != "Reviewed: Reviewed: Verified 42." {
				t.Fatalf("task=%s jobs=%d answer=%q", task.Status, task.Jobs, result(*task.Answer))
			}
			return
		}
	}
	t.Fatal("the nested handoff did not finish")
}

// Stopping the coordinator interrupts a member run; the next coordinator
// resumes it from its checkpoint instead of submitting the request again.
func TestRestartResumesAnInterruptedRunWithoutResubmitting(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string { r.Say("Working..."); <-r.Cancelled(); return "interrupted" }
	}
	h.daemon.Resume = func(r *fakeacp.Run) string { r.Say("Done after resume."); return "end_turn" }
	h.start()
	j := h.waitJob(h.send("A", "Long task").ID, status(team.StatusRunning))
	h.stop()
	h.start()
	j = h.waitJob(j.ID, status(team.StatusCompleted))
	if result(j) != "Done after resume." {
		t.Fatalf("result = %q", result(j))
	}
	if n := h.daemon.Submissions(); n != 1 {
		t.Fatalf("the request was submitted %d times", n)
	}
}

// lockedBuffer collects service logs written from several goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The first stop lets a started member run finish rather than interrupting
// it, and starts no queued job. Regression: serve used to close the member
// connection at once, and the real daemon fails a run interrupted during a
// model call ("missing checkpoint manifest") instead of resuming it.
func TestStopLetsStartedRunsFinish(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.cfg.MaxActive = 1 // the next task stays queued until the stop
	release := make(chan struct{})
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			select {
			case <-release:
			case <-r.Cancelled():
				return "interrupted"
			}
			r.Say("Finished.")
			return "end_turn"
		}
	}
	dial := func(ctx context.Context, p config.Profile) (*acp.Client, error) {
		r, w := h.daemon.Connect()
		return acp.Connect(ctx, r, w)
	}
	logs := &lockedBuffer{}
	s := service.New(h.cfg, h.store, dial, slog.New(slog.NewTextHandler(logs, nil)))
	s.Tick, s.Poll, s.ExecPoll = 5*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond
	stop, stopNow := context.WithCancel(context.Background())
	halt, haltNow := context.WithCancel(context.Background())
	defer haltNow()
	done := make(chan struct{})
	go func() { _ = s.Serve(stop, halt); close(done) }()

	started := h.waitJob(h.send("A", "Long task").ID, status(team.StatusRunning))
	queued := h.send("A", "Next task")
	stopNow()
	for !strings.Contains(logs.String(), "waiting for started jobs") {
		time.Sleep(time.Millisecond)
	}
	close(release)
	<-done
	if j, _ := h.store.Job(context.Background(), started.ID); j.Status != team.StatusCompleted || result(j) != "Finished." {
		t.Fatalf("started job = %s %q", j.Status, result(j))
	}
	if j, _ := h.store.Job(context.Background(), queued.ID); j.Status != team.StatusQueued {
		t.Fatalf("queued job = %s", j.Status)
	}
}

// Stopping serve does not wait for a run that waits for the user's
// approval: the run stops at its tool boundary, and the next start resumes
// it from the checkpoint and asks again, without submitting it twice.
func TestStopLeavesApprovalsForTheNextStart(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			if r.Permission("write_file", "out.txt") == "cancelled" {
				return "interrupted"
			}
			return "end_turn"
		}
	}
	h.daemon.Resume = func(r *fakeacp.Run) string {
		r.Say("written " + r.Permission("write_file", "out.txt"))
		return "end_turn"
	}
	dial := func(ctx context.Context, p config.Profile) (*acp.Client, error) {
		r, w := h.daemon.Connect()
		return acp.Connect(ctx, r, w)
	}
	s := service.New(h.cfg, h.store, dial, nil)
	s.Tick, s.Poll, s.ExecPoll = 5*time.Millisecond, time.Hour, 10*time.Millisecond
	stop, stopNow := context.WithCancel(context.Background())
	halt, haltNow := context.WithCancel(context.Background())
	defer haltNow()
	done := make(chan struct{})
	go func() { _ = s.Serve(stop, halt); close(done) }()
	j := h.waitJob(h.sendEdit("A", "Write the file", "out.txt").ID, status(team.StatusWaitingInput))
	stopNow()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serve waited for the user's approval")
	}
	h.start()
	j = h.waitJob(j.ID, func(j team.Job) bool { return j.Status == team.StatusWaitingInput && j.ApprovalVersion == 2 })
	if _, err := h.store.Decide(context.Background(), j.ID, "allow", j.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	if j = h.waitJob(j.ID, status(team.StatusCompleted)); result(j) != "written allow" {
		t.Fatalf("result = %q", result(j))
	}
	if n := h.daemon.Submissions(); n != 1 {
		t.Fatalf("the request was submitted %d times", n)
	}
}

// A prompt whose admission was never recorded is resubmitted with the same
// idempotency key; the daemon returns the original run, which is not repeated.
func TestUnconfirmedSubmissionIsReconciledNotRepeated(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string { r.Say("Answer from the only run."); return "end_turn" }
	}
	ctx := context.Background()
	j := h.send("A", "Question")
	// A previous coordinator froze the input and submitted it, then crashed
	// before it could record the admitted message.
	client, j := h.freezeUnconfirmed(j)
	if _, err := client.Prompt(ctx, j.SessionID, j.Input, j.ID); err != nil {
		t.Fatal(err)
	}
	for runs := h.daemon.Runs(); len(runs) != 1 || runs[0].Status != "completed"; runs = h.daemon.Runs() {
		time.Sleep(5 * time.Millisecond)
	}
	client.Close()

	h.start()
	j = h.waitJob(j.ID, status(team.StatusCompleted))
	if result(j) != "Answer from the only run." {
		t.Fatalf("result = %q", result(j))
	}
	if n := h.daemon.Submissions(); n != 1 {
		t.Fatalf("the request ran %d times", n)
	}
}

func (h *harness) freezeUnconfirmed(j team.Job) (*acp.Client, team.Job) {
	h.t.Helper()
	ctx := context.Background()
	r, w := h.daemon.Connect()
	client, err := acp.Connect(ctx, r, w)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(client.Close)
	j = testfixture.Freeze(h.t, ctx, client, h.cfg, h.store, j, "frozen input")
	return client, j
}

func TestCancelReconcilesUnconfirmedAdmission(t *testing.T) {
	for _, state := range []string{"never_admitted", "completed", "failed", "waiting_input"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			h := newHarness(t, config.PermissionAsk)
			started := make(chan struct{})
			h.daemon.Behave = func(string) fakeacp.Script {
				return func(r *fakeacp.Run) string {
					r.ToolCall("read_test_value")
					close(started)
					if state == "waiting_input" {
						<-r.Cancelled()
						return "interrupted"
					}
					r.Say("Recorded answer.")
					if state == "failed" {
						return "error"
					}
					return "end_turn"
				}
			}
			client, j := h.freezeUnconfirmed(h.send("A", "Read the test value"))
			wantStatus, wantCount := team.StatusCancelled, 0
			if state != "never_admitted" {
				wantCount = 1
				if _, err := client.Prompt(ctx, j.SessionID, j.Input, j.ID); err != nil {
					t.Fatal(err)
				}
				<-started
				if state != "waiting_input" {
					wantStatus = state
					deadline := time.Now().Add(5 * time.Second)
					for h.daemon.Runs()[0].Status != state {
						if time.Now().After(deadline) {
							t.Fatal("fixture did not finish")
						}
						time.Sleep(time.Millisecond)
					}
				}
			}
			client.Close()
			if _, err := h.store.Cancel(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
			h.start()
			j = h.waitJob(j.ID, func(j team.Job) bool { return team.Terminal(j.Status) })
			if j.Status != wantStatus || h.daemon.Submissions() != wantCount || j.ToolsUsed != (wantCount == 1) {
				t.Fatalf("status=%s tools_used=%v submissions=%d", j.Status, j.ToolsUsed, h.daemon.Submissions())
			}
			if wantCount == 1 && (h.daemon.Runs()[0].Status != j.Status || j.RunID != h.daemon.Runs()[0].ID) {
				t.Fatalf("coordinator %s/%s, daemon %+v", j.RunID, j.Status, h.daemon.Runs())
			}
			if state == "completed" && result(j) != "Recorded answer." {
				t.Fatalf("lost answer %q", result(j))
			}
		})
	}
}

func TestCancelWithoutLookupKeepsIntentAcrossRestart(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	client, j := h.freezeUnconfirmed(h.send("A", "Never submitted"))
	client.Close()
	h.daemon.NoExtensions = true
	if _, err := h.store.Cancel(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.waitJob(j.ID, status(team.StatusBlocked))
	h.stop()
	h.daemon.NoExtensions = false
	h.start()
	h.waitJob(j.ID, status(team.StatusCancelled))
	if n := h.daemon.Submissions(); n != 0 {
		t.Fatalf("cancellation submitted %d prompts", n)
	}
}

func TestIdleAndResumeWaitForDurableCompletion(t *testing.T) {
	for _, mode := range []string{"wait_meta", "wait_without_meta"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, config.PermissionAsk)
			var resumed atomic.Int32
			h.daemon.Behave = func(string) fakeacp.Script { return func(*fakeacp.Run) string { return mode } }
			h.daemon.Resume = func(r *fakeacp.Run) string {
				if resumed.Add(1) == 1 {
					return mode
				}
				r.Say("decision " + r.Permission("write_file", "report.md"))
				return "end_turn"
			}
			h.start()
			j := h.waitJob(h.sendEdit("A", "confirm after two end_turn responses", "report.md").ID, func(j team.Job) bool {
				return team.Terminal(j.Status) || j.Status == team.StatusWaitingInput && j.Permission != ""
			})
			if j.Status != team.StatusWaitingInput || resumed.Load() != 2 || h.daemon.Submissions() != 1 {
				t.Fatalf("false completion: status=%s resumes=%d submissions=%d", j.Status, resumed.Load(), h.daemon.Submissions())
			}
			if _, err := h.store.Decide(t.Context(), j.ID, "allow", j.ApprovalVersion); err != nil {
				t.Fatal(err)
			}
			done := h.waitJob(j.ID, status(team.StatusCompleted))
			if done.RunID != j.RunID || result(done) != "decision allow" || h.daemon.Submissions() != 1 {
				t.Fatalf("execution drift %q", result(done))
			}
		})
	}
}

// A write to the task's granted file waits for the user's one-use decision
// on the still-open request; any other tool request is rejected at once.
func TestApprovalWaitsForTheUsersDecision(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			other := r.Permission("write_file", "other.md")
			shell := r.Permission("bash")
			r.Say("other " + other + ", shell " + shell + ", report " + r.Permission("write_file", "report.md"))
			return "end_turn"
		}
	}
	h.start()
	j := h.waitJob(h.sendEdit("A", "Write the report", "report.md").ID, status(team.StatusWaitingInput))
	var req struct {
		Title   string
		Options []struct{ Kind string }
	}
	if err := json.Unmarshal([]byte(j.Permission), &req); err != nil || req.Title != "write_file" || len(req.Options) != 1 || req.Options[0].Kind != "allow_once" {
		t.Fatalf("pending approval = %q", j.Permission)
	}
	if _, err := h.store.Decide(context.Background(), j.ID, "always", j.ApprovalVersion); err == nil {
		t.Fatal("a standing approval was accepted")
	}
	if _, err := h.store.Decide(context.Background(), j.ID, "allow", j.ApprovalVersion-1); err == nil {
		t.Fatal("a stale approval version was accepted")
	}
	if _, err := h.store.Decide(context.Background(), j.ID, "allow", j.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	j = h.waitJob(j.ID, status(team.StatusCompleted))
	if result(j) != "other deny, shell deny, report allow" {
		t.Fatalf("result = %q", result(j))
	}
}

func TestPolicyCeilingSurvivesCoordinatorRestart(t *testing.T) {
	for _, override := range []string{"", config.PermissionFull} {
		name := override
		if name == "" {
			name = "inherit"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			h := newHarness(t, config.PermissionAsk)
			if override != "" {
				if _, err := h.store.PatchMember(ctx, h.team.ID, h.a.ID, 1, store.MemberPatch{Permission: &override}); err != nil {
					t.Fatal(err)
				}
			}
			h.daemon.Behave = func(string) fakeacp.Script {
				return func(r *fakeacp.Run) string {
					if d := r.Permission("write_file", "report.md"); d != "cancelled" {
						t.Errorf("first callback unexpectedly resolved: %s", d)
					}
					return "interrupted"
				}
			}
			h.daemon.Resume = func(r *fakeacp.Run) string {
				r.Say("resumed " + r.Permission("write_file", "report.md"))
				return "end_turn"
			}
			h.start()
			j := h.waitJob(h.sendEdit("A", "check policy", "report.md").ID, status(team.StatusWaitingInput))
			h.stop()
			sc, err := h.store.ObserveCeiling(ctx, j.ScopeID, config.PermissionFull)
			if err != nil || sc.Ceiling != config.PermissionAsk || sc.Member.Permission != override {
				t.Fatalf("ask not preserved: %q %q %v", sc.Ceiling, sc.Member.Permission, err)
			}
			if _, err = h.store.Decide(ctx, j.ID, "allow", j.ApprovalVersion); err != nil {
				t.Fatal(err)
			}
			denied, err := h.store.ObserveCeiling(ctx, j.ScopeID, config.PermissionDeny)
			if err != nil || denied.Ceiling != config.PermissionDeny || denied.Revision != sc.Revision+1 {
				t.Fatalf("invalid policy reduction: %q %d %v", denied.Ceiling, denied.Revision, err)
			}
			if err = h.store.Close(); err != nil {
				t.Fatal(err)
			}
			h.store, err = store.Open(h.cfg.Database)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { h.stop(); h.store.Close() }()
			p := h.cfg.Profiles["alpha"]
			p.Permission = config.PermissionFull
			h.cfg.Profiles["alpha"] = p
			reopened, err := h.store.ObserveCeiling(ctx, j.ScopeID, p.Permission)
			if err != nil || reopened.Ceiling != config.PermissionDeny || reopened.Revision != denied.Revision {
				t.Fatalf("lost policy on restart: %q %d %v", reopened.Ceiling, reopened.Revision, err)
			}
			revoked, err := h.store.Job(ctx, j.ID)
			if err != nil || revoked.Decision != "reject" || revoked.ApprovalVersion <= j.ApprovalVersion {
				t.Fatalf("decision not revoked: %q %d %v", revoked.Decision, revoked.ApprovalVersion, err)
			}
			if _, err = h.store.Decide(ctx, j.ID, "allow", j.ApprovalVersion); err == nil {
				t.Fatal("old approval accepted")
			}
			h.start()
			end := h.waitJob(j.ID, func(j team.Job) bool { return team.Terminal(j.Status) || j.Status == team.StatusBlocked })
			if end.Status != team.StatusCompleted || result(end) != "resumed deny" || h.daemon.Submissions() != 1 {
				t.Fatalf("restart: %s %q %q, submissions=%d", end.Status, result(end), end.Error, h.daemon.Submissions())
			}
		})
	}
}

func TestAllowAlwaysApprovesOnlyGrantedOperations(t *testing.T) {
	h := newHarness(t, config.PermissionFull)
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			r.Say(strings.Join([]string{r.Permission("write_file", "report.md"), r.Permission("edit_file", "report.md"),
				r.Permission("write_file", "other.md"), r.Permission("bash"), r.Permission("web_search"),
				r.MCPPermission("notify", "messages", "notify")}, ","))
			return "end_turn"
		}
	}
	h.start()
	j := h.waitJob(h.sendEdit("A", "prepare", "report.md").ID, status(team.StatusCompleted))
	if result(j) != "allow,allow,deny,deny,deny,deny" || j.ApprovalVersion != 0 || h.daemon.Approval(j.SessionID) != "team_tools" {
		t.Fatalf("permissions: %s", result(j))
	}
	events, err := h.store.Events(context.Background(), j.TeamID, j.Root, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range events {
		if e.Kind == "auto_approved" {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("audit events: %d", count)
	}
	j = h.waitJob(h.send("A", "review").ID, status(team.StatusCompleted))
	if result(j) != "deny,deny,deny,deny,deny,deny" {
		t.Fatalf("default task: %s", result(j))
	}
	in := store.RunInput{MemberIDs: []string{h.a.ID}, Grants: []team.Grant{{MemberID: h.a.ID, ExtraTools: []string{"bash", "messages/notify"}, WebTools: []string{"web_search"}}}}
	j = h.waitJob(h.sendWith("A", "explicit extensions", in).ID, status(team.StatusCompleted))
	if result(j) != "deny,deny,deny,allow,allow,allow" {
		t.Fatalf("explicit grant: %s", result(j))
	}
}

func TestAllGatewayToolsFollowMemberPermissionAndTaskRevocation(t *testing.T) {
	h := newHarness(t, config.PermissionFull)
	h.cfg.MCPListen = "127.0.0.1:0"
	h.cfg.Profiles["alpha"] = config.Profile{Name: "alpha", RemoteURL: "https://gentoo/acp", Permission: config.PermissionFull}
	h.cfg.Profiles["beta"] = config.Profile{Name: "beta", RemoteURL: "https://review/acp", Permission: config.PermissionAsk}
	resume := make(chan struct{})
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			if strings.Contains(prompt, "revoke") {
				select {
				case <-resume:
				case <-r.Cancelled():
					return "cancelled"
				}
			}
			r.Say(strings.Join([]string{
				r.Permission("write_file", "reports/a.txt"), r.Permission("edit_file", "b.txt"),
				r.Permission("bash"), r.Permission("web_fetch"),
				r.MCPPermission("write_file", "other", "write_file"),
			}, ","))
			return "end_turn"
		}
	}
	ctx := t.Context()
	pinned := h.send("A", "explicit review")
	if err := h.store.SetPolicy(ctx, pinned.Root, 1, "review", "", ""); err != nil {
		t.Fatal(err)
	}
	h.start()
	in := store.RunInput{MemberIDs: []string{h.a.ID}, Grants: []team.Grant{{MemberID: h.a.ID, WriteFiles: []string{"b.txt"}, WriteDirectories: []string{"reports"}, ExtraTools: []string{"bash", "other/write_file"}, WebTools: []string{"web_fetch"}}}}
	allowed := h.waitJob(h.sendWith("A", "gateway write", in).ID, status(team.StatusCompleted))
	if result(allowed) != "allow,allow,allow,allow,allow" {
		t.Fatalf("gateway permissions = %s", result(allowed))
	}
	revoked := h.waitJob(h.sendWith("A", "revoke", in).ID, status(team.StatusRunning))
	policy, err := h.store.Policy(ctx, revoked.Root)
	if err != nil || policy.Access != "review" {
		t.Fatalf("gateway policy = %+v, %v", policy, err)
	}
	if err := h.store.SetPolicy(ctx, revoked.Root, policy.Revision, "review", "", ""); err != nil {
		t.Fatal(err)
	}
	close(resume)
	for _, j := range []team.Job{pinned, revoked, h.send("B", "ask")} {
		j = h.waitJob(j.ID, status(team.StatusCompleted))
		if strings.Contains(result(j), "allow") {
			t.Fatalf("read-only task %q obtained a grant: %s", j.Text, result(j))
		}
	}
}

func TestPlanHandoffThroughCoordinator(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	ctx := context.Background()
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			switch {
			case strings.Contains(prompt, `"coordinating": true`):
				if strings.Contains(prompt, "handoff verified") {
					r.Say(`{"action":"complete"}`)
				} else if strings.Contains(prompt, "actual disk result 712") {
					r.Say(`{"action":"dispatch","assignments":[{"member":"B","task":"create summary"}]}`)
				} else {
					r.Say(`{"action":"dispatch","assignments":[{"member":"A","task":"check storage"}]}`)
				}
			case isMember(prompt, "A"):
				r.Say("actual disk result 712")
			case strings.Contains(prompt, "actual disk result 712") && strings.Contains(prompt, "create summary"):
				r.Say("handoff verified")
			default:
				r.Say("missing result")
			}
			return "end_turn"
		}
	}
	req := store.CollaborationRequest{Body: "check and report", MemberIDs: []string{h.a.ID, h.b.ID}}
	root, err := h.store.Collaborate(ctx, h.team.ID, "", "handoff", req, h.cfg.GrantKey)
	if err != nil {
		t.Fatal(err)
	}
	h.start()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		turns, err := h.store.Timeline(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) == 1 && turns[0].Status == "completed" {
			answer := turns[0].Steps[1].Task.Answer
			if answer == nil || result(*answer) != "handoff verified" {
				t.Fatalf("answer: %+v", answer)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("plan did not complete")
}

func TestTeamAnswerContinuesOriginalGoalWithMemberToolPermissions(t *testing.T) {
	h := newHarness(t, config.PermissionFull)
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			switch {
			case strings.Contains(prompt, `"coordinating": true`):
				if h.daemon.Approval(r.Session) != "team_controlled" {
					t.Error("planner inherited the member's tool grant")
				}
				switch {
				case !strings.Contains(prompt, `"goal": "杭州"`):
					r.Say(`{"action":"ask","message":"哪个城市？"}`)
				case !strings.Contains(prompt, `"previousGoal": "查询明天气温并发到手机"`) || !strings.Contains(prompt, `"previousNote": "哪个城市？"`):
					t.Error("lost the goal or question after answering")
					r.Say(`{"action":"ask","message":"哪个城市？"}`)
				case strings.Contains(prompt, "notify:allow"):
					r.Say(`{"action":"complete"}`)
				case strings.Contains(prompt, "weather:allow"):
					r.Say(`{"action":"dispatch","assignments":[{"member":"B","task":"发送天气结果"}]}`)
				default:
					r.Say(`{"action":"dispatch","assignments":[{"member":"A","task":"查询杭州天气"}]}`)
				}
			case isMember(prompt, "A"):
				r.Say("weather:" + r.Permission("web_search"))
			case isMember(prompt, "B"):
				r.Say("notify:" + r.MCPPermission("notify", "messages", "notify"))
			}
			return "end_turn"
		}
	}
	ctx := t.Context()
	req := store.CollaborationRequest{Approval: "full_access", Body: "查询明天气温并发到手机", MemberIDs: []string{h.a.ID, h.b.ID}, Prepared: map[string]store.Prepared{
		h.a.ID: {Work: acp.Resolution{RoleGrant: &team.Grant{MemberID: h.a.ID, WebTools: []string{"web_search"}}}},
		h.b.ID: {Work: acp.Resolution{RoleGrant: &team.Grant{MemberID: h.b.ID, ExtraTools: []string{"messages/notify"}}}},
	}}
	root, err := h.store.Collaborate(ctx, h.team.ID, "", "weather", req, h.cfg.GrantKey)
	if err != nil {
		t.Fatal(err)
	}
	h.start()
	question := h.waitTurn(root, 1, "needs_reply")
	answer := store.CollaborationRequest{Body: "杭州", ReplyTo: question.ID}
	if _, err = h.store.Collaborate(ctx, h.team.ID, root, "city", answer, h.cfg.GrantKey); err != nil {
		t.Fatal(err)
	}
	done := h.waitTurn(root, 2, "completed")
	if done.Approval != "full_access" || len(done.Steps) != 2 || result(*done.Steps[0].Task.Answer) != "weather:allow" || result(*done.Steps[1].Task.Answer) != "notify:allow" {
		t.Fatalf("unexpected member results: %+v", done.Steps)
	}
}

func (h *harness) waitTurn(root string, count int, status string) store.Turn {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		turns, err := h.store.Timeline(h.t.Context(), root)
		if err != nil || len(turns) != count {
			h.t.Fatalf("timeline: %+v, %v", turns, err)
		}
		latest := turns[count-1]
		if latest.Status == status {
			return latest
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("waiting for %s: %+v", status, latest)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestDesktopPlanningDenialAndRetry(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	ctx := t.Context()
	local := h.cfg.Profiles["alpha"]
	local.DesktopRoot = t.TempDir()
	h.cfg.Profiles["alpha"] = local
	h.daemon.DenyMCP = true
	req := store.CollaborationRequest{Body: "check and report", MemberIDs: []string{h.a.ID, h.b.ID}}
	root, err := h.store.Collaborate(ctx, h.team.ID, "", "denied", req, h.cfg.GrantKey)
	if err != nil {
		t.Fatal(err)
	}
	h.start()
	turn := h.waitTurn(root, 1, "paused")
	if turn.Planning || len(turn.Steps) != 1 || h.daemon.Submissions() != 0 {
		t.Fatalf("expected a single paused coordinator: %+v", turn)
	}
	step := turn.Steps[0]
	if !step.Coordinating || step.Text != "" || step.Task != nil || step.Error != team.DesktopMCPDenied || step.RestartProfile != "alpha" {
		t.Fatalf("unexpected recovery details: %+v", step)
	}
	h.stop()
	h.daemon = fakeacp.New()
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			r.Say(`{"action":"ask","message":"Which file?"}`)
			return "end_turn"
		}
	}
	change := store.ThreadChange{Op: "retry", TeamID: h.team.ID, Thread: root, RunID: turn.ID, Index: step.Index, Attempt: step.Attempt}
	if err := h.store.ChangeThread(ctx, change, h.cfg.GrantKey); err != nil {
		t.Fatal(err)
	}
	h.start()
	recovered := h.waitTurn(root, 1, "needs_reply")
	if recovered.Note != "Which file?" || recovered.Planning || len(recovered.Steps) != 0 || h.daemon.Submissions() != 1 {
		t.Fatalf("retry did not resume the original chat: %+v", recovered)
	}
}

func TestDesktopConnectionRetriesSurviveRestart(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	ctx := t.Context()
	req := store.CollaborationRequest{Body: "work together", MemberIDs: []string{h.a.ID, h.b.ID}}
	root, err := h.store.Collaborate(ctx, h.team.ID, "", "offline", req, h.cfg.GrantKey)
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	dial := func(context.Context, config.Profile) (*acp.Client, error) {
		attempts.Add(1)
		return nil, net.ErrClosed
	}
	h.tune = func(s *service.Service) { s.RetryBackoff = time.Minute }
	h.startWith(dial)
	h.waitJob(root, func(j team.Job) bool { return strings.Contains(j.Error, "1/3") })
	h.stop()
	turns, err := h.store.Timeline(ctx, root)
	if err != nil || len(turns) != 1 || !turns[0].Planning || turns[0].PlanningSince == "" || !strings.Contains(turns[0].WaitReason, "1/3") {
		t.Fatalf("missing retry progress: %+v, %v", turns, err)
	}
	h.tune = nil
	h.startWith(dial)
	paused := h.waitTurn(root, 1, "paused")
	if attempts.Load() != 4 || len(paused.Steps) != 1 || paused.Steps[0].RestartProfile != "" || !strings.Contains(paused.Steps[0].Error, "重试 3 次") {
		t.Fatalf("attempts=%d, turn=%+v", attempts.Load(), paused)
	}
}

func TestSmartCountingRunsAllMemberTurns(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	ctx := t.Context()
	var calls atomic.Int32
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			if strings.Contains(prompt, `"coordinating": true`) {
				r.Say(`{"action":"count","order":["A","B"],"start":1,"end":5,"step":1}`)
			} else {
				n := int(calls.Add(1))
				if n > 5 || isMember(prompt, "A") != (n%2 == 1) || !strings.Contains(prompt, "本轮只回复数字 "+strconv.Itoa(n)) {
					r.Say("incorrect turn")
				} else {
					r.Say(strconv.Itoa(n))
				}
			}
			return "end_turn"
		}
	}
	req := store.CollaborationRequest{Body: "做一个轮流数数的游戏，数到5截止，@A 你先数1，@B 然后轮到你", MemberIDs: []string{h.a.ID, h.b.ID}}
	root, err := h.store.Collaborate(ctx, h.team.ID, "", "count", req, h.cfg.GrantKey)
	if err != nil {
		t.Fatal(err)
	}
	h.start()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		turns, err := h.store.Timeline(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) != 1 {
			t.Fatalf("unexpected timeline: %+v", turns)
		}
		turn := turns[0]
		if turn.Status == "paused" {
			t.Fatalf("unexpected pause: %+v", turn.Steps)
		}
		if turn.Status == team.StatusCompleted {
			if len(turn.Steps) != 5 || calls.Load() != 5 || turn.Planning {
				t.Fatalf("expected five actual replies, got %+v", turn)
			}
			for i, s := range turn.Steps {
				if s.Coordinating || s.Task == nil || s.Task.Answer == nil || result(*s.Task.Answer) != strconv.Itoa(i+1) {
					t.Fatalf("bad turn %d: %+v", i, s)
				}
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("counting did not finish")
}

// A review task never waits: every tool request is rejected at once.
func TestReviewTasksRejectToolRequests(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	var waited atomic.Bool
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			r.Say("Got " + r.Permission("write_file", "report.md"))
			return "end_turn"
		}
	}
	h.start()
	j := h.waitJob(h.send("A", "Review the report").ID, func(j team.Job) bool {
		waited.Store(waited.Load() || j.Status == team.StatusWaitingInput)
		return team.Terminal(j.Status)
	})
	if waited.Load() || result(j) != "Got deny" {
		t.Fatalf("waited=%v result=%q", waited.Load(), result(j))
	}
}

// The daemon's MCP origin, not the exposed tool name, identifies team tools:
// a renamed team tool is still allowed, and another server's tool that
// happens to carry a team tool's name is not.
func TestTeamToolsAreRecognizedByMCPOrigin(t *testing.T) {
	h := newHarness(t, config.PermissionAuto)
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			team := r.MCPPermission("mcp_renamed_read_team_context", "agent-team", "read_team_context")
			other := r.MCPPermission("mcp_agent_team_send_member_c93df681f8d8fd89", "lookalike", "send_member")
			missing := r.MCPPermission("mcp_agent_team_send_member_c93df681f8d8fd89", "", "")
			r.Say(team + " " + other + " " + missing)
			return "end_turn"
		}
	}
	h.start()
	j := h.waitJob(h.send("A", "Delegate").ID, func(j team.Job) bool { return team.Terminal(j.Status) })
	if result(j) != "allow deny deny" {
		t.Fatalf("result=%q", result(j))
	}
}

// The deny policy rejects even the granted write without parking the job.
func TestDenyPolicyRejectsApprovals(t *testing.T) {
	h := newHarness(t, config.PermissionDeny)
	var waited atomic.Bool
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			r.Say("Got " + r.Permission("write_file", "report.md"))
			return "end_turn"
		}
	}
	h.start()
	id := h.sendEdit("A", "Write it", "report.md").ID
	j := h.waitJob(id, func(j team.Job) bool {
		waited.Store(waited.Load() || j.Status == team.StatusWaitingInput)
		return team.Terminal(j.Status)
	})
	if waited.Load() || result(j) != "Got deny" {
		t.Fatalf("waited=%v result=%q", waited.Load(), result(j))
	}
}

// A daemon that cannot confirm team-controlled approvals never runs a task:
// its approvals would not be the coordinator's to decide.
func TestDaemonWithoutTeamModeBlocksTheTask(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.daemon.NoTeamMode = true
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string { r.Say("ran"); return "end_turn" }
	}
	h.start()
	j := h.waitJob(h.send("A", "Question").ID, status(team.StatusBlocked))
	if !strings.Contains(j.Error, "isolated approval mode") || h.daemon.Submissions() != 0 {
		t.Fatalf("error %q, %d submissions", j.Error, h.daemon.Submissions())
	}
}

// Cancelling a running request stops the member run and sends no receipt.
func TestCancelStopsTheMemberRun(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string { <-r.Cancelled(); return "cancelled" }
	}
	h.start()
	j := h.waitJob(h.send("A", "Endless").ID, status(team.StatusRunning))
	if _, err := h.store.Cancel(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	h.waitJob(j.ID, status(team.StatusCancelled))
	if runs := h.daemon.Runs(); len(runs) != 1 || runs[0].Status != "cancelled" {
		t.Fatalf("member run = %+v", runs)
	}
}

// A member conversation runs one request at a time, in order, and max_active
// bounds admissions across members.
func TestQueuedJobsWaitForTheActiveLimit(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.cfg.MaxActive = 1
	var mu sync.Mutex
	running, peak := 0, 0
	release := make(chan struct{})
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			mu.Lock()
			running++
			peak = max(peak, running)
			mu.Unlock()
			<-release
			mu.Lock()
			running--
			mu.Unlock()
			r.Say("ok")
			return "end_turn"
		}
	}
	h.start()
	first := h.send("A", "one")
	second := h.send("A", "two")
	other := h.send("B", "three")
	h.waitJob(first.ID, status(team.StatusRunning))
	time.Sleep(50 * time.Millisecond)
	for _, id := range []string{second.ID, other.ID} {
		if j, _ := h.store.Job(context.Background(), id); j.Status != team.StatusQueued {
			t.Fatalf("job %s started early: %s", id, j.Status)
		}
	}
	close(release)
	for _, id := range []string{first.ID, second.ID, other.ID} {
		h.waitJob(id, status(team.StatusCompleted))
	}
	if peak != 1 {
		t.Fatalf("%d member runs overlapped", peak)
	}
}

// A member's tasks run in conversations of their own and so in parallel.
// One waiting for the user's approval does not hold up the member's others.
func TestTasksOfOneMemberRunInParallel(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	var mu sync.Mutex
	running, peak := 0, 0
	release, started := make(chan struct{}), make(chan struct{}, 2)
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		if strings.Contains(prompt, "Write the report") {
			return func(r *fakeacp.Run) string {
				r.Say("report " + r.Permission("write_file", "report.md"))
				return "end_turn"
			}
		}
		return func(r *fakeacp.Run) string {
			mu.Lock()
			running++
			peak = max(peak, running)
			mu.Unlock()
			started <- struct{}{}
			<-release
			mu.Lock()
			running--
			mu.Unlock()
			r.Say("ok")
			return "end_turn"
		}
	}
	h.start()
	edit := h.waitJob(h.sendEdit("A", "Write the report", "report.md").ID, status(team.StatusWaitingInput))
	first, second := h.send("A", "one"), h.send("A", "two")
	for range 2 {
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("the member's second task did not start alongside the first")
		}
	}
	close(release)
	for _, id := range []string{first.ID, second.ID} {
		h.waitJob(id, status(team.StatusCompleted))
	}
	if peak != 2 {
		t.Fatalf("peak %d concurrent runs of one member", peak)
	}
	if j, _ := h.store.Job(context.Background(), edit.ID); j.Status != team.StatusWaitingInput {
		t.Fatalf("the waiting task moved on: %s", j.Status)
	}
	if _, err := h.store.Decide(context.Background(), edit.ID, "allow", edit.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	if j := h.waitJob(edit.ID, status(team.StatusCompleted)); result(j) != "report allow" {
		t.Fatalf("result = %q", result(j))
	}
}

func TestApprovalResumeWaitsForExecutionCapacity(t *testing.T) {
	for _, limit := range []string{"global", "profile"} {
		t.Run(limit, func(t *testing.T) {
			h := newHarness(t, config.PermissionAsk)
			otherMember := "A"
			if limit == "global" {
				h.cfg.MaxActive = 1
				otherMember = "B"
			} else {
				p := h.cfg.Profiles["alpha"]
				p.MaxActive = 1
				h.cfg.Profiles[p.Name] = p
			}
			started, release := make(chan struct{}), make(chan struct{})
			finishOther := sync.OnceFunc(func() { close(release) })
			defer finishOther()
			answered := make(chan string, 1)
			h.daemon.Behave = func(prompt string) fakeacp.Script {
				if strings.Contains(prompt, "Write the report") {
					return func(r *fakeacp.Run) string {
						decision := r.Permission("write_file", "report.md")
						answered <- decision
						r.Say(decision)
						return "end_turn"
					}
				}
				return func(r *fakeacp.Run) string {
					close(started)
					<-release
					r.Say("finished")
					return "end_turn"
				}
			}
			h.start()
			edit := h.waitJob(h.sendEdit("A", "Write the report", "report.md").ID, status(team.StatusWaitingInput))
			other := h.send(otherMember, "Check the data")
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("the waiting approval held the execution slot")
			}
			if _, err := h.store.Decide(context.Background(), edit.ID, "allow", edit.ApprovalVersion); err != nil {
				t.Fatal(err)
			}
			select {
			case <-answered:
				t.Fatalf("approval resumed while the %s slot was occupied", limit)
			case <-time.After(150 * time.Millisecond):
			}
			finishOther()
			h.waitJob(other.ID, status(team.StatusCompleted))
			if got := h.waitJob(edit.ID, status(team.StatusCompleted)); result(got) != "allow" {
				t.Fatalf("saved approval was lost: %+v", got)
			}
		})
	}
}

func TestSessionAttachBackoffOnlyDelaysItsOwnConversation(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	ctx := context.Background()
	owner, held := h.freezeUnconfirmed(h.send("A", "attached elsewhere"))
	defer owner.Close()
	session := held.SessionID
	h.tune = func(s *service.Service) { s.RetryBackoff = time.Hour }
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string { r.Say("independent"); return "end_turn" }
	}
	h.start()
	h.waitJob(held.ID, func(j team.Job) bool { return strings.Contains(j.Error, "attached elsewhere") })
	healthy := h.waitJob(h.send("A", "another conversation").ID, status(team.StatusCompleted))
	if result(healthy) != "independent" {
		t.Fatalf("healthy result: %+v", healthy)
	}
	if err := owner.CloseSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	// The healthy scope's successful admission must not clear the held scope's retry.
	h.waitJob(h.send("A", "third conversation").ID, status(team.StatusCompleted))
	if j, err := h.store.Job(ctx, held.ID); err != nil || j.Status != team.StatusSubmitting {
		t.Fatalf("healthy scope reset the held scope's backoff: %+v %v", j, err)
	}
}

// A receipt finishes work already under way, so it takes a free slot before
// a request that was queued earlier.
func TestReceiptsGoBeforeNewRequests(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.cfg.MaxActive = 1
	var mu sync.Mutex
	var order []string
	release := make(chan struct{})
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		label := "B"
		switch {
		case isMember(prompt, "A") && strings.Contains(prompt, "Team result receipt"):
			label = "receipt"
		case isMember(prompt, "A") && strings.Contains(prompt, "unrelated"):
			label = "unrelated"
		case isMember(prompt, "A"):
			label = "A"
		}
		mu.Lock()
		order = append(order, label)
		mu.Unlock()
		return func(r *fakeacp.Run) string {
			switch label {
			case "A":
				if out, isErr, err := r.Tool("send_member", map[string]any{"member": "B", "text": "Check it", "request_id": "check"}); err != nil || isErr {
					r.Say("tool failed: " + out)
				}
			case "B":
				<-release
			}
			r.Say(label + " done")
			return "end_turn"
		}
	}
	h.start()
	root := h.sendWith("A", "Delegate a check", testfixture.Peer(h.team.ID))
	h.waitJob(root.ID, status(team.StatusCompleted))
	var peer team.Job
	for deadline := time.Now().Add(10 * time.Second); peer.Status != team.StatusRunning; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the peer request never ran")
		}
		jobs, _ := h.store.Jobs(context.Background(), h.team.ID)
		if len(jobs) > 1 {
			peer = jobs[1]
		}
	}
	unrelated := h.send("A", "An unrelated task")
	close(release)
	h.waitJob(unrelated.ID, status(team.StatusCompleted))
	task, _ := h.store.Task(context.Background(), root.ID)
	mu.Lock()
	defer mu.Unlock()
	if task.Status != team.StatusCompleted || strings.Join(order, ",") != "A,B,receipt,unrelated" {
		t.Fatalf("task %s, run order %v", task.Status, order)
	}
}

// Decisions, cancellations and new tasks reach the coordinator through the
// change feed, without waiting for the periodic passes.
func TestChangesArriveThroughTheChangeFeed(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.tune = func(s *service.Service) { s.Poll, s.PlanEvery = time.Hour, time.Hour }
	started := make(chan struct{}, 1)
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		if strings.Contains(prompt, "Wait to be cancelled") {
			return func(r *fakeacp.Run) string { started <- struct{}{}; <-r.Cancelled(); return "cancelled" }
		}
		return func(r *fakeacp.Run) string {
			r.Say("report " + r.Permission("write_file", "report.md"))
			return "end_turn"
		}
	}
	h.start()
	time.Sleep(20 * time.Millisecond) // the first pass is over; later work comes from the feed
	edit := h.waitJob(h.sendEdit("A", "Write the report", "report.md").ID, status(team.StatusWaitingInput))
	if _, err := h.store.Decide(context.Background(), edit.ID, "allow", edit.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	if j := h.waitJob(edit.ID, status(team.StatusCompleted)); result(j) != "report allow" {
		t.Fatalf("result = %q", result(j))
	}
	long := h.send("B", "Wait to be cancelled")
	<-started
	if err := h.store.CancelTask(context.Background(), long.ID); err != nil {
		t.Fatal(err)
	}
	h.waitJob(long.ID, status(team.StatusCancelled))
}

// A member stops waiting for an overdue handoff: the stuck run is cancelled
// and the sender continues with a timeout receipt.
func TestOverdueHandoffReturnsATimeoutReceipt(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	var skew atomic.Int64
	h.store.SetClock(func() time.Time { return time.Now().UTC().Add(time.Duration(skew.Load())) })
	stuck := make(chan struct{}, 1)
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		switch {
		case isMember(prompt, "A") && strings.Contains(prompt, `"status": "timed_out"`):
			return func(r *fakeacp.Run) string { r.Say("B timed out; answering alone."); return "end_turn" }
		case isMember(prompt, "A"):
			return func(r *fakeacp.Run) string {
				if out, isErr, err := r.Tool("send_member", map[string]any{"member": "B", "text": "Take your time", "request_id": "slow", "timeout_minutes": 10}); err != nil || isErr {
					r.Say("tool failed: " + out)
				}
				return "end_turn"
			}
		default:
			return func(r *fakeacp.Run) string { stuck <- struct{}{}; <-r.Cancelled(); return "cancelled" }
		}
	}
	h.start()
	root := h.sendWith("A", "Ask B", testfixture.Peer(h.team.ID))
	<-stuck
	skew.Store(int64(11 * time.Minute))
	var task team.Task
	for deadline := time.Now().Add(10 * time.Second); task.Status != team.StatusCompleted; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("task stuck in %s", task.Status)
		}
		task, _ = h.store.Task(context.Background(), root.ID)
	}
	if task.Answer == nil || result(*task.Answer) != "B timed out; answering alone." {
		t.Fatalf("answer %+v", task.Answer)
	}
	jobs, _ := h.store.Jobs(context.Background(), h.team.ID)
	if peer := jobs[1]; peer.Status != team.StatusCancelled || !peer.TimedOut {
		t.Fatalf("peer request %s timed out %v", peer.Status, peer.TimedOut)
	}
}

// After a member moves to another profile, its next task runs on that
// profile's daemon.
func TestProfileChangeMovesTheNextTask(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string { r.Say("ok"); return "end_turn" }
	}
	var dialed []string
	var mu sync.Mutex
	dial := func(ctx context.Context, p config.Profile) (*acp.Client, error) {
		mu.Lock()
		dialed = append(dialed, p.Name)
		mu.Unlock()
		r, w := h.daemon.Connect()
		return acp.Connect(ctx, r, w)
	}
	run := func(text string) team.Job {
		s := service.New(h.cfg, h.store, dial, nil)
		s.Tick, s.Poll, s.ExecPoll = 5*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { _ = s.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		return h.waitJob(h.send("A", text).ID, status(team.StatusCompleted))
	}
	first := run("first")
	beta := "beta"
	if _, err := h.store.UpdateMember(context.Background(), h.team.ID, "A", &beta, nil); err != nil {
		t.Fatal(err)
	}
	second := run("second")
	if first.Profile != "alpha" || second.Profile != "beta" || first.SessionID == "" || second.SessionID == first.SessionID {
		t.Fatalf("sessions %q then %q", first.SessionID, second.SessionID)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 2 || dialed[0] != "alpha" || dialed[1] != "beta" {
		t.Fatalf("dialed profiles %v", dialed)
	}
}

// A run that started a tool before failing is marked, so a retry can warn
// that it may repeat the tool's effects; a failure before any tool is not.
func TestFailedRunRecordsWhetherToolsStarted(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			if isMember(prompt, "A") {
				r.ToolCall("write_file")
			}
			return "error"
		}
	}
	h.start()
	used := h.waitJob(h.send("A", "with tool").ID, status(team.StatusFailed))
	clean := h.waitJob(h.send("B", "no tool").ID, status(team.StatusFailed))
	if !used.ToolsUsed || clean.ToolsUsed {
		t.Fatalf("tools used: with tool %v, without %v", used.ToolsUsed, clean.ToolsUsed)
	}
}

// A profile's max_active bounds runs on its daemon even when the global
// limit has room; members on other profiles are not held back.
func TestProfileLimitBoundsItsDaemon(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	alpha := h.cfg.Profiles["alpha"]
	alpha.MaxActive = 1
	h.cfg.Profiles["alpha"] = alpha
	if _, _, err := h.store.AddMember(context.Background(), h.team.ID, store.NewMember{Name: "C", Profile: "alpha"}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	running := map[string]int{}
	peakAlpha := 0
	bothProfiles := false
	release, started := make(chan struct{}), make(chan struct{}, 3)
	h.daemon.Behave = func(prompt string) fakeacp.Script {
		profile := "alpha"
		if isMember(prompt, "B") {
			profile = "beta"
		}
		return func(r *fakeacp.Run) string {
			mu.Lock()
			running[profile]++
			peakAlpha = max(peakAlpha, running["alpha"])
			bothProfiles = bothProfiles || running["alpha"] > 0 && running["beta"] > 0
			mu.Unlock()
			started <- struct{}{}
			<-release
			mu.Lock()
			running[profile]--
			mu.Unlock()
			r.Say("ok")
			return "end_turn"
		}
	}
	h.start()
	a, c, b := h.send("A", "one"), h.send("C", "two"), h.send("B", "three")
	// One alpha run and the beta run start; the other alpha job is not even
	// submitted while the alpha slot is taken.
	<-started
	<-started
	time.Sleep(50 * time.Millisecond)
	if j, _ := h.store.Job(context.Background(), c.ID); j.Status != team.StatusQueued {
		t.Fatalf("second alpha job started early: %s", j.Status)
	}
	close(release)
	for _, id := range []string{a.ID, b.ID, c.ID} {
		h.waitJob(id, status(team.StatusCompleted))
	}
	mu.Lock()
	defer mu.Unlock()
	if peakAlpha != 1 || !bothProfiles {
		t.Fatalf("alpha peak %d, profiles overlapped %v", peakAlpha, bothProfiles)
	}
}

func TestBusyResumeRechecksOriginalExecution(t *testing.T) {
	for _, test := range []struct {
		name           string
		busy, attempts int32
		status         string
	}{{"temporary", 1, 2, team.StatusCompleted}, {"persistent", 10, 3, team.StatusBlocked}} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, config.PermissionAsk)
			var requests atomic.Int32
			h.daemon.BusyOnResume = func() bool { return requests.Add(1) <= test.busy }
			h.daemon.Behave = func(string) fakeacp.Script {
				return func(r *fakeacp.Run) string { <-r.Cancelled(); return "interrupted" }
			}
			h.start()
			j := h.waitJob(h.sendEdit("A", "saved execution", "report.md").ID, status(team.StatusRunning))
			h.stop()
			h.start()
			end := h.waitJob(j.ID, func(j team.Job) bool { return team.Terminal(j.Status) || j.Status == team.StatusBlocked })
			if end.Status != test.status || end.RunID != j.RunID || requests.Load() != test.attempts || h.daemon.Submissions() != 1 {
				t.Fatalf("status=%s run=%s resumes=%d prompts=%d", end.Status, end.RunID, requests.Load(), h.daemon.Submissions())
			}
			for _, r := range h.daemon.Runs() {
				if r.Status == "cancelled" || test.status == team.StatusBlocked && r.Status != "waiting_input" {
					t.Fatalf("lost checkpoint after transient error: %s", r.Status)
				}
			}
			if test.status == team.StatusBlocked {
				db := readOnlyDatabase(t, h.cfg.Database)
				var leases int
				if err := db.QueryRow("SELECT count(*) FROM workspace_leases WHERE job_id=?", j.ID).Scan(&leases); err != nil || leases != 1 {
					t.Fatalf("writer lease released: %d %v", leases, err)
				}
			}
		})
	}
}

// A confirmed resume refusal cancels the interrupted run before releasing its scope.
// Regression: the coordinator retried the resume every few seconds forever
// while the stuck run kept the member's session.
func TestUnresumableRunFailsAndFreesTheSession(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	var prompts atomic.Int32
	h.daemon.Behave = func(string) fakeacp.Script {
		first := prompts.Add(1) == 1
		return func(r *fakeacp.Run) string {
			if first && r.Permission("write_file", "out.txt") == "cancelled" {
				return "interrupted"
			}
			r.Say("written")
			return "end_turn"
		}
	}
	h.start()
	j := h.waitJob(h.sendEdit("A", "Write the file", "out.txt").ID, status(team.StatusWaitingInput))
	h.stop()
	h.daemon.RefuseResume = "MCP resources are unavailable or require explicit authorization"
	h.start()
	j = h.waitJob(j.ID, status(team.StatusFailed))
	if !strings.Contains(j.Error, "Submit the task again") {
		t.Fatalf("error = %q", j.Error)
	}
	for _, r := range h.daemon.Runs() {
		if r.Status != "cancelled" {
			t.Fatalf("interrupted run left %s", r.Status)
		}
	}
	again := h.send("A", "Write the file again")
	if again = h.waitJob(again.ID, status(team.StatusCompleted)); result(again) != "written" {
		t.Fatalf("second attempt = %q", result(again))
	}
}

func TestRemoteHTTPMCPDelegationAndErrorHint(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		Database:  filepath.Join(dir, "team.sqlite3"),
		MaxActive: 4,
		MCPListen: "127.0.0.1:0",
		Profiles: map[string]config.Profile{
			"alpha": {Name: "alpha", Bridge: "/opt/bridge", RemoteURL: "https://host-a.example/acp", Permission: config.PermissionFull},
			"beta":  {Name: "beta", Bridge: "/opt/bridge", RemoteURL: "https://host-b.example/acp", Permission: config.PermissionFull},
			"gamma": {Name: "gamma", Bridge: "/opt/bridge", RemoteURL: "https://host-c.example/acp", Permission: config.PermissionDeny},
		},
	}
	st, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tm, err := st.CreateTeam(context.Background(), "remote", "RemoteTeam", "Collaborate over HTTP MCP", []store.NewMember{
		{Name: "A", Profile: "alpha"},
		{Name: "B", Profile: "beta"},
		{Name: "C", Profile: "gamma"},
	})
	if err != nil {
		t.Fatal(err)
	}
	daemon := fakeacp.New()
	daemon.Behave = func(prompt string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			if strings.Contains(prompt, "Team result receipt") {
				if decision := r.Permission("edit_file", "receipt.txt"); decision != "allow" {
					t.Errorf("original gateway session lost its grant: %s", decision)
				}
				r.Say("A finished after receipt")
				return "end_turn"
			}
			if strings.Contains(prompt, "delegate-http") {
				if out, isErr, err := r.Tool("read_team_context", nil); err != nil || isErr || !strings.Contains(out, "Collaborate over HTTP MCP") {
					r.Say("context-failed")
					return "error"
				}
				if out, isErr, err := r.Tool("send_member", map[string]any{"member": "B", "text": "subtask-http", "request_id": "req-b"}); err != nil || isErr || !strings.Contains(out, `"status":"queued"`) {
					r.Say("send-failed")
					return "error"
				}
				r.Say("delegated")
				return "end_turn"
			}
			if decision := r.Permission("write_file", "peer.txt"); decision != "allow" {
				t.Errorf("delegated member did not receive its own profile grant: %s", decision)
			}
			r.Say("B answered over HTTP MCP")
			return "end_turn"
		}
	}
	dial := func(ctx context.Context, _ config.Profile) (*acp.Client, error) {
		r, w := daemon.Connect()
		return acp.Connect(ctx, r, w)
	}
	s := service.New(cfg, st, dial, nil)
	s.Tick, s.Poll, s.ExecPoll, s.RetryBackoff = 5*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond, 20*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	delegation := testfixture.Peer(tm.ID)
	child := team.Grant{MemberID: delegation.MemberIDs[1], WriteFiles: []string{"peer.txt"}}
	delegation.Grants[0].WriteFiles = []string{"receipt.txt"}
	delegation.Grants[0].Delegable = map[string]team.Grant{child.MemberID: child}
	delegation.Grants = append(delegation.Grants, child)
	root, _, err := st.Enqueue(context.Background(), store.EnqueueRequest{Input: delegation,
		TeamID: tm.ID, Member: "A", Text: "delegate-http", RequestKey: "root-http", Access: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, store: st}
	var task team.Task
	deadline := time.Now().Add(10 * time.Second)
	for {
		task, err = st.Task(context.Background(), root.ID)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status == team.StatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote task stuck in %s (answer=%+v)", task.Status, task.Answer)
		}
		time.Sleep(5 * time.Millisecond)
	}
	root, err = st.Job(context.Background(), root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Answer == nil || result(*task.Answer) != "A finished after receipt" {
		t.Fatalf("unexpected remote answer: %+v", task.Answer)
	}
	if urlStr, headers, ok := daemon.SessionHTTPMCP(root.SessionID); !ok || !strings.HasPrefix(urlStr, s.MCPURL()+"/") || !strings.HasPrefix(headers["Authorization"], "Bearer ") {
		t.Fatalf("expected HTTP MCP config, got ok=%v url=%q headers=%v", ok, urlStr, headers)
	}

	// A known missing capability must fail before admission, with no reconnect loop.
	daemon.NoHTTPMCP = true
	held, _, err := st.Enqueue(context.Background(), store.EnqueueRequest{
		TeamID: tm.ID, Member: "C", Text: "needs-http", RequestKey: "held-http", Access: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	held = h.waitJob(held.ID, func(j team.Job) bool { return strings.Contains(j.Error, "--mcp-allow-url-prefix") })
	if held.Status != team.StatusFailed || held.MessageID != "" || held.RunID != "" || strings.Contains(held.Error, "重试") {
		t.Fatalf("expected immediate rejection before admission, got %s (%q)", held.Status, held.Error)
	}
}

func TestHTTPMCPCheckpointResumePreservesDeterministicToken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	dir := t.TempDir()
	ws := filepath.Join(dir, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Database:  filepath.Join(dir, "team.sqlite3"),
		MaxActive: 4,
		MCPListen: addr,
		MCPURL:    "http://" + addr + "/mcp",
		Profiles: map[string]config.Profile{
			"alpha": {Name: "alpha", Bridge: "/opt/bridge", RuntimeDir: filepath.Join(dir, "rt-a"), Workspace: ws, Permission: config.PermissionAsk},
			"beta":  {Name: "beta", Bridge: "/opt/bridge", RuntimeDir: filepath.Join(dir, "rt-b"), Workspace: ws, Permission: config.PermissionDeny},
		},
	}
	st, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tm, err := st.CreateTeam(context.Background(), "http-resume", "ResumeTeam", "Keep token stable", []store.NewMember{
		{Name: "A", Profile: "alpha"},
		{Name: "B", Profile: "beta"},
	})
	if err != nil {
		t.Fatal(err)
	}
	daemon := fakeacp.New()
	var prompts atomic.Int32
	daemon.Behave = func(string) fakeacp.Script {
		first := prompts.Add(1) == 1
		return func(r *fakeacp.Run) string {
			if first {
				if r.Permission("write_file", "out.txt") == "cancelled" {
					return "interrupted"
				}
			}
			r.Say("resumed-over-http")
			return "end_turn"
		}
	}
	daemon.Resume = func(r *fakeacp.Run) string {
		if r.Permission("write_file", "out.txt") == "cancelled" {
			return "interrupted"
		}
		if out, isErr, err := r.Tool("read_team_context", nil); err != nil || isErr || !strings.Contains(out, "Keep token stable") {
			r.Say("resume-tool-failed")
			return "error"
		}
		r.Say("resumed-over-http")
		return "end_turn"
	}

	startService := func() context.CancelFunc {
		dial := func(ctx context.Context, _ config.Profile) (*acp.Client, error) {
			r, w := daemon.Connect()
			return acp.Connect(ctx, r, w)
		}
		s := service.New(cfg, st, dial, nil)
		s.Tick, s.Poll, s.ExecPoll, s.RetryBackoff = 5*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond, 20*time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { _ = s.Run(ctx); close(done) }()
		return func() { cancel(); <-done }
	}

	stop1 := startService()
	key, err := team.ArtifactKey(ws, "out.txt")
	if err != nil {
		t.Fatal(err)
	}
	j, _, err := st.Enqueue(context.Background(), store.EnqueueRequest{
		TeamID: tm.ID, Member: "A", Text: "write out.txt", RequestKey: "resume-http", Access: "edit", Target: "out.txt", WriteKey: key,
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, store: st}
	j = h.waitJob(j.ID, status(team.StatusWaitingInput))
	url1, hdr1, ok1 := daemon.SessionHTTPMCP(j.SessionID)
	if !ok1 {
		t.Fatal("missing HTTP MCP on initial attach")
	}
	stop1()
	daemon.Disconnect()

	stop2 := startService()
	defer stop2()
	j = h.waitJob(j.ID, func(cur team.Job) bool {
		return cur.Status == team.StatusWaitingInput && cur.ApprovalVersion > j.ApprovalVersion
	})
	url2, hdr2, ok2 := daemon.SessionHTTPMCP(j.SessionID)
	if !ok2 || url1 != url2 || hdr1["Authorization"] != hdr2["Authorization"] {
		t.Fatalf("HTTP MCP config changed across restart: (%q, %v) vs (%q, %v)", url1, hdr1, url2, hdr2)
	}
	if _, err := st.Decide(context.Background(), j.ID, "allow", j.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	j = h.waitJob(j.ID, status(team.StatusCompleted))
	if result(j) != "resumed-over-http" {
		t.Fatalf("result = %q", result(j))
	}
}

func TestLoopbackSSEStreamsToolCallsAndPersistsDetails(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	gate := make(chan struct{})
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string {
			r.ToolCallLifecycle("call-1", "read_file", "pending", map[string]any{"path": "README.md"}, "", "")
			r.ToolCallLifecycle("call-1", "read_file", "in_progress", nil, "", "")
			<-gate
			r.ToolCallLifecycle("call-1", "read_file", "completed", nil, "", "completed")
			r.ToolCallLifecycle("call-2", "bash", "pending", map[string]any{"command": "rm -rf /tmp"}, "", "")
			r.ToolCallLifecycle("call-2", "bash", "failed", nil, "permission denied", "not_executed")
			r.Say("checked readme and skipped bash")
			return "end_turn"
		}
	}
	h.start()

	// Wait for discovery file to be written.
	epPath := h.cfg.Database + ".events.json"
	var ep struct {
		Version int    `json:"version"`
		Addr    string `json:"addr"`
		Token   string `json:"token"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(epPath)
		if err == nil && json.Unmarshal(data, &ep) == nil && ep.Addr != "" && ep.Token != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events endpoint file not created at %s", epPath)
		}
		time.Sleep(10 * time.Millisecond)
	}

	httpClient := &http.Client{Timeout: 5 * time.Second}
	// Reject invalid token with 401.
	badReq, _ := http.NewRequest("GET", "http://"+ep.Addr+"/events", nil)
	badReq.Header.Set("Authorization", "Bearer wrong")
	resp, err := httpClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d, want 401", resp.StatusCode)
	}
	// Reject Origin header with 403.
	originReq, _ := http.NewRequest("GET", "http://"+ep.Addr+"/events", nil)
	originReq.Header.Set("Authorization", "Bearer "+ep.Token)
	originReq.Header.Set("Origin", "https://evil.example")
	resp, err = httpClient.Do(originReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("origin status = %d, want 403", resp.StatusCode)
	}

	// Open authenticated SSE stream.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, "GET", "http://"+ep.Addr+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	sseResp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}

	eventsCh := make(chan service.StreamEvent, 64)
	go func() {
		scanner := bufio.NewScanner(sseResp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var ev service.StreamEvent
				if json.Unmarshal([]byte(data), &ev) == nil {
					eventsCh <- ev
				}
			}
		}
	}()

	// Initial snapshot arrives immediately.
	select {
	case ev := <-eventsCh:
		if ev.Type != "snapshot" {
			t.Fatalf("first event = %+v, want snapshot", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial snapshot")
	}

	job := h.send("A", "inspect with tools")
	sawLiveInProgress := false
	sawFinalToolCalls := false
	sawCompletedState := false
	released := false
	waitEnd := time.Now().Add(8 * time.Second)
	for time.Now().Before(waitEnd) && !(sawLiveInProgress && sawFinalToolCalls && sawCompletedState) {
		select {
		case ev := <-eventsCh:
			if ev.JobID != job.ID {
				continue
			}
			if ev.Type == "tool_calls" {
				for _, tc := range ev.ToolCalls {
					if tc.CallID == "call-1" && (tc.Status == "in_progress" || tc.Status == "pending") && tc.Name == "read_file" {
						sawLiveInProgress = true
						if !released {
							released = true
							close(gate)
						}
					}
				}
				if len(ev.ToolCalls) == 2 && ev.ToolCalls[0].Status == "completed" && ev.ToolCalls[1].Status == "failed" && ev.ToolCalls[1].ReceiptState == "not_executed" {
					sawFinalToolCalls = true
				}
			}
			if ev.Type == "state_changed" && ev.Status == team.StatusCompleted {
				sawCompletedState = true
			}
		case <-time.After(200 * time.Millisecond):
		}
	}
	if !released {
		close(gate)
	}
	if !sawLiveInProgress || !sawFinalToolCalls || !sawCompletedState {
		t.Fatalf("SSE progress flags: liveInProgress=%v finalCalls=%v completedState=%v", sawLiveInProgress, sawFinalToolCalls, sawCompletedState)
	}

	// Verify persisted in Task().Steps[0].ToolCalls.
	task, err := h.store.Task(context.Background(), job.Root)
	if err != nil {
		t.Fatal(err)
	}
	if len(task.Steps) != 1 || len(task.Steps[0].ToolCalls) != 2 {
		t.Fatalf("persisted tool calls = %+v", task.Steps)
	}
	if task.Steps[0].ToolCalls[0].Summary != "README.md" || task.Steps[0].ToolCalls[1].Error != "permission denied" {
		t.Fatalf("unexpected persisted details: %+v", task.Steps[0].ToolCalls)
	}

	// Stopping service cleans up discovery file promptly even while SSE is open.
	h.stop()
	if _, err := os.Stat(epPath); !os.IsNotExist(err) {
		t.Fatalf("events endpoint file still exists after stop: err=%v", err)
	}
}
