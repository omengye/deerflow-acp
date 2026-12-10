package service_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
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
	team   team.Team
	a, b   team.Member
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
	h := &harness{t: t, daemon: fakeacp.New(), store: st, cfg: cfg, team: tm, a: members[0], b: members[1]}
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
	s := service.New(h.cfg, h.store, dial, nil)
	s.Tick, s.Poll, s.ExecPoll, s.RetryBackoff = 5*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond, 20*time.Millisecond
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

func (h *harness) send(member, text string) team.Job {
	h.t.Helper()
	j, _, err := h.store.Enqueue(context.Background(), store.EnqueueRequest{TeamID: h.team.ID, Member: member, Text: text, RequestKey: text})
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

// A user's request runs in the member's own session with team tools bound to
// that member, and the member's last message becomes the result.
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
	members, _ := h.store.Members(context.Background(), h.team.ID)
	args := strings.Join(h.daemon.SessionMCP(members[0].SessionID), " ")
	if !strings.Contains(args, "--team "+h.team.ID) || !strings.Contains(args, "--member "+h.a.ID) || !strings.HasPrefix(args, h.cfg.MCPCommand+" mcp --db ") {
		t.Fatalf("member session tools are not bound to member A: %s", args)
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
	first := h.send("A", "Capital of France?")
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
	root := h.send("A", "Get a reviewed number")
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
	sid, err := client.NewSession(ctx, h.cfg.Profiles["alpha"].Workspace, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if err = h.store.SetMemberSession(ctx, h.team.ID, h.a.ID, sid); err != nil {
		h.t.Fatal(err)
	}
	if j, err = h.store.Freeze(ctx, j.ID, sid, "frozen input"); err != nil {
		h.t.Fatal(err)
	}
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

// With the ask policy a tool approval waits for the user's decision, which is
// then sent on the still-open request.
func TestApprovalWaitsForTheUsersDecision(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string { r.Say("Chose " + r.Permission("Write report.md")); return "end_turn" }
	}
	h.start()
	j := h.waitJob(h.send("A", "Write the report").ID, status(team.StatusWaitingInput))
	var req struct{ Title string }
	if err := json.Unmarshal([]byte(j.Permission), &req); err != nil || req.Title != "Write report.md" {
		t.Fatalf("pending approval = %q", j.Permission)
	}
	if _, err := h.store.Decide(context.Background(), j.ID, "allow"); err != nil {
		t.Fatal(err)
	}
	j = h.waitJob(j.ID, status(team.StatusCompleted))
	if result(j) != "Chose allow" {
		t.Fatalf("result = %q", result(j))
	}
}

// The deny policy answers approvals at once without parking the job.
func TestDenyPolicyRejectsApprovals(t *testing.T) {
	h := newHarness(t, config.PermissionDeny)
	var waited atomic.Bool
	h.daemon.Behave = func(string) fakeacp.Script {
		return func(r *fakeacp.Run) string { r.Say("Got " + r.Permission("Delete files")); return "end_turn" }
	}
	h.start()
	id := h.send("A", "Clean up").ID
	j := h.waitJob(id, func(j team.Job) bool {
		waited.Store(waited.Load() || j.Status == team.StatusWaitingInput)
		return team.Terminal(j.Status)
	})
	if waited.Load() || result(j) != "Got cancelled" {
		t.Fatalf("waited=%v result=%q", waited.Load(), result(j))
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
func TestQueuesRunOneJobPerMemberWithinTheActiveLimit(t *testing.T) {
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

// After a member moves to another profile, its next job runs in a new
// conversation on that profile's daemon instead of resuming the old one.
func TestProfileChangeStartsANewConversation(t *testing.T) {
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
	if first.SessionID == "" || second.SessionID == first.SessionID {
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

// When the daemon refuses to resume an interrupted run, as it does once the
// run's session MCP connection has ended, the job fails with a retry hint
// and the run is cancelled so the member's conversation takes new work.
// Regression: the coordinator retried the resume every few seconds forever
// while the stuck run kept the member's session.
func TestUnresumableRunFailsAndFreesTheSession(t *testing.T) {
	h := newHarness(t, config.PermissionAsk)
	var prompts atomic.Int32
	h.daemon.Behave = func(string) fakeacp.Script {
		first := prompts.Add(1) == 1
		return func(r *fakeacp.Run) string {
			if first && r.Permission("write_file") == "cancelled" {
				return "interrupted"
			}
			r.Say("written")
			return "end_turn"
		}
	}
	h.start()
	j := h.waitJob(h.send("A", "Write the file").ID, status(team.StatusWaitingInput))
	h.stop()
	h.daemon.RefuseResume = "MCP resources are unavailable or require explicit authorization"
	h.start()
	j = h.waitJob(j.ID, status(team.StatusFailed))
	if !strings.Contains(j.Error, "agent-team retry") {
		t.Fatalf("error = %q", j.Error)
	}
	for _, r := range h.daemon.Runs() {
		if r.Status != "cancelled" {
			t.Fatalf("interrupted run left %s", r.Status)
		}
	}
	retry, _, err := h.store.Retry(context.Background(), j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if retry = h.waitJob(retry.ID, status(team.StatusCompleted)); result(retry) != "written" {
		t.Fatalf("retry result = %q", result(retry))
	}
}
