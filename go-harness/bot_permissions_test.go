package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	pr "github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func bindTestBotChannel(t *testing.T, c *Client, workspace, mode string, revision int64) (channels.Dispatch, channels.BotTarget) {
	t.Helper()
	ctx := t.Context()
	d := setupChannelCommandFixture(t, c, workspace)
	if _, err := c.channels.SetPermissions(ctx, d.Instance, d.Revision, mode); err != nil {
		t.Fatal(err)
	}
	d.Revision++
	_, err := c.service.Store.UpsertBotChannelBinding(ctx, hr.BotChannelBinding{Instance: d.Instance, Account: d.Account, Sender: d.Sender, Enabled: true}, revision)
	if err != nil {
		t.Fatal(err)
	}
	target, err := c.resolveBotChannelTarget(ctx, d.Instance, d.Account, d.Sender)
	if err != nil || !target.Bound {
		t.Fatal(target, err)
	}
	return d, target
}

// The engineFunc fixture omits the durable admission and resume checks. Use
// the production engine with only the model replaced by a loopback fixture.
func TestBotChannelDurableApprovalMatrix(t *testing.T) {
	runBotChannelMatrix(t, "")
}

func TestBuiltinEngineBotChannelMatrix(t *testing.T) {
	runBotChannelMatrix(t, EngineADK)
}

func runBotChannelMatrix(t *testing.T, engine string) {
	modes := []string{harness.ApprovalAsk, harness.ApprovalAuto, harness.ApprovalFullAccess}
	for i, bot := range modes {
		for j, channel := range modes {
			t.Run(bot+"/"+channel, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), testutil.IntegrationTimeout(45*time.Second))
				defer cancel()
				var calls atomic.Int32
				model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var request struct{ Stream bool }
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
						return
					}
					if calls.Add(1) == 1 {
						skillToolResponse(w, request.Stream, "read_file", `{"path":"note.txt"}`, "", "read")
					} else {
						skillToolResponse(w, request.Stream, "", "", "done")
					}
				}))
				defer model.Close()
				c, err := Open(ctx, Config{NewSessionEngine: engine, DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: model.URL + "/v1", DisableSubagents: true})
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				if !c.service.DurableExecutionsEnabled() {
					t.Fatal("no durable engine")
				}
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
				home, err := c.service.NewPersonalTopic(ctx, dir, bot, 0)
				if err != nil {
					t.Fatal(err)
				}
				id := home.MainSessionID
				d, target := bindTestBotChannel(t, c, dir, channel, home.Revision)
				if target.SessionID != id || target.Approval != bot {
					t.Fatal(target)
				}
				bridge := channels.WithBotBridge(channels.WithDispatch(ctx, d), target)
				out, err := c.channelRun(bridge, id, dir, "Read note.txt", channel, func(string) error { return nil })
				if err != nil || out.RunID == "" {
					t.Fatal(out, err)
				}
				cfg, err := c.channelExecutionConfig(bridge, id, out.RunID)
				if err != nil || cfg.ApprovalMode != modes[min(i, j)] || cfg.DesktopAuto || cfg.BotChannel == nil || cfg.BotChannel.SessionApproval != bot || !strings.HasPrefix(cfg.BotChannel.Scope, "channel:"+d.Instance+":") {
					t.Fatal("wrong effective permissions", cfg, err)
				}
				x, err := c.LoadSession(ctx, id, dir, false, nil)
				if err != nil || x.ApprovalMode != bot || x.BotChannel != nil || x.AutomationScope != "" {
					t.Fatal("topic settings changed", x, err)
				}
				state, err := c.Execution(ctx, id, out.RunID)
				if err != nil {
					t.Fatal(err)
				}
				if cfg.ApprovalMode == harness.ApprovalAsk {
					if state.Status != harness.ExecutionWaitingInput || !state.Resumable || calls.Load() != 1 {
						t.Fatal(state)
					}
					prompts := 0
					result, err := c.ResumeExecution(hr.WithWorkspaceApprovals(ctx), id, harness.ResumeExecutionRequest{RunID: state.RunID, ExpectedVersion: state.Version}, nil, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
						prompts++
						if p.CanRememberWorkspace || p.ToolName != "read_file" {
							t.Error("unexpected desktop authority on resume")
						}
						return harness.AllowOnce, nil
					})
					if err != nil || result.Execution == nil || result.Execution.Status != harness.ExecutionCompleted || prompts != 1 {
						t.Fatal(result, err, prompts)
					}
				} else if state.Status != harness.ExecutionCompleted || out.Status != "completed" {
					t.Fatal(state)
				}
				if calls.Load() != 2 {
					t.Fatal("unexpected model calls", calls.Load())
				}
			})
		}
	}
}

func TestBotChannelPinnedOriginAndRevocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testutil.IntegrationTimeout(40*time.Second))
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var calls, reviews atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Stream   bool
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		if len(in.Messages) == 2 && in.Messages[0].Content == pr.Instruction {
			reviews.Add(1)
			skillToolResponse(w, in.Stream, "", "", `[{"id":"1","decision":"DENY","reason":"out_of_scope"}]`)
			return
		}
		if calls.Add(1) == 1 {
			args, _ := json.Marshal(map[string]any{"executable": exe, "args": []string{"-test.run=^TestSDKCommandProcessFixture$", "--", "ok", "./sample.ps1"}})
			skillToolResponse(w, in.Stream, "execute", string(args), "", "dry")
		} else {
			skillToolResponse(w, in.Stream, "", "", "done")
		}
	}))
	defer model.Close()
	cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: model.URL + "/v1", DisableSubagents: true,
		Sandbox: harness.SandboxConfig{Enabled: true, Provider: harness.SandboxLocal, AllowedExecutables: []string{exe}}}
	c, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if c != nil {
			c.Close()
		}
	}()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.ps1"), []byte("Write-Output 'channel-private'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A paired Bot follows its topic workspace, independent of the channel's default.
	home, err := c.service.NewPersonalTopic(ctx, dir, harness.ApprovalFullAccess, 0)
	if err != nil {
		t.Fatal(err)
	}
	d, target := bindTestBotChannel(t, c, t.TempDir(), harness.ApprovalAuto, home.Revision)
	if target.SessionID != home.MainSessionID {
		t.Fatal(target)
	}
	bridge := channels.WithBotBridge(channels.WithDispatch(ctx, d), target)
	run := func(text string) string {
		t.Helper()
		out, err := c.channelRun(bridge, target.SessionID, dir, text, harness.ApprovalAuto, func(string) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if text == "/status" {
			return out.Text
		}
		if out.Status != "needs_attention" || out.RunID == "" {
			t.Fatal(out)
		}
		return out.RunID
	}
	id := run("Verify the helper")
	if calls.Load() != 1 || reviews.Load() != 0 {
		t.Fatal("unexpected model access", calls.Load(), reviews.Load())
	}
	pinned, err := c.channelExecutionConfig(bridge, target.SessionID, id)
	if err != nil {
		t.Fatal(err)
	}
	schedule, err := c.scheduleSource(ctx, harness.RunRequest{Session: pinned, RunID: id})
	if err != nil || schedule.Kind != "untrusted" || schedule.Grant != "" || !errors.Is(c.authorizeScheduleSource(ctx, schedule, true), harness.ErrPermissionDenied) {
		t.Fatal("channel scheduling grant followed a different workspace", schedule.Kind, err)
	}
	if err := c.bindScheduleSource(ctx, pinned.ID, automation.Source{Kind: "desktop", Workspace: dir}); err != nil {
		t.Fatal(err)
	}
	fallback, err := c.scheduleSource(ctx, harness.RunRequest{Session: pinned, RunID: hr.NewID()})
	if err != nil || fallback.Kind != "untrusted" {
		t.Fatal("continuation inherited desktop scheduling", fallback.Kind, err)
	}
	var source, channel, mode, reason string
	if err := c.store.DB().QueryRowContext(ctx, `SELECT source,channel,mode,json_extract(CAST(review AS TEXT),'$.reason')
		FROM harness_permission_audit_logs WHERE run_id=? AND tool='execute'`, id).Scan(&source, &channel, &mode, &reason); err != nil ||
		source != "channel" || channel != d.Instance || mode != "auto" || reason != "local_missing_evidence" {
		t.Fatal(source, channel, mode, reason, err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c, err = Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if status := run("/status"); !strings.Contains(status, "Auto") || strings.Contains(status, channelResumePermissionNotice) {
		t.Fatal(status)
	}
	current, err := c.LoadSession(ctx, target.SessionID, dir, false, nil)
	if err != nil || current.ApprovalMode != harness.ApprovalFullAccess {
		t.Fatal(current, err)
	}
	state, err := c.Execution(ctx, target.SessionID, id)
	if err != nil || !state.Resumable || state.Status != harness.ExecutionWaitingInput {
		t.Fatal(state, err)
	}
	assertBlocked := func() {
		t.Helper()
		_, err := c.ResumeExecution(hr.WithWorkspaceApprovals(ctx), target.SessionID, harness.ResumeExecutionRequest{RunID: id, ExpectedVersion: state.Version}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
			t.Error("revoked channel prompted for a grant")
			return harness.RejectOnce, nil
		})
		if !errors.Is(err, harness.ErrPermissionDenied) || calls.Load() != 1 || reviews.Load() != 0 {
			t.Fatal(err, calls.Load(), reviews.Load())
		}
	}
	if _, err = c.channels.SetPermissions(ctx, d.Instance, d.Revision, harness.ApprovalAsk); err != nil {
		t.Fatal(err)
	}
	assertBlocked()
	if _, err = c.channels.SetPermissions(ctx, d.Instance, d.Revision+1, harness.ApprovalAuto); err != nil {
		t.Fatal(err)
	}
	if err := c.service.Store.DeleteBotChannelBinding(ctx, d.Instance, d.Account, d.Sender, home.Revision); err != nil {
		t.Fatal(err)
	}
	assertBlocked()
}
