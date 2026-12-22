//go:build desktop_integration

package service_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// A Linux guest starts its own daemon, model, gateway and disposable workspace.
// WSL NAT forwards localhost from Windows to the guest only. For MCP callbacks
// we pair a second authenticated, loopback-only stream in the other direction.
// The relay transports bytes, it does not implement ACP, MCP or tool policies.
type guestEvent struct{ Kind, Addr, Value string }

const fixtureToken = "DEERFLOW_TEST_GUEST_TOKEN"

func pairLoopbacks(a, b net.Conn) {
	defer a.Close()
	defer b.Close()
	go func() { _, _ = io.Copy(a, b); _ = a.Close() }()
	_, _ = io.Copy(b, a)
}
func localAddress(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestDesktopGatewayNode(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv("DEERFLOW_FIXTURE_NODE") != "1" {
		t.Skip("started by the isolated WSL client")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	input := bufio.NewScanner(os.Stdin)
	if !input.Scan() || len(input.Text()) < 32 {
		t.Fatal("missing test token")
	}
	token := input.Text()
	var lock sync.Mutex
	emit := func(kind, addr, value string) {
		lock.Lock()
		defer lock.Unlock()
		_ = json.NewEncoder(os.Stdout).Encode(guestEvent{kind, addr, value})
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					return
				}
				defer l.Close()
				_ = l.SetDeadline(time.Now().Add(30 * time.Second))
				challenge := rand.Text()
				emit("callback", l.Addr().String(), challenge)
				upstream, err := l.Accept()
				if err != nil {
					return
				}
				defer upstream.Close()
				buf := make([]byte, len(token+challenge))
				_ = upstream.SetReadDeadline(time.Now().Add(10 * time.Second))
				if _, err = io.ReadFull(upstream, buf); err != nil || string(buf) != token+challenge {
					return
				}
				_ = upstream.SetReadDeadline(time.Time{})
				pairLoopbacks(c, upstream)
			}(c)
		}
	}()
	cfg, _ := nativeFixture(t, "Written after restart.", `  custom_agents:
    developer:
      description: Edit the authorized report
      usage: team_only
      system_prompt: Edit authorized files only
      tools: [read_file, str_replace]
      skills: []
    author:
      description: Write the approved file
      usage: team_only
      system_prompt: Write only the requested target
      tools: [read_file, write_file]
      skills: []
    reader:
      description: Independent review
      usage: team_only
      system_prompt: Check only the published change
      tools: [read_file]
      skills: []
`)
	p := cfg.Profiles["member"]
	addr := localAddress(t)
	mcp := "http://" + listener.Addr().String() + "/mcp"
	var gw *exec.Cmd
	stop := func() {
		if gw != nil {
			_ = gw.Process.Kill()
			_ = gw.Wait()
			gw = nil
		}
	}
	defer stop()
	start := func() {
		gw = exec.CommandContext(ctx, p.Bridge, "--gateway", "--gateway-multi-session", "--listen", addr, "--workspace", p.Workspace, "--config", p.Config, "--runtime-dir", p.RuntimeDir, "--data-dir", p.DataDir, "--daemon", p.Daemon, "--mcp-allow-url-prefix", mcp, "--token-env", fixtureToken)
		gw.Env = append(os.Environ(), fixtureToken+"="+token)
		if err := gw.Start(); err != nil {
			t.Fatal(err)
		}
		probe := http.Client{Timeout: time.Second}
		for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			r, err := probe.Get("http://" + addr + "/acp")
			if err == nil {
				r.Body.Close()
				if r.StatusCode == http.StatusUnauthorized {
					emit("ready", addr, mcp)
					return
				}
			}
		}
		t.Fatal("gateway startup timeout")
	}
	start()
	target := filepath.Join(p.Workspace, "restarted.txt")
	for input.Scan() {
		switch input.Text() {
		case "disconnect":
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatal("write before authorization")
			}
			stop()
			emit("offline", "", "")
		case "resume":
			start()
		case "change":
			raw, err := os.ReadFile(p.Config)
			if err != nil {
				t.Fatal(err)
			}
			next := []byte(strings.Replace(string(raw), "requested target", "approved files only", 1))
			if err = os.WriteFile(p.Config, next, 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, p.Bridge, "--manage", "--config", p.Config, "--runtime-dir", p.RuntimeDir)
			cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"operation":"roles.reload","expectedAppliedRevision":"%x","savedRevision":"%x"}`, sha256.Sum256(raw), sha256.Sum256(next)))
			out, err := cmd.Output()
			if err != nil || !strings.Contains(string(out), `"ok":true`) {
				t.Fatalf("role publication failed %v", err)
			}
			start()
		case "verify":
			b, err := os.ReadFile(target)
			if err != nil || string(b) != "after restart" {
				t.Fatalf("wrong guest write %v", err)
			}
			if err = os.Rename(target, target+".verified"); err != nil {
				t.Fatal(err)
			}
			emit("verified", "", "")
		case "finish":
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatal("write after changed role")
			}
			emit("done", "", "")
			return
		default:
			t.Fatal("invalid fixture command")
		}
	}
}

// Set DEERFLOW_TEST_WSL to the test distro and DEERFLOW_TEST_GUEST to a
// directory in that guest containing desktop-flow.test and the three binaries.
func TestDesktopGuestRecovery(t *testing.T) {
	distro, guest := os.Getenv("DEERFLOW_TEST_WSL"), os.Getenv("DEERFLOW_TEST_GUEST")
	if runtime.GOOS != "windows" || guest == "" || distro == "" {
		t.Skip("needs Windows and an isolated WSL fixture")
	}
	desktop, bridge, cli := os.Getenv("DEERFLOW_TEST_DESKTOP"), os.Getenv("DEERFLOW_TEST_BRIDGE"), os.Getenv("DEERFLOW_TEST_TEAM_MCP")
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Minute)
	defer cancel()
	token := rand.Text() + rand.Text()
	t.Setenv(fixtureToken, token)
	node := exec.CommandContext(ctx, "wsl.exe", "-d", distro, "--exec", "env", "DEERFLOW_FIXTURE_NODE=1", "DEERFLOW_TEST_BRIDGE="+guest+"/deerflow-acp", "DEERFLOW_TEST_TEAM_MCP="+guest+"/agent-team", "DEERFLOW_TEST_GO_DAEMON="+guest+"/deerflow-acpd", guest+"/desktop-flow.test", "-test.run=^TestDesktopGatewayNode$", "-test.timeout=9m")
	pipe, err := node.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := node.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = node.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { pipe.Close(); _ = node.Wait() }()
	_, _ = fmt.Fprintln(pipe, token)
	addr := localAddress(t)
	events := make(chan guestEvent, 8)
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			var msg guestEvent
			if json.Unmarshal(scanner.Bytes(), &msg) != nil {
				if strings.Contains(scanner.Text(), "FAIL") || strings.Contains(scanner.Text(), ".go:") {
					events <- guestEvent{"failed", "", scanner.Text()}
				}
				continue
			}
			if msg.Kind != "callback" {
				events <- msg
				continue
			}
			if !strings.HasPrefix(msg.Addr, "127.0.0.1:") {
				return
			}
			go func(m guestEvent) {
				var down net.Conn
				for n := 0; n < 20; n++ {
					conn, err := net.DialTimeout("tcp", m.Addr, 2*time.Second)
					if err == nil {
						down = conn
						break
					}
					time.Sleep(100 * time.Millisecond)
				}
				if down == nil {
					return
				}
				defer down.Close()
				upstream, err := net.DialTimeout("tcp", addr, 5*time.Second)
				if err != nil {
					return
				}
				if _, err := io.WriteString(down, token+m.Value); err != nil {
					upstream.Close()
					return
				}
				pairLoopbacks(down, upstream)
			}(msg)
		}
	}()
	exchange := func(command, want string) guestEvent {
		t.Helper()
		if command != "" {
			if _, err := fmt.Fprintln(pipe, command); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case event, open := <-events:
			if !open || event.Kind != want {
				t.Fatalf("expected %s, received %s %.240s", want, event.Kind, event.Value)
			}
			return event
		case <-time.After(75 * time.Second):
			t.Fatalf("waiting for %s", want)
		}
		return guestEvent{}
	}
	ready := exchange("", "ready")
	if !strings.HasPrefix(ready.Addr, "127.0.0.1:") || !strings.HasPrefix(ready.Value, "http://127.0.0.1:") {
		t.Fatal("non-loopback fixture")
	}
	root := t.TempDir()
	if err = os.WriteFile(filepath.Join(root, "isolated.fixture"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "agent-team.toml")
	local, _ := nativeFixture(t, "ok", `  custom_agents:
    reader:
      description: Read the report
      usage: team_only
      system_prompt: Inspect published files
      tools: [read_file]
      skills: []
    developer:
      description: Make changes
      usage: team_only
      system_prompt: Read and edit the requested file
      tools: [read_file, str_replace]
      skills: []
