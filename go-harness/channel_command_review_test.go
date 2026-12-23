package deerflow

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

func TestChannelCommandReviewBoundaries(t *testing.T) {
	p := harness.PermissionRequest{ID: "intent", TrustedBuiltin: true, ToolName: "execute"}
	for _, args := range []string{
		`{"script":"git push origin main","timeout_seconds":60}`,
		`{"executable":"git","args":["status","two words",""]}`,
		`{"script":"Write-Output 1\nWrite-Output 2"}`,
	} {
		p.Arguments = json.RawMessage(args)
		preview, ok := channelCommandPreview(p)
		if !ok || !strings.Contains(preview, "参数指纹") || strings.Contains(preview, "\nWrite-Output") {
			t.Fatal(preview)
		}
		if _, offered := channelConfirmationReview(p); offered {
			t.Fatal("offered in generic progress")
		}
	}
	for _, args := range []string{
		`{"script":"git push","secrets":{"TOKEN":"API_TOKEN"}}`,
		`{"script":"git push","credential":{}}`,
		`{"script":"git push","secret_out":true}`,
		`{"script":"git push","unknown":"value"}`,
		`{"script":"git push","script":"other"}`,
		`{"script":"git push","executable":"git"}`,
		`{"script":"Get-Content .env.local"}`,
		`{"script":"echo \u0074oken=DO-NOT-SEND"}`,
		`{"script":"echo \u202efoo"}`,
		`{"script":"curl https://example.invalid/x"}`,
		`{"script":"echo sk-proj-example123"}`,
		`{"script":"curl -H 'X-Key: hidden' endpoint"}`,
		`{"script":"Get-Content identity.pfx"}`,
		`{"script":"echo {{secret:X}}"}`,
		`{"executable":"client","args":["--password","hidden"]}`,
		`{"executable":"client","args":[null]}`,
		`{"script":"` + strings.Repeat("x ", 2100) + `"}`,
	} {
		p.Arguments = json.RawMessage(args)
		if preview, ok := channelCommandPreview(p); ok || preview != "" {
			t.Fatal("private or ambiguous preview allowed")
		}
	}
	p.ToolName = "bash"
	p.Arguments = json.RawMessage(`{"command":"git push","timeout":30}`)
	if text, ok := channelCommandPreview(p); !ok || !strings.Contains(text, "git push") {
		t.Fatal(text)
	}
	for _, change := range []func(*harness.PermissionRequest){
		func(q *harness.PermissionRequest) { q.TrustedBuiltin = false },
		func(q *harness.PermissionRequest) { q.MCPServer = "other" },
		func(q *harness.PermissionRequest) { q.CredentialScope = &harness.ServiceCredentialScope{} },
		func(q *harness.PermissionRequest) { q.RequiresHuman = true },
		func(q *harness.PermissionRequest) { q.ExternalACPParentID = "external" },
	} {
		q := p
		change(&q)
		if _, ok := channelCommandPreview(q); ok {
			t.Fatal("untrusted command")
		}
	}
}

func TestChannelCommandProbeSigner(t *testing.T) {
	raw, err := os.ReadFile("harness/testdata/ego_cli_probe.txt")
	if err != nil {
		t.Fatal(err)
	}
	q := harness.PermissionRequest{ID: "pending", TrustedBuiltin: true, ToolName: "execute"}
	preview := func(script string) bool {
		q.Arguments, _ = json.Marshal(map[string]any{"script": script, "timeout_seconds": 30})
		_, ok := channelCommandPreview(q)
		return ok
	}
	probe := string(raw)
	if !preview(probe) {
		t.Fatal("public signer suppressed a valid review")
	}
	if preview("echo 0123456789ABCDEF0123456789ABCDEF01234567") || preview(probe+"\necho hidden") ||
		preview(strings.Replace(probe, "CLI verification failed", "secret value", 1)) {
		t.Fatal("exempted an unrelated value or modified script")
	}
}

