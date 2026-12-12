package service_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/tools"
)

// TestMain lets the native test use this binary as the team tool server: the
// member daemon starts it as "<binary> mcp --db … --team … --member … --scope …".
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		fs := flag.NewFlagSet("mcp", flag.ExitOnError)
		db, teamID, memberID := fs.String("db", "", ""), fs.String("team", "", ""), fs.String("member", "", "")
		scope := fs.String("scope", "", "")
		_ = fs.Parse(os.Args[2:])
		st, err := store.Open(*db)
		if err == nil {
			err = tools.Run(context.Background(), st, *teamID, *memberID, *scope)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// nativeModel scripts an OpenAI-compatible chat model by the team request in
// the latest user message.
func nativeModel(t *testing.T, final string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct{ Name string } `json:"function"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		user, toolResult := "", false
		toolCount := 0
		for _, m := range req.Messages {
			var text string
			if json.Unmarshal(m.Content, &text) != nil {
				var parts []struct{ Text string }
				_ = json.Unmarshal(m.Content, &parts)
				for _, p := range parts {
					text += p.Text
				}
			}
			switch m.Role {
			case "user":
				user, toolResult = text, false
				toolCount = 0
			case "tool":
				toolResult = true
				toolCount++
			}
		}
		tool := func(suffix string) string {
			for _, f := range req.Tools {
				if strings.Contains(f.Function.Name, suffix) {
					return f.Function.Name
				}
			}
			t.Errorf("model was not offered %s", suffix)
			return suffix
		}
		reply, call, args := "ok", "", ""
		switch {
		case strings.Contains(user, "Team result receipt"):
			switch {
			case strings.Contains(user, `"result": "C verified 42."`):
				reply = "B reviewed 42."
			case strings.Contains(user, `"result": "B reviewed 42."`):
				reply = "A accepted 42."
			case strings.Contains(user, `"result": "Confirmed: Paris."`):
				reply = final
			case strings.Contains(user, `"result_job_id":`):
				if !toolResult {
					var marker struct {
						Receipt struct {
							ResultJobID string `json:"result_job_id"`
						} `json:"receipt"`
					}
					if idx := strings.Index(user, "{"); idx >= 0 {
						_ = json.Unmarshal([]byte(user[idx:]), &marker)
					}
					if marker.Receipt.ResultJobID != "" {
						call, args = tool("read_team_result"), fmt.Sprintf(`{"job_id":%q}`, marker.Receipt.ResultJobID)
					} else {
						reply = "Missing result_job_id."
					}
				} else {
					reply = "Remote verified: " + final
				}
			default:
				reply = "Unexpected receipt."
			}
		case strings.Contains(user, "native-lost-admission") && !toolResult:
			call, args = tool("read_team_context"), "{}"
		case strings.Contains(user, "native-lost-admission") && toolCount == 1:
			call, args = "write_file", `{"path":"admitted-once.txt","content":"durable effect"}`
		case strings.Contains(user, "native-lost-admission"):
			reply = "Recovered native answer."
		case strings.Contains(user, `"request": "native-remote-handoff"`) && !toolResult:
			call, args = tool("read_team_context"), "{}"
		case strings.Contains(user, `"request": "native-remote-handoff"`) && toolCount == 1:
			call, args = tool("send_member"), `{"member":"B","text":"native-remote-long","request_id":"remote-long"}`
		case strings.Contains(user, `"request": "native-remote-handoff"`):
			reply = "Asked remote B."
		case strings.Contains(user, `"request": "native-remote-long"`):
			reply = "Remote: " + final
		case strings.Contains(user, `"request": "gateway-files"`) && !toolResult:
			call, args = "write_file", `{"path":"reports/result.txt","content":"first"}`
		case strings.Contains(user, `"request": "gateway-files"`) && toolCount == 1:
			call, args = "edit_file", fmt.Sprintf(`{"path":"reports/result.txt","old_text":"first","new_text":"edited","expected_version":"%x"}`, sha256.Sum256([]byte("first")))
		case strings.Contains(user, `"request": "gateway-files"`) && toolCount == 2:
			call, args = tool("task_note"), `{"action":"list"}`
		case strings.Contains(user, `"request": "native-nested"`) && !toolResult:
			call, args = tool("send_member"), `{"member":"B","text":"native-review","request_id":"review"}`
		case strings.Contains(user, `"request": "native-review"`) && !toolResult:
			call, args = tool("send_member"), `{"member":"C","text":"native-evidence","request_id":"evidence"}`
		case strings.Contains(user, `"request": "native-evidence"`):
			reply = "C verified 42."
		case strings.Contains(user, `"request": "native-handoff"`) && !toolResult:
			call, args = tool("send_member"), `{"member":"B","text":"native-confirm","request_id":"confirm"}`
		case strings.Contains(user, `"request": "native-handoff"`):
			reply = "Asked B to confirm."
		case strings.Contains(user, `"request": "native-confirm"`):
			reply = "Confirmed: Paris."
		case strings.Contains(user, `"request": "native-write"`) && !toolResult:
			call, args = "write_file", `{"path":"approved.txt","content":"approved"}`
		case strings.Contains(user, `"request": "native-write"`):
			reply = "Written."
		case strings.Contains(user, `"request": "managed-write"`) && !toolResult:
			call, args = "write_file", `{"path":"report.txt","content":"reviewed"}`
		case strings.Contains(user, `"request": "managed-write"`):
			reply = "Write request finished."
		case strings.Contains(user, `"request": "restart-write"`) && !toolResult:
			call, args = "write_file", `{"path":"restarted.txt","content":"after restart"}`
		case strings.Contains(user, `"request": "restart-write"`):
			reply = "Written after restart."
		case strings.Contains(user, `"request": "version-race"`) && !toolResult:
			call, args = "write_file", `{"path":"racing.txt","content":"obsolete proposal"}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta map[string]any, finish any) {
			data, _ := json.Marshal(map[string]any{"id": "fixture", "object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
		if call != "" {
			send(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "call-" + call, "type": "function", "function": map[string]any{"name": call, "arguments": args}}}}, nil)
			send(map[string]any{}, "tool_calls")
		} else {
			send(map[string]any{"role": "assistant", "content": reply}, nil)
			send(map[string]any{}, "stop")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

// The coordinator works with the real Rust Bridge and Go daemon: team tools
// run without asking the user, a handoff returns a receipt whose turn is the
// task's answer, a long answer is kept whole, every request runs in its own
// conversation, and a write to the granted file waits for the user's
// approval. Set DEERFLOW_TEST_BRIDGE and DEERFLOW_TEST_GO_DAEMON.
func TestNativeTeamIntegration(t *testing.T) {
	testNativeTeam(t, false)
}

func TestNativeTeamGatewayIntegration(t *testing.T) {
	testNativeTeam(t, true)
}

func testNativeTeam(t *testing.T, gateway bool) {
	t.Helper()
	bridge, daemon := os.Getenv("DEERFLOW_TEST_BRIDGE"), os.Getenv("DEERFLOW_TEST_GO_DAEMON")
	if bridge == "" || daemon == "" || testing.Short() {
		t.Skip("set DEERFLOW_TEST_BRIDGE and DEERFLOW_TEST_GO_DAEMON")
	}
	final := "Final: Paris. " + strings.Repeat("核实依据。", 1000) // longer than a receipt excerpt
	model := nativeModel(t, final)
	t.Cleanup(model.Close)

	dir := t.TempDir()
	ws, runtimeDir, dataDir := filepath.Join(dir, "ws"), filepath.Join(dir, "runtime"), filepath.Join(dir, "data")
	for _, d := range []string{ws, runtimeDir, dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemonConfig := filepath.Join(dir, "config.yaml")
	yaml := "config_version: eino-harness-v1\nlocal_acp:\n  permission_mode: dangerous\n  session_cleanup_enabled: false\n" +
		"models:\n  - name: fixture\n    provider: openai\n    model: fixture\n    api_key: fixture-only-key\n    base_url: " + model.URL + "/v1\n    context_window: 131072\n" +
		"default_model: fixture\nsubagents:\n  enabled: false\nskills:\n  enabled: false\nsummarization:\n  enabled: false\nmemory:\n  enabled: false\n"
	if err := os.WriteFile(daemonConfig, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if packaged := os.Getenv("DEERFLOW_TEST_TEAM_MCP"); packaged != "" {
		self = packaged
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Database: filepath.Join(dir, "team#native.sqlite3"), MaxActive: 4, MCPCommand: self, Profiles: map[string]config.Profile{
		"member": {Name: "member", Bridge: bridge, Daemon: daemon, Config: daemonConfig, RuntimeDir: runtimeDir, DataDir: dataDir, Workspace: ws, Permission: config.PermissionAsk, StartTimeoutSeconds: 90},
	}}
	t.Cleanup(func() {
		stop := exec.Command(bridge, "--stop-daemon", "--config", daemonConfig, "--runtime-dir", runtimeDir)
		_ = stop.Run()
	})
	st, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	tm, err := st.CreateTeam(ctx, "native", "Native", "Answer with checked facts", []store.NewMember{{Name: "A", Profile: "member"}, {Name: "B", Profile: "member"}, {Name: "C", Profile: "member"}})
	if err != nil {
		t.Fatal(err)
	}
	dial := service.BridgeDialer(cfg)
	var crashBridge func()
	if gateway {
		dial, crashBridge = nativeGateway(t, cfg)
	}
	lost, messageID := nativeUnconfirmedCancellation(t, cfg, st, tm.ID, dial)
	logs := &lockedBuffer{}
	// serve starts a coordinator; its result stops it the way the first
	// interrupt does, which lets started runs finish.
	serve := func() func() {
		s := service.New(cfg, st, dial, slog.New(slog.NewTextHandler(logs, nil)))
		s.Tick, s.Poll = 50*time.Millisecond, 50*time.Millisecond
		stop, stopNow := context.WithCancel(ctx)
		halt, haltNow := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { _ = s.Serve(stop, halt); close(done) }()
		t.Cleanup(func() { stopNow(); haltNow(); <-done })
		return func() {
			stopNow()
			select {
			case <-done:
			case <-time.After(60 * time.Second):
				t.Fatal("the coordinator did not stop")
			}
		}
	}
	stopServe := serve()

	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(90 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				jobs, _ := st.Jobs(ctx, tm.ID)
				for _, j := range jobs {
					t.Logf("job %s %s → %s %s %q", j.ID[:8], j.Kind, j.MemberID[:8], j.Status, j.Error)
				}
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}

	until("the cancelled submission's original outcome", func() bool {
		j, err := st.Job(ctx, lost.ID)
		return err == nil && team.Terminal(j.Status)
	})
	if j, err := st.Job(ctx, lost.ID); err != nil || j.Status != team.StatusCompleted || j.MessageID != messageID || !j.ToolsUsed || result(j) != "Recovered native answer." {
		t.Fatalf("reconciled status=%s message=%q tools=%t result=%q err=%v", j.Status, j.MessageID, j.ToolsUsed, result(j), err)
	}
	if data, err := os.ReadFile(filepath.Join(ws, "admitted-once.txt")); err != nil || string(data) != "durable effect" {
		t.Fatalf("unconfirmed write not retained: %q %v", data, err)
	}

	// A delegates to B through the team tool, which needs no approval.
	root, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "native-handoff", RequestKey: "handoff", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	var task team.Task
	until("the handoff task", func() bool {
		task, _ = st.Task(ctx, root.ID)
		return task.Status != team.StatusRunning
	})
	if task.Status != team.StatusCompleted || task.Answer.Kind != team.KindReceipt {
		t.Fatalf("handoff task = %s, answer %+v", task.Status, task.Answer)
	}
	if answer, _ := st.Output(ctx, task.Answer.ID); answer != final {
		t.Fatalf("answer has %d of %d bytes", len(answer), len(final))
	}
	events, _ := st.Events(ctx, tm.ID, root.ID, 0, 500)
	for _, e := range events {
		if e.Status == team.StatusWaitingInput {
			t.Fatalf("job %s waited for approval of a team tool", e.JobID)
		}
	}

	nested, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "native-nested", RequestKey: "nested", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	until("the nested handoff", func() bool {
		task, err = st.Task(ctx, nested.ID)
		return err == nil && task.Status != team.StatusRunning
	})
	if task.Status != team.StatusCompleted || task.Jobs != 5 || task.Answer == nil || result(*task.Answer) != "A accepted 42." {
		t.Fatalf("nested status=%s jobs=%d answer=%+v", task.Status, task.Jobs, task.Answer)
	}

	// A write to the granted file asks the user.
	approvedKey, err := team.ArtifactKey(ws, "approved.txt")
	if err != nil {
		t.Fatal(err)
	}
	write, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "native-write", RequestKey: "write", Access: "edit", Target: "approved.txt", WriteKey: approvedKey})
	if err != nil {
		t.Fatal(err)
	}
	until("the write approval", func() bool {
		j, _ := st.Job(ctx, write.ID)
		return j.Status == team.StatusWaitingInput && strings.Contains(j.Permission, "write_file")
	})
	if gateway {
		// A completely independent Bridge process opens a second SSE
		// connection while A has an outstanding daemon -> client request.
		probeCtx, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		probe, err := dial(probeCtx, cfg.Profiles["member"])
		if err != nil {
			t.Fatal(err)
		}
		defer probe.Close()
		sid, err := probe.NewSession(probeCtx, ws, nil)
		if err != nil {
			t.Fatal(err)
		}
		pending, _ := st.Job(ctx, write.ID)
		if sid == pending.SessionID {
			t.Fatal("independent sessions shared an ID")
		}
		msg, err := probe.Prompt(probeCtx, sid, "independent probe", "probe")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := probe.LookupPrompt(probeCtx, sid, "probe"); err != nil || got != msg {
			t.Fatalf("probe admission %q: %v", got, err)
		}
		until("the independent session to finish", func() bool {
			e, err := probe.Execution(probeCtx, sid, acp.RunID(msg))
			return err == nil && e.Status == "completed"
		})
		if err = probe.CloseSession(probeCtx, sid); err != nil {
			t.Fatal(err)
		}
		probe.Close()
		if current, _ := st.Job(ctx, write.ID); current.Status != team.StatusWaitingInput || current.ApprovalVersion != pending.ApprovalVersion {
			t.Fatalf("second connection displaced pending approval: %+v", current)
		}
	}
	pending, _ := st.Job(ctx, write.ID)
	if _, err = st.Decide(ctx, write.ID, "allow_once", pending.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	until("the approved write", func() bool {
		j, _ := st.Job(ctx, write.ID)
		return team.Terminal(j.Status)
	})
	if j, _ := st.Job(ctx, write.ID); j.Status != team.StatusCompleted {
		t.Fatalf("write job = %s %q", j.Status, j.Error)
	}
	if data, err := os.ReadFile(filepath.Join(ws, "approved.txt")); err != nil || string(data) != "approved" {
		t.Fatalf("approved file = %q, %v", data, err)
	}
	// Each child uses a fresh conversation. Each returning receipt continues
	// its original requester's context, even three levels deep.
	isolated := nested
	if task.Answer == nil || len(task.Receipts) != 2 || task.Policy.Evidence != "" {
		t.Fatalf("isolated task: %+v", task)
	}
	jobs, _ := st.Jobs(ctx, tm.ID)
	sessions := map[string]string{}
	for _, j := range jobs {
		if j.Root != isolated.ID {
			continue
		}
		if strings.Contains(j.Input, "native-handoff") || j.ScopeID == "" || j.SessionID == "" {
			t.Fatal("isolated input or scope leaked")
		}
		if prior, ok := sessions[j.ScopeID]; ok && prior != j.SessionID {
			t.Fatal("receipt lost its conversation")
		}
		sessions[j.ScopeID] = j.SessionID
	}
	earlierWrite, err := st.Job(ctx, write.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, sid := range sessions {
		if seen[sid] {
			t.Fatal("two requests shared a review conversation")
		}
		seen[sid] = true
	}
	if len(sessions) != 3 || sessions[isolated.ID] == earlierWrite.SessionID {
		t.Fatalf("isolated conversations %+v", sessions)
	}
	artifact, err := team.ArtifactKey(ws, "report.txt")
	if err != nil {
		t.Fatal(err)
	}
	ro, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "managed-write", RequestKey: "readonly", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	until("read-only write denied", func() bool { j, _ := st.Job(ctx, ro.ID); return team.Terminal(j.Status) })
	if _, err = os.Stat(filepath.Join(ws, "report.txt")); !os.IsNotExist(err) {
		t.Fatalf("review changed artifact: %v", err)
	}
	edit, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "managed-write", RequestKey: "edit", Access: "edit", Target: "report.txt", WriteKey: artifact})
	if err != nil {
		t.Fatal(err)
	}
	until("single-artifact write approval", func() bool { edit, _ = st.Job(ctx, edit.ID); return edit.Status == team.StatusWaitingInput })
	if _, err = st.Decide(ctx, edit.ID, "allow_once", edit.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	until("managed write", func() bool { j, _ := st.Job(ctx, edit.ID); return team.Terminal(j.Status) })
	if data, err := os.ReadFile(filepath.Join(ws, "report.txt")); err != nil || string(data) != "reviewed" {
		t.Fatalf("managed artifact %q: %v", data, err)
	}
	racingKey, err := team.ArtifactKey(ws, "racing.txt")
	if err != nil {
		t.Fatal(err)
	}
	racing, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "version-race", RequestKey: "version", Access: "edit", Target: "racing.txt", WriteKey: racingKey})
	if err != nil {
		t.Fatal(err)
	}
	until("approval for the original artifact version", func() bool { racing, _ = st.Job(ctx, racing.ID); return racing.Status == team.StatusWaitingInput })
	if err = os.WriteFile(filepath.Join(ws, "racing.txt"), []byte("newer revision"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = st.Decide(ctx, racing.ID, "allow_once", racing.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	until("version-checked action", func() bool { j, _ := st.Job(ctx, racing.ID); return team.Terminal(j.Status) })
	if data, err := os.ReadFile(filepath.Join(ws, "racing.txt")); err != nil || string(data) != "newer revision" {
		t.Fatalf("approval overwrote newer artifact: %q %v", data, err)
	}

	// Stopping the coordinator while a run waits for approval stops that run
	// at its tool boundary. The next coordinator attaches a new team tool
	// server process, and the daemon resumes the run on it.
	restartKey, err := team.ArtifactKey(ws, "restarted.txt")
	if err != nil {
		t.Fatal(err)
	}
	restart, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "restart-write", RequestKey: "restart", Access: "edit", Target: "restarted.txt", WriteKey: restartKey})
	if err != nil {
		t.Fatal(err)
	}
	until("the approval before the restart", func() bool { restart, _ = st.Job(ctx, restart.ID); return restart.Status == team.StatusWaitingInput })
	before := restart.ApprovalVersion
	stopServe()
	serve()
	until("the approval after the restart", func() bool {
		restart, _ = st.Job(ctx, restart.ID)
		return restart.Status == team.StatusWaitingInput && restart.ApprovalVersion > before || team.Terminal(restart.Status)
	})
	if restart.Status != team.StatusWaitingInput {
		t.Fatalf("restarted run = %s %q", restart.Status, restart.Error)
	}
	if gateway {
		// A killed Bridge cannot send DELETE. The gateway must release
		// only its transport and let this same run ask again.
		previous := restart
		crashBridge()
		until("the approval after loss of the remote Bridge", func() bool {
			restart, _ = st.Job(ctx, previous.ID)
			return restart.ApprovalVersion > previous.ApprovalVersion || team.Terminal(restart.Status)
		})
		if restart.Status != team.StatusWaitingInput || restart.RunID != previous.RunID || restart.SessionID != previous.SessionID {
			t.Fatalf("crash recovery changed the execution: %+v", restart)
		}
		if _, err = st.Decide(ctx, restart.ID, "allow_once", previous.ApprovalVersion); err == nil {
			t.Fatal("a decision for the disconnected Bridge was accepted")
		}
	}
	if _, err = st.Decide(ctx, restart.ID, "allow_once", restart.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	until("the resumed write", func() bool { restart, _ = st.Job(ctx, restart.ID); return team.Terminal(restart.Status) })
	if restart.Status != team.StatusCompleted || result(restart) != "Written after restart." {
		t.Fatalf("resumed run = %s %q %q", restart.Status, result(restart), restart.Error)
	}
	if data, err := os.ReadFile(filepath.Join(ws, "restarted.txt")); err != nil || string(data) != "after restart" {
		t.Fatalf("restarted file = %q, %v", data, err)
	}
}

func nativeGateway(t *testing.T, cfg *config.Config) (service.Dialer, func()) {
	t.Helper()
	p := cfg.Profiles["member"]
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	const variable = "DEERFLOW_TEAM_GATEWAY_TEST_TOKEN"
	token := rand.Text() + rand.Text()
	args := []string{"--gateway", "--gateway-multi-session", "--listen", addr, "--workspace", p.Workspace, "--config", p.Config, "--runtime-dir", p.RuntimeDir, "--data-dir", p.DataDir, "--daemon", p.Daemon, "--mcp-allow-command", cfg.MCPCommand, "--token-env", variable}
	cmd := exec.Command(p.Bridge, args...)
	cmd.Env = append(os.Environ(), variable+"="+token)
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	url := "http://" + addr + "/acp"
	probe := http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(60 * time.Second); ; {
		res, err := probe.Get(url)
		if err == nil {
			res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unauthenticated gateway: %s", res.Status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway readiness: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	wrong, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrong.Header.Set("Authorization", "Bearer "+rand.Text()+rand.Text())
	res, err := probe.Do(wrong)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("incorrect token accepted: %s", res.Status)
	}
	var latest atomic.Pointer[os.Process]
	dial := func(ctx context.Context, p config.Profile) (*acp.Client, error) {
		ctx, cancel := context.WithTimeout(ctx, p.StartTimeout())
		defer cancel()
		clientCmd := exec.Command(p.Bridge, "--remote", url, "--protocol", "v2", "--token-env", variable)
		clientCmd.Dir = p.Workspace
		clientCmd.Env = append(os.Environ(), variable+"="+token)
		client, err := acp.StartCommand(ctx, clientCmd)
		if err != nil {
			return nil, err
		}
		latest.Store(clientCmd.Process)
		return client, nil
	}
	return dial, func() {
		t.Helper()
		if err := latest.Load().Kill(); err != nil {
			t.Fatal(err)
		}
	}
}

// Leave SQLite between Freeze and Admitted, after the native daemon has
// committed a tool call and the final answer. Then cancel before serve starts.
func nativeUnconfirmedCancellation(t *testing.T, cfg *config.Config, st *store.Store, teamID string, dial service.Dialer) (team.Job, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	profile := cfg.Profiles["member"]
	client, err := dial(ctx, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	j, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: teamID, Member: "C", Text: "Read the team context", RequestKey: "lost", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	servers := []acp.MCPServer{{Name: "agent-team", Command: cfg.MCPCommand, Args: []string{"mcp", "--db", cfg.Database, "--team", teamID, "--member", j.MemberID, "--scope", j.ID}}}
	sid, err := client.NewSession(ctx, profile.Workspace, servers)
	if err != nil {
		t.Fatal(err)
	}
	if err = client.SetTeamApproval(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if j, err = st.Freeze(ctx, j.ID, sid, "native-lost-admission"); err != nil {
		t.Fatal(err)
	}
	if id, err := client.LookupPrompt(ctx, sid, j.ID); id != "" || err != nil {
		t.Fatalf("unsubmitted key: %q, %v", id, err)
	}
	turn, err := client.Track(sid)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Untrack(sid, turn)
	messageID, err := client.Prompt(ctx, sid, j.Input, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	for {
		if req := turn.Permission(); req != nil {
			if (!strings.Contains(req.Title, "read_team_context") && req.Title != "write_file") || !req.Select(req.Option("allow_once")) {
				t.Fatalf("unexpected test permission %s", req.Title)
			}
			turn.Resolve(req)
		}
		if idle := turn.Idle(); idle != nil {
			if idle.StopReason != "end_turn" {
				t.Fatalf("native fixture ended: %+v", idle)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-turn.Changed():
		}
	}
	if err = client.CloseSession(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if _, err = st.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	return j, messageID
}

// TestNativeTeamRemoteHTTPMCPIntegration verifies native remote profiles
// (`remote_url` + `token_env`) talking to a real Rust Bridge `--gateway
// --gateway-multi-session --mcp-allow-url-prefix <mcp_url>` fronting a real Go
// daemon, using the default BridgeDialer and embedded Streamable HTTP MCP.
func TestNativeTeamRemoteHTTPMCPIntegration(t *testing.T) {
	bridge, daemon := os.Getenv("DEERFLOW_TEST_BRIDGE"), os.Getenv("DEERFLOW_TEST_GO_DAEMON")
	if bridge == "" || daemon == "" || testing.Short() {
		t.Skip("set DEERFLOW_TEST_BRIDGE and DEERFLOW_TEST_GO_DAEMON")
	}
	final := "Paris-Remote-" + strings.Repeat("证据。", 1000) // triggers truncation + read_team_result
	model := nativeModel(t, final)
	t.Cleanup(model.Close)

	dir := t.TempDir()
	ws, runtimeDir, dataDir := filepath.Join(dir, "ws"), filepath.Join(dir, "runtime"), filepath.Join(dir, "data")
	for _, d := range []string{ws, runtimeDir, dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemonConfig := filepath.Join(dir, "config.yaml")
	yaml := "config_version: eino-harness-v1\nlocal_acp:\n  permission_mode: dangerous\n  session_cleanup_enabled: false\n" +
		"models:\n  - name: fixture\n    provider: openai\n    model: fixture\n    api_key: fixture-only-key\n    base_url: " + model.URL + "/v1\n    context_window: 131072\n" +
		"default_model: fixture\nsubagents:\n  enabled: false\nskills:\n  enabled: false\nsummarization:\n  enabled: false\nmemory:\n  enabled: false\n"
	if err := os.WriteFile(daemonConfig, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	reserveAddr := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		_ = l.Close()
		return addr
	}
	mcpAddr := reserveAddr()
	mcpURL := "http://" + mcpAddr + "/mcp"
	gwAddr := reserveAddr()
	gwURL := "http://" + gwAddr + "/acp"

	const tokenEnv = "DEERFLOW_TEAM_REMOTE_HTTP_MCP_TOKEN"
	token := rand.Text() + rand.Text()
	t.Setenv(tokenEnv, token)

	gwArgs := []string{
		"--gateway", "--gateway-multi-session",
		"--listen", gwAddr,
		"--workspace", ws,
		"--config", daemonConfig,
		"--runtime-dir", runtimeDir,
		"--data-dir", dataDir,
		"--daemon", daemon,
		"--mcp-allow-url-prefix", mcpURL,
		"--token-env", tokenEnv,
	}
	gwCmd := exec.Command(bridge, gwArgs...)
	gwCmd.Env = append(os.Environ(), tokenEnv+"="+token)
	if err := gwCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = gwCmd.Process.Kill()
		_ = gwCmd.Wait()
		_ = exec.Command(bridge, "--stop-daemon", "--config", daemonConfig, "--runtime-dir", runtimeDir).Run()
	})
	probe := http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(60 * time.Second); ; {
		res, err := probe.Get(gwURL)
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusUnauthorized {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote gateway did not become ready at %s", gwURL)
		}
		time.Sleep(100 * time.Millisecond)
	}

	tomlPath := filepath.Join(dir, "agent-team.toml")
	tomlBody := fmt.Sprintf(`database = %q
max_active = 4
mcp_listen = %q
mcp_url = %q

[profiles.remote]
description = "Remote gateway member"
bridge = %q
remote_url = %q
token_env = %q
permission = "deny"
start_timeout_seconds = 90
`, filepath.Join(dir, "team-remote.sqlite3"), mcpAddr, mcpURL, bridge, gwURL, tokenEnv)
	if err := os.WriteFile(tomlPath, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(tomlPath)
	if err != nil {
		t.Fatalf("config.Load remote: %v", err)
	}
	st, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	tm, err := st.CreateTeam(ctx, "remote-native", "RemoteNative", "Collaborate over HTTP MCP", []store.NewMember{
		{Name: "A", Profile: "remote"},
		{Name: "B", Profile: "remote"},
	})
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	s := service.New(cfg, st, nil, slog.New(slog.NewTextHandler(logs, nil)))
	s.Tick, s.Poll = 50*time.Millisecond, 50*time.Millisecond
	stop, stopNow := context.WithCancel(ctx)
	halt, haltNow := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = s.Serve(stop, halt); close(done) }()
	t.Cleanup(func() { stopNow(); haltNow(); <-done })

	req, _, err := st.Enqueue(ctx, store.EnqueueRequest{
		TeamID: tm.ID, Member: "A", Text: "native-remote-handoff", RequestKey: "remote-1", Access: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	var task team.Task
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		task, err = st.Task(ctx, req.ID)
		if err == nil && task.Status != team.StatusRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for remote task; status=%s logs:\n%s", task.Status, logs.String())
		}
	}
	if task.Status != team.StatusCompleted || task.Answer == nil {
		t.Fatalf("remote task = %s, answer=%+v, blocked=%+v\nlogs:\n%s", task.Status, task.Answer, task.Blocked, logs.String())
	}
	answer, err := st.Output(ctx, task.Answer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if answer != "Remote verified: "+final {
		t.Fatalf("remote answer = %q, want %q", answer, "Remote verified: "+final)
	}

	// The desktop changes only the profile permission while serve is running.
	// Use the composer entry point without a file grant or a local workspace.
	updated := strings.Replace(tomlBody, `permission = "deny"`, `permission = "allow_always"`, 1)
	if err := os.WriteFile(tomlPath, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := st.Collaborate(ctx, tm.ID, "", "remote-files", store.CollaborationRequest{
		Body: "gateway-files", MemberIDs: []string{req.MemberID},
	}, cfg.GrantKey)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		task, err = st.Task(ctx, root)
		if err != nil || task.Status != team.StatusRunning || time.Now().After(deadline) {
			break
		}
	}
	if err != nil || task.Status != team.StatusCompleted || task.Policy.Access != "tools" {
		t.Fatalf("gateway file task = %+v, %v\n%s", task, err, logs.String())
	}
	if data, err := os.ReadFile(filepath.Join(ws, "reports", "result.txt")); err != nil || string(data) != "edited" {
		t.Fatalf("gateway workspace result = %q, %v\n%s", data, err, logs.String())
	}
	events, err := st.Events(ctx, tm.ID, root, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var approved []string
	for _, event := range events {
		if event.Kind == "allow_always" {
			approved = append(approved, event.Status)
		}
	}
	owner, err := st.Job(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	// The older gateway's dangerous policy handles task notes locally.
	want := "write_file,edit_file,task_note"
	if owner.ToolMode == "ask" {
		want = "write_file,edit_file"
	}
	if strings.Join(approved, ",") != want {
		t.Fatalf("gateway approvals = %v", approved)
	}
	t.Logf("gateway approval mode %s, audited calls %v", owner.ToolMode, approved)
}