tools:
  - name: read_file
  - name: str_replace
`)
	writer := local.Profiles["member"]
	spec := fmt.Sprintf(`database = %q
mcp_command = %q
mcp_listen = %q
mcp_url = %q
[profiles.guest]
bridge = %q
remote_url = %q
token_env = %q
permission = "ask"
start_timeout_seconds = 60
`, filepath.Join(root, "team.db"), cli, addr, ready.Value, bridge, "http://"+ready.Addr+"/acp", fixtureToken)
	spec += fmt.Sprintf(`
[profiles.automatic]
bridge = %q
remote_url = %q
token_env = %q
permission = "allow_always"
start_timeout_seconds = 60
`, bridge, "http://"+ready.Addr+"/acp", fixtureToken)
	spec += fmt.Sprintf(`
[profiles.writer]
bridge = %q
daemon = %q
config = %q
runtime_dir = %q
data_dir = %q
workspace = %q
mcp_url = %q
permission = "ask"
start_timeout_seconds = 60
`, bridge, writer.Daemon, writer.Config, writer.RuntimeDir, writer.DataDir, writer.Workspace, "http://"+addr+"/mcp")
	if err = os.WriteFile(path, []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	u := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(cfg.Database)}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := func() func() {
		run, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		srv := service.New(cfg, st, nil, nil)
		srv.Tick, srv.Poll = 100*time.Millisecond, 100*time.Millisecond
		go func() { done <- srv.Run(run) }()
		return func() {
			stop()
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("coordinator %v", err)
			}
		}
	}
	stop := start()
	defer func() { stop() }()
	cmd := exec.CommandContext(ctx, desktop, "--ignored", "--nocapture", "desktop_gateway_recovery")
	cmd.Env = append(os.Environ(), "DEERFLOW_DESKTOP_FIXTURE="+root)
	output := make(chan string, 1)
	// The desktop may observe the final commit before the independent
	// database reader's next tick. Only a failed client can interrupt the
	// checks. Keep a successful exit until both runs are reconciled.
	failed := make(chan string, 1)
	go func() {
		b, err := cmd.CombinedOutput()
		log := fmt.Sprintf("%v %.2400s", err, b)
		if err != nil || !strings.Contains(string(b), "1 passed") {
			failed <- log
			return
		}
		output <- log
	}()
	for i := 0; i < 2; i++ {
		var job team.Job
		for job.ID == "" {
			b, err := os.ReadFile(filepath.Join(root, fmt.Sprintf("waiting-%d", i)))
			if err == nil && len(b) > 0 {
				job, err = st.Job(ctx, string(b))
				if err == nil {
					break
				}
			}
			select {
			case failure := <-failed:
				t.Fatal(failure)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
		if job.Status != team.StatusWaitingInput || job.RunID == "" {
			t.Fatalf("job before restart %s %s", job.Status, job.Error)
		}
		exchange("disconnect", "offline")
		stop()
		stop = func() {}
		op := "resume"
		if i == 1 {
			op = "change"
		}
		exchange(op, "ready")
		if err = os.WriteFile(filepath.Join(root, fmt.Sprintf("restarted-%d", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
		stop = start()
		var final team.Job
		for !team.Terminal(final.Status) {
			final, err = st.Job(ctx, job.ID)
			if err != nil || final.Status == team.StatusBlocked {
				t.Fatalf("recovery %v %s", err, final.Error)
			}
			if team.Terminal(final.Status) {
				break
			}
			select {
			case failure := <-failed:
				t.Fatal(failure)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
		if final.RunID != job.RunID || final.SessionID != job.SessionID {
			t.Fatal("different execution after reconnect")
		}
		var held, pending, grants, receipts int
		err = db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM workspace_leases),(SELECT count(*) FROM team_approvals WHERE state='waiting'),(SELECT count(*) FROM team_approvals WHERE job_id=? AND state='sending:allow_once'),(SELECT count(*) FROM job_tool_calls WHERE job_id=? AND receipt_state='completed' AND status='completed')`, job.ID, job.ID).Scan(&held, &pending, &grants, &receipts)
		t.Logf("case %d same run, status=%s grants=%d receipts=%d pending=%d leases=%d", i, final.Status, grants, receipts, pending, held)
		if err != nil || held != 0 || pending != 0 || grants != 1-i || receipts != 1-i {
			t.Fatalf("effect counts %v", err)
		}
		if i == 0 {
			if final.Status != team.StatusCompleted {
				t.Fatalf("write failed %s", final.Error)
			}
			exchange("verify", "verified")
		} else if final.Status != team.StatusFailed || !strings.Contains(final.Error, "role_changed") {
			t.Fatal("missing role change")
		}
	}
	select {
	case failure := <-failed:
		t.Fatal(failure)
	case out := <-output:
		t.Log(out)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err = os.Stat(filepath.Join(root, "restarted.txt")); !os.IsNotExist(err) {
		t.Fatal("local write")
	}
	verifyCrossNodeReview(t, ctx, st, cfg)
	exchange("finish", "done")
	for event := range events {
		if event.Kind == "failed" {
			t.Fatalf("guest verification %.250s", event.Value)
		}
	}
}