func TestChannelCommandHiddenOffers(t *testing.T) {
	p := harness.PermissionRequest{ID: "pending", TrustedBuiltin: true, ToolName: "execute"}
	for _, script := range []string{
		"Write-Output https://example.invalid/path",
		"$thumb = '0123456789ABCDEF0123456789ABCDEF01234567'",
		"Write-Output " + strings.Repeat("a ", 1700),
		"Write-Output " + strings.Repeat("长", 1500),
	} {
		p.Arguments, _ = json.Marshal(map[string]any{"script": script})
		if preview, eligible := inspectChannelCommand(p); !eligible || preview != "" {
			t.Fatal("hidden request must offer a code without command text")
		}
		if _, ok := channelCommandPreview(p); ok {
			t.Fatal("hidden request was available via /review")
		}
	}
	for _, raw := range []string{
		`{"script":"echo https://example.invalid/","secrets":{"T":"KEY"}}`,
		`{"script":"echo {{secret:KEY}}"}`,
		`{"script":"echo hidden","secret_out":true}`,
		`{"script":"echo hidden","credential":{}}`,
		`{"script":"echo hidden","script":"echo other"}`,
		`{"script":"echo hidden","unknown":"field"}`,
		`{"script":"echo \u202ex"}`,
		`{"executable":"tool","args":["https://example.invalid/","{{credential:KEY}}"]}`,
	} {
		p.Arguments = json.RawMessage(raw)
		if preview, eligible := inspectChannelCommand(p); eligible || preview != "" {
			t.Fatal("credential-bound or invalid command offered")
		}
	}
	p.Arguments = json.RawMessage(`{"script":"echo https://example.invalid/"}`)
	for _, restrict := range []func(*harness.PermissionRequest){
		func(q *harness.PermissionRequest) { q.TrustedBuiltin = false },
		func(q *harness.PermissionRequest) { q.MCPServer = "other" },
		func(q *harness.PermissionRequest) { q.CredentialScope = &harness.ServiceCredentialScope{} },
		func(q *harness.PermissionRequest) { q.CredentialTarget = "private" },
		func(q *harness.PermissionRequest) { q.RequiresHuman = true },
		func(q *harness.PermissionRequest) { q.ExternalACPParentID = "external" },
	} {
		q := p
		restrict(&q)
		if _, eligible := inspectChannelCommand(q); eligible {
			t.Fatal("ineligible command was offered")
		}
	}
}

func TestChannelCommandResumeRechecksAuto(t *testing.T) {
	client := &Client{service: &hr.Service{PermissionMode: harness.PermissionModeAuto}}
	x := harness.Session{CWD: t.TempDir(), ApprovalMode: harness.ApprovalAuto}
	p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: json.RawMessage(`{"script":"Get-Item -LiteralPath 'C:\\Program Files\\Vendor'"}`)}
	if !client.channelResumeAutomatic(x, harness.ApprovalAuto, p) {
		t.Fatal("previous command wait cannot resume under updated Auto policy")
	}
	client.service.PermissionRules = harness.PermissionRuleSet{{Tool: "execute", Action: harness.PermissionActionAsk}}
	if client.channelResumeAutomatic(x, harness.ApprovalAuto, p) {
		t.Fatal("ignored forced prompt")
	}
	client.service.PermissionRules = nil
	p.Arguments = json.RawMessage(`{"script":"git push"}`)
	if client.channelResumeAutomatic(x, harness.ApprovalAuto, p) {
		t.Fatal("bypassed high risk confirmation")
	}
}

