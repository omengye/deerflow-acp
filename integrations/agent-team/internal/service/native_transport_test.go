package service_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// Match a response to its JSON-RPC method without inspecting prompt contents.
type methodTracker struct {
	io.WriteCloser
	methods sync.Map
	prompts *atomic.Int32
}

func (w *methodTracker) Write(data []byte) (int, error) {
	var msg struct {
		ID     json.RawMessage
		Method string
	}
	if json.Unmarshal(data, &msg) == nil && len(msg.ID) > 0 && msg.Method != "" {
		w.methods.Store(string(msg.ID), msg.Method)
		if msg.Method == "session/prompt" {
			w.prompts.Add(1)
		}
	}
	return w.WriteCloser.Write(data)
}

func TestNativeTeamTransportBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		invalid      bool
	}{
		{"bind-lost", "_deerflow/team/bind", false},
		{"prompt-lost", "session/prompt", false},
		{"unknown-execution", "session/prompt", false},
		{"before-checkpoint", "session/prompt", false},
		{"message-id-missing", "session/prompt", false},
		{"mode-changed", "_deerflow/team/resolve", true},
		{"digest-changed", "_deerflow/team/bind", true},
		{"scope-missing", "_deerflow/team/capabilities", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, st := nativeFixture(t, "ok", "")
			p := cfg.Profiles["member"]
			p.Permission = config.PermissionAlways
			cfg.Profiles[p.Name] = p
			var injected, unknown atomic.Bool
			var prompts atomic.Int32
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			var children sync.WaitGroup
			dial := func(c context.Context, p config.Profile) (*acp.Client, error) {
				cmd := exec.CommandContext(ctx, p.Bridge, p.BridgeArgs(cfg.MCPCommand, "")...)
				cmd.Dir = filepath.Dir(p.Config)
				w, err := cmd.StdinPipe()
				if err != nil {
					return nil, err
				}
				r, err := cmd.StdoutPipe()
				if err != nil {
					w.Close()
					return nil, err
				}
				if err = cmd.Start(); err != nil {
					w.Close()
					r.Close()
					return nil, err
				}
				writer := &methodTracker{WriteCloser: w, prompts: &prompts}
				input, out := io.Pipe()
				children.Add(1)
				go func() {
					defer children.Done()
					defer func() { out.Close(); w.Close(); r.Close(); _ = cmd.Wait() }()
					lines := bufio.NewReader(r)
					awaitCheckpoint := false
					for {
						raw, err := lines.ReadBytes('\n')
						if err != nil {
							return
						}
						var msg struct {
							ID     json.RawMessage
							Method string
							Result map[string]any
						}
						if err := json.Unmarshal(raw, &msg); err != nil {
							return
						}
						if awaitCheckpoint && msg.Method == "session/request_permission" {
							return
						}
						if msg.Method == "" && len(msg.ID) > 0 {
							name, _ := writer.methods.LoadAndDelete(string(msg.ID))
							if tc.name == "unknown-execution" && name == acp.ExecutionGetMethod && msg.Result != nil && injected.Load() {
								msg.Result["status"] = "needs_reconciliation"
								msg.Result["blockedReason"] = "fixture could not verify the last effect"
								altered, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": msg.Result})
								raw = append(altered, '\n')
								unknown.Store(true)
							}
							if name == tc.method && msg.Result != nil && injected.CompareAndSwap(false, true) {
								switch tc.name {
								case "bind-lost", "before-checkpoint":
									return
								case "prompt-lost", "unknown-execution":
									// Suppress the admission reply, then disconnect at the first persisted tool boundary.
									awaitCheckpoint = true
									continue
								case "message-id-missing":
									delete(msg.Result, "messageId")
								case "mode-changed":
									items, _ := msg.Result["items"].([]any)
									if len(items) != 1 {
										return
									}
									item, _ := items[0].(map[string]any)
									effective, _ := item["effectiveConfig"].(map[string]any)
									if effective == nil {
										return
									}
									effective["approvalMode"] = "team_controlled"
								case "digest-changed":
									msg.Result["planDigest"] = "wrong"
								case "scope-missing":
									msg.Result["supportedScopes"] = []string{"readWorkspace"}
								}
								altered, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": msg.Result})
								raw = append(altered, '\n')
							}
						}
						if _, err = out.Write(raw); err != nil {
							return
						}
					}
				}()
				return acp.Connect(c, input, writer)
			}
			tm, err := st.CreateTeam(ctx, "wire", "Transport", "", []store.NewMember{{Name: "A", Profile: p.Name, Permission: config.PermissionAlways}})
			if err != nil {
				t.Fatal(err)
			}
			members, err := st.Members(ctx, tm.ID)
			if err != nil {
				t.Fatal(err)
			}
			id := members[0].ID
			input := store.RunInput{MemberIDs: []string{id}, Grants: []team.Grant{{MemberID: id, WriteFiles: []string{"restarted.txt"}}}}
			job, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: id, Text: "restart-write", RequestKey: tc.name, Access: "review", Input: input})
			if err != nil {
				t.Fatal(err)
			}
			srv := service.New(cfg, st, dial, nil)
			srv.Tick, srv.Poll, srv.ExecPoll, srv.RetryBackoff = 40*time.Millisecond, 40*time.Millisecond, 120*time.Millisecond, 250*time.Millisecond
			done := make(chan error, 1)
			go func() { done <- srv.Run(ctx) }()
			defer func() { cancel(); <-done; children.Wait() }()
			var j team.Job
			for {
				j, err = st.Job(ctx, job.ID)
				if err != nil {
					t.Fatalf("run %v", err)
				}
				if j.Status == team.StatusBlocked || team.Terminal(j.Status) {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatalf("timeout: %s %s", j.Status, j.Error)
				case <-time.After(80 * time.Millisecond):
				}
			}
			if !injected.Load() {
				t.Fatal("fault injection missed")
			}
			contents, e := os.ReadFile(filepath.Join(p.Workspace, "restarted.txt"))
			db := readOnlyDatabase(t, filepath.Join(p.DataDir, "harness.db"))
			var sessions, inputs, effects int
			if err := db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM harness_sessions),(SELECT count(*) FROM harness_inputs),(SELECT count(*) FROM harness_tool_receipts WHERE state='completed')").Scan(&sessions, &inputs, &effects); err != nil {
				t.Fatal(err)
			}
			t.Logf("status=%s prompts=%d sessions=%d inputs=%d receipts=%d", j.Status, prompts.Load(), sessions, inputs, effects)
			if tc.name == "unknown-execution" {
				var leases int
				local := readOnlyDatabase(t, cfg.Database)
				if err := local.QueryRow("SELECT count(*) FROM workspace_leases WHERE job_id=?", j.ID).Scan(&leases); err != nil || leases != 1 || !unknown.Load() || j.Status != team.StatusBlocked || prompts.Load() != 1 || sessions != 1 || inputs != 1 || effects != 0 || !os.IsNotExist(e) {
					t.Fatalf("unverified execution: %s leases=%d err=%v", j.Status, leases, err)
				}
				t.Log("unconfirmed effect kept the writer lease")
			} else if tc.invalid {
				if tc.name == "digest-changed" && (sessions != 0 || j.Status != team.StatusFailed) {
					t.Fatalf("invalid binding not safely discarded: sessions=%d status=%s error=%s", sessions, j.Status, j.Error)
				}
				if j.Status != team.StatusFailed && j.Status != team.StatusBlocked || prompts.Load() != 0 || inputs != 0 || effects != 0 || !os.IsNotExist(e) || strings.Contains(j.Error, "重试") {
					t.Fatalf("invalid selection ran %s %s", j.Status, j.Error)
				}
			} else if j.Status != team.StatusCompleted || prompts.Load() != 1 || sessions != 1 || inputs != 1 || effects != 1 || e != nil || string(contents) != "after restart" {
				t.Fatalf("bad recovery %s %s %v", j.Status, j.Error, e)
			}
		})
	}
}