// The author and reviewer use different host filesystems. A successful
// reviewer must read the authorized result and cite the hash of the bytes.
func verifyCrossNodeReview(t *testing.T, ctx context.Context, st *store.Store, cfg *config.Config) {
	t.Helper()
	workspace := cfg.Profiles["writer"].Workspace
	if err := os.MkdirAll(filepath.Join(workspace, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	cli := func(input string, dst any, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, cfg.MCPCommand, append([]string{"--config", cfg.Path}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		b, err := cmd.Output()
		if err != nil {
			t.Fatalf("cross-node CLI %v %.320s", err, stderr.String())
		}
		if err = json.Unmarshal(b, dst); err != nil {
			t.Fatal(err)
		}
	}
	var roster struct {
		TeamID  string
		Members []team.Member
	}
	cli(`{"completionPolicy":"implementation_review","members":[{"name":"Developer","seat":"lead","slot":"developer","profile":"writer","role":"developer"},{"name":"Reviewer","profile":"guest","role":"reader","slot":"reviewer","seat":"reviewer","permission":"deny"}]}`, &roster, "team", "create", "--name", "Cross", "--request-id", "cross", "--members-json", "-", "--json")
	a, b := roster.Members[0].ID, roster.Members[1].ID
	for _, mode := range []string{"G07-path", "G07-bytes"} {
		path := filepath.Join(workspace, "docs/report.md")
		if err := os.WriteFile(path, []byte("total 41"), 0600); err != nil {
			t.Fatal(err)
		}
		input, _ := json.Marshal(store.CollaborationRequest{ExpectedTeamRevision: 1, MemberIDs: []string{a, b}, Body: mode, CompletionPolicy: "implementation_review"})
		var plan store.RunSummary
		cli(string(input), &plan, "task", "collaborate", "--request-id", mode, roster.TeamID)
		approved := false
		for {
			turns, err := st.Timeline(ctx, plan.Root)
			if err != nil || len(turns) != 1 {
				t.Fatalf("timeline %v", err)
			}
			turn := turns[0]
			for _, s := range turn.Steps {
				if s.Task == nil {
					continue
				}
				for _, j := range s.Task.Waiting {
					if j.MemberID != a || approved {
						t.Fatal("unrequested extra approval")
					}
					if _, err = st.Decide(ctx, j.ID, "allow_once", j.ApprovalVersion); err != nil {
						t.Fatal(err)
					}
					approved = true
				}
			}
			if turn.Status == "paused" || team.Terminal(turn.Status) || turn.Status == team.StatusBlocked {
				if !approved || len(turn.Steps) < 2 {
					t.Fatalf("%s: %s %s %+v", mode, turn.Status, turn.Note, turn.Missing)
				}
				source, review := turn.Steps[0], turn.Steps[1]
				if source.Effective == nil || review.Effective == nil || source.Effective.NodeID == review.Effective.NodeID || source.Effective.WorkspaceKey == review.Effective.WorkspaceKey || review.Status != team.StatusCompleted || review.Evidence == nil {
					t.Fatalf("%s: not an independent review, %s %s", mode, review.Status, review.Error)
				}
				v := review.Evidence.Verdict
				if mode == "G07-path" {
					if turn.Status != "paused" || v != nil || len(turn.Missing) == 0 {
						t.Fatalf("path was sufficient: %s %v", turn.Status, turn.Missing)
					}
				} else if turn.Status != team.StatusCompleted || v == nil || v.Verdict != "pass" || source.Artifact != v.Revision {
					t.Fatalf("bytes not accepted: %s %v %s", turn.Status, turn.Missing, turn.Note)
				}
				data, err := os.ReadFile(path)
				if err != nil || string(data) != "total 42" {
					t.Fatal("writer file mismatch")
				}
				t.Logf("%s different nodes, status=%s verdict=%t", mode, turn.Status, v != nil)
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(150 * time.Millisecond):
			}
		}
	}
}