// Exercise the same PowerShell provider as the desktop. A test-only initial
// prompt represents a checkpoint produced before the metadata risk change.
func TestChannelCommandPowerShellCheckpoint(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows desktop provider")
	}
	for _, tool := range []string{"execute", "bash"} {
		t.Run(tool, func(t *testing.T) {
			ctx := t.Context()
			workspace := t.TempDir()
			args := `{"script":"Test-Path -LiteralPath 'C:\\Program Files\\DeerFlowFixture'"}`
			if tool == "bash" {
				args = `{"command":"Set-Content -LiteralPath 'review-test.txt' -Value 'ok'"}`
			}
			var modelCalls atomic.Int32
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct{ Stream bool }
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
				}
				if modelCalls.Add(1) == 1 {
					skillToolResponse(w, in.Stream, tool, args, "")
					return
				}
				skillToolResponse(w, in.Stream, "", "", "finished")
			}))
			defer model.Close()
			cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: model.URL + "/v1", DisableSubagents: true, PermissionMode: harness.PermissionModeAuto,
				BuiltinTools: []harness.BuiltinToolConfig{{Name: "bash"}},
				Sandbox:      harness.SandboxConfig{Enabled: true, Provider: harness.SandboxPowerShell, AllowShell: true, Limits: harness.CommandLimits{Timeout: 15 * time.Second}}}
			c, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			d := setupChannelPluginFixture(t, c, workspace, "feishu")
			c.service.PermissionRules = harness.PermissionRuleSet{{Tool: tool, Action: harness.PermissionActionAsk}}
			var id string
			send := func(cmd string) string {
				t.Helper()
				out, err := c.channelRun(channels.WithDispatch(ctx, d), id, workspace, cmd, harness.ApprovalAuto, func(s string) error { id = s; return nil })
				if err != nil {
					t.Fatal(err)
				}
				return out.Text + out.Attention
			}
			first := send("check local fixture")
			before, err := c.service.Store.Execution(ctx, id, "")
			if err != nil || before.Status != harness.ExecutionWaitingInput || !strings.Contains(first, "桌面") {
				t.Fatal(before.Status, err, first)
			}
			resume := "/resume"
			if tool == "execute" {
				c.service.PermissionRules = nil
				if s := send("/status"); !strings.Contains(s, "待恢复") || strings.Contains(s, "/review ") {
					t.Fatal(s)
				}
			} else {
				d = enableCommandReviewFixture(t, c, d)
				ref := regexp.MustCompile(`/review [0-9a-f]{12}`).FindString(send("/status"))
				if ref == "" {
					t.Fatal("missing command reference")
				}
				preview := send(ref)
				code := regexp.MustCompile(`/approve (C-[A-Z2-7]{12})`).FindStringSubmatch(preview)
				if len(code) != 2 || !strings.Contains(preview, "Set-Content") {
					t.Fatal(preview)
				}
				if _, err = os.Stat(filepath.Join(workspace, "review-test.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("premature effect", err)
				}
				recordCommandPreview(t, c, d, id, ref, preview, code[1])
				resume = code[0]
			}
			if got := send(resume); !strings.Contains(got, "finished") || modelCalls.Load() != 2 {
				t.Fatal(got, modelCalls.Load())
			}
			after, err := c.service.Store.Execution(ctx, id, "")
			if err != nil || after.Status != harness.ExecutionCompleted || after.RunID != before.RunID {
				t.Fatal(err, after)
			}
			if tool == "bash" {
				if data, err := os.ReadFile(filepath.Join(workspace, "review-test.txt")); err != nil || !strings.Contains(string(data), "ok") {
					t.Fatal("approved bash command did not run", err)
				}
			}
		})
	}
}

// Use the desktop management request shape and verify that the channel
// status round-trip preserves both the selected mode and the desktop grant.
func enableCommandReviewFixture(t *testing.T, c *Client, d channels.Dispatch) channels.Dispatch {
	t.Helper()
	read := func() map[string]any {
		t.Helper()
		value, err := c.ManageLocal(t.Context(), localManagementFields("channel.status", map[string]string{"id": d.Instance}))
		if err != nil {
			t.Fatal(err)
		}
		return value.(map[string]any)
	}
	before := read()
	r := localManagementFields("channel.permissions", map[string]string{"id": d.Instance})
	r.Fields["revision"], _ = json.Marshal(d.Revision)
	r.Fields["command_review"] = json.RawMessage("true")
	if _, err := c.ManageLocal(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	after := read()
	if _, exists := after["approval_ceiling"]; exists {
		t.Fatal("channel status still reports a separate approval ceiling")
	}
	if _, exists := after["read_only"]; exists {
		t.Fatal("retired channel restriction still in status")
	}
	r.Fields["revision"], _ = json.Marshal(d.Revision + 1)
	r.Fields["read_only"] = json.RawMessage("true")
	if _, err := c.ManageLocal(t.Context(), r); err == nil {
		t.Fatal("accepted retired channel option")
	}
	if before["command_review"] != false || after["command_review"] != true || before["approval"] != after["approval"] ||
		before["full_access_authorized"] != after["full_access_authorized"] || after["revision"] != d.Revision+1 {
		t.Fatal("unexpected binding or grant change")
	}
	d.Revision++
	return d
}

// Stand in for the provider receipt. The transport tests exercise generating
// it via the real inbox and outbox path.
func recordCommandPreview(t *testing.T, c *Client, d channels.Dispatch, id, ref, review, code string) {
	t.Helper()
	_, err := c.store.DB().Exec(`INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,reply,session_id,client_id,workspace,created_ms,offered_confirmation,confirmation_sent_ms) VALUES(?,?,'preview',?,?,'context',?,'sent',?,?,'client',?,1,?,1)`, d.Instance, d.Account, d.Conversation, d.Sender, ref, review, id, d.Workspace, code)
	if err != nil {
		t.Fatal(err)
	}
}

// Exercise the initial prompt and direct response through a real stdio
// plugin. Neither branch sends /status or /review before the decision.
func TestChannelCommandOfferWithoutReview(t *testing.T) {
	for _, tc := range []struct {
		plugin, argument, verb string
		hidden                 bool
	}{
		{"feishu", "https://example.invalid/private", "/approve", true},
		{"wechat", "displayable", "/deny", false},
	} {
		t.Run(tc.plugin, func(t *testing.T) {
			ctx := t.Context()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			args, _ := json.Marshal(map[string]any{"executable": exe, "args": []string{"-test.run=^TestSDKCommandProcessFixture$", "--", "ok", tc.argument}})
			model, _ := commandProvider(t, string(args))
			workspace, dir := t.TempDir(), t.TempDir()
			cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: model.URL + "/v1", DisableSubagents: true, PermissionMode: harness.PermissionModeAuto,
				Sandbox: harness.SandboxConfig{Enabled: true, Provider: harness.SandboxLocal, AllowedExecutables: []string{exe}, Environment: map[string]string{"DEERFLOW_SDK_COMMAND_FIXTURE": "1"}, Limits: harness.CommandLimits{Timeout: 15 * time.Second}}}
			c, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			setupFeedbackPlugin(t, c, workspace, dir, "native", tc.plugin)
			var revision, since int64
			if err := c.store.DB().QueryRowContext(ctx, `SELECT revision,coalesce(json_extract(config,'$.active_since_ms'),0) FROM harness_channels WHERE id='native-test'`).Scan(&revision, &since); err != nil {
				t.Fatal(err)
			}
			enabled := true
			if _, err := c.channels.UpdatePermissions(ctx, "native-test", revision, channels.PermissionUpdate{CommandReview: &enabled}); err != nil {
				t.Fatal(err)
			}
			putFeedbackMessageAt(t, dir, 1, "run fixture", max(since, time.Now().UnixMilli()))
			notice := feedbackReply(t, dir, 1).Text
			code := regexp.MustCompile(`/approve (C-[A-Z2-7]{12})`).FindStringSubmatch(notice)
			if len(code) != 2 || !strings.Contains(notice, "/deny "+code[1]) || strings.Contains(notice, tc.argument) || strings.Contains(notice, "TestSDKCommandProcessFixture") {
				t.Fatal("missing offer or exported arguments", notice)
			}
			if strings.Contains(notice, "/review ") == tc.hidden || tc.hidden && (!strings.Contains(notice, "原文已隐藏") || !strings.Contains(notice, "桌面")) {
				t.Fatal("wrong detail options", notice)
			}
			sent := waitForConfirmationReceipt(t, c, 1)
			effect := filepath.Join(workspace, "command-effect")
			if _, err := os.Stat(effect); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("issuing a code executed the command", err)
			}
			putFeedbackMessageAt(t, dir, 2, tc.verb+" "+code[1], max(since, sent)+1)
			answer := feedbackReply(t, dir, 2).Text
			if !strings.Contains(answer, "finished") || strings.Contains(answer, tc.argument) {
				t.Fatal("direct reply failed", answer)
			}
			_, err = os.Stat(effect)
			if tc.verb == "/approve" && err != nil || tc.verb == "/deny" && !errors.Is(err, os.ErrNotExist) {
				t.Fatal("wrong command effect", tc.verb, err)
			}
		})
	}
}

func TestChannelCommandReviewResumeOnce(t *testing.T) {
	for _, plugin := range []string{"wechat", "feishu"} {
		for _, verb := range []string{"approve", "deny"} {
			t.Run(plugin+"/"+verb, func(t *testing.T) {
				ctx := t.Context()
				exe, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				args, _ := json.Marshal(map[string]any{"executable": exe, "args": []string{"-test.run=^TestSDKCommandProcessFixture$", "--", "ok"}})
				model, _ := commandProvider(t, string(args))
				workspace := t.TempDir()
				cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: model.URL + "/v1", DisableSubagents: true, PermissionMode: harness.PermissionModeAuto,
					Sandbox: harness.SandboxConfig{Enabled: true, Provider: harness.SandboxLocal, AllowedExecutables: []string{exe}, Environment: map[string]string{"DEERFLOW_SDK_COMMAND_FIXTURE": "1"}, Limits: harness.CommandLimits{Timeout: 15 * time.Second}}}
				c, err := Open(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				d := setupChannelPluginFixture(t, c, workspace, plugin)
				var id string
				bind := func(s string) error { id = s; return nil }
				send := func(command string) string {
					t.Helper()
					out, e := c.channelRun(channels.WithDispatch(ctx, d), id, workspace, command, harness.ApprovalAuto, bind)
					if e != nil {
						t.Fatal(e)
					}
					return out.Attention + out.Text
				}
				checkEffect := func(want bool) {
					t.Helper()
					_, err := os.Stat(filepath.Join(workspace, "command-effect"))
					if (err == nil) != want || err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal("unexpected command effect", err)
					}
				}
				first := send("execute the local fixture")
				if !strings.Contains(first, "桌面") || strings.Contains(first, "/review ") || strings.Contains(first, "/approve C-") || strings.Contains(first, "TestSDKCommandProcessFixture") {
					t.Fatal(first)
				}
				before, err := c.service.Store.Execution(ctx, id, "")
				if err != nil || before.Status != harness.ExecutionWaitingInput {
					t.Fatal(err, before)
				}
				d = enableCommandReviewFixture(t, c, d)
				notice := send("/status")
				ref := regexp.MustCompile(`/review ([0-9a-f]{12})`).FindStringSubmatch(notice)
				approveLine := regexp.MustCompile(`/approve (C-[A-Z2-7]{12})`)
				offer := approveLine.FindStringSubmatch(notice)
				if len(ref) != 2 || strings.Contains(notice, "TestSDKCommandProcessFixture") || len(offer) != 2 || !strings.Contains(notice, "/deny "+offer[1]) {
					t.Fatal(notice)
				}
				if _, err := c.store.DB().Exec(`UPDATE harness_channel_confirmations SET expires_ms=0 WHERE code=?`, offer[1]); err != nil {
					t.Fatal(err)
				}
				refreshed := send("/status")
				current := approveLine.FindStringSubmatch(refreshed)
				if len(current) != 2 || current[1] == offer[1] || !strings.Contains(refreshed, ref[0]) || strings.Contains(refreshed, offer[1]) {
					t.Fatal("expired offer not refreshed independently of review ID", refreshed)
				}
				for _, cmd := range []string{"/review", "/review bogus", "/resume", "/approve", "/approve " + ref[1]} {
					if text := send(cmd); strings.Contains(text, "TestSDKCommandProcessFixture") {
						t.Fatal(cmd, text)
					}
				}
				checkEffect(false)
				review := send(ref[0])
				code := approveLine.FindStringSubmatch(review)
				if len(code) != 2 || code[1] != current[1] || !strings.Contains(review, "TestSDKCommandProcessFixture") || !strings.Contains(review, "/deny "+code[1]) {
					t.Fatal(review)
				}
				if text := send("/approve " + code[1]); !strings.Contains(text, "未送达") {
					t.Fatal("premature approval", text)
				}
				checkEffect(false)
				recordCommandPreview(t, c, d, id, ref[0], review, code[1])
				answer := send("/" + verb + " " + code[1])
				if !strings.Contains(answer, "finished") {
					t.Fatal(answer)
				}
				checkEffect(verb == "approve")
				after, err := c.service.Store.Execution(ctx, id, "")
				if err != nil || after.RunID != before.RunID || after.Status != harness.ExecutionCompleted {
					t.Fatal(err, after)
				}
				if text := send("/approve " + code[1]); !strings.Contains(text, "没有待审批") {
					t.Fatal("replay", text)
				}
				var used int
				if err = c.store.DB().QueryRow("SELECT used FROM harness_channel_confirmations WHERE code=?", code[1]).Scan(&used); err != nil || used != 1 {
					t.Fatal("code not consumed", err)
				}
			})
		}
	}
}
