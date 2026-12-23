package deerflow

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
	"github.com/omengye/deerflow-acp/go-harness/internal/wechat"
)

// A real stdio plugin records only this test's synthetic messages. It makes the
// model-to-channel-to-plugin boundary observable without a live account.
type nativeFeedbackFixture struct{ dir, plugin string }

func (p nativeFeedbackFixture) Handle(_ context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "initialize":
		if p.plugin == "feishu" {
			return channelproto.FeishuDescriptor(), nil
		}
		d := wechat.Descriptor()
		if p.plugin == "fixture" {
			d.ID, d.Name, d.IndependentPoll = "fixture", "Fixture", false
		}
		return d, nil
	case "login.start":
		return channelproto.Login{State: "confirmed", Auth: &channelproto.Auth{Account: "bot", Owner: "alice", Secret: json.RawMessage(`{"token":"fixture"}`)}}, nil
	case "poll":
		var in channelproto.Poll
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		n, _ := strconv.Atoi(in.Cursor)
		body, err := os.ReadFile(filepath.Join(p.dir, fmt.Sprintf("in-%d.json", n+1)))
		if errors.Is(err, os.ErrNotExist) {
			return channelproto.Batch{Cursor: in.Cursor}, nil
		}
		var msg channelproto.Message
		if err != nil || json.Unmarshal(body, &msg) != nil {
			return nil, errors.New("invalid fixture inbox")
		}
		return channelproto.Batch{Cursor: strconv.Itoa(n + 1), Messages: []channelproto.Message{msg}}, nil
	case "typing.prepare":
		return channelproto.TypingResult{Ticket: "fixture-ticket"}, nil
	case "progress", "typing", "send":
		name := method + "-" + rand.Text() + ".json"
		if method == "send" {
			var in channelproto.Send
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, err
			}
			name = "reply-" + in.Message.ID + ".json"
			if strings.HasPrefix(in.Key, "df-receipt-") {
				name = "receipt-" + in.Message.ID + ".json"
			}
			if strings.HasSuffix(in.Key, "-image-notice") {
				name = "image-notice-" + in.Message.ID + ".json"
			}
			if strings.HasSuffix(in.Key, "-file-notice") {
				name = "file-notice-" + in.Message.ID + ".json"
			}
			if in.File != nil {
				if _, err := in.File.ReadSnapshot(context.Background()); err != nil || in.Image != nil || in.Text != "" {
					return nil, errors.New("invalid fixture file snapshot")
				}
				name = "file-" + in.Message.ID + "-" + in.Key + ".json"
			}
			if in.Image != nil {
				data, err := os.ReadFile(in.Image.Path)
				if err != nil || int64(len(data)) != in.Image.Size || fmt.Sprintf("%x", sha256.Sum256(data)) != in.Image.SHA256 {
					return nil, errors.New("invalid fixture image snapshot")
				}
				name = "image-" + in.Message.ID + "-" + in.Key + ".json"
			}
		}
		if err := os.WriteFile(filepath.Join(p.dir, name), raw, 0600); err != nil {
			return nil, err
		}
		if method == "progress" {
			if _, err := os.Stat(filepath.Join(p.dir, "hang-progress")); err == nil {
				time.Sleep(30 * time.Second) // the host must kill this process
			}
			if _, err := os.Stat(filepath.Join(p.dir, "fail-progress")); err == nil {
				return nil, errors.New("PRIVATE-PROVIDER-ERROR")
			}
		}
		return map[string]bool{"sent": true}, nil
	default:
		return nil, errors.New("unexpected fixture operation")
	}
}

func TestNativeFeedbackFixtureChild(t *testing.T) {
	if len(os.Args) < 4 || os.Args[len(os.Args)-3] != "native-feedback-fixture" {
		return
	}
	plugin := nativeFeedbackFixture{dir: os.Args[len(os.Args)-1], plugin: os.Args[len(os.Args)-2]}
	if err := channelproto.Serve(context.Background(), os.Stdin, os.Stdout, plugin); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func setupNativeFeedbackFixture(t *testing.T, c *Client, workspace, dir, mode string) {
	t.Helper()
	setupFeedbackPlugin(t, c, workspace, dir, mode, "fixture")
}

func setupFeedbackPlugin(t *testing.T, c *Client, workspace, dir, mode, plugin string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	manifest := channels.Manifest{ID: plugin, Command: exe, Args: []string{"-test.run=^TestNativeFeedbackFixtureChild$", "native-feedback-fixture", plugin, dir}, SHA256: hex.EncodeToString(sum[:])}
	ctx := context.Background()
	if _, err = c.channels.Install(ctx, "native-test", manifest); err != nil {
		t.Fatal(err)
	}
	options := map[string]string{"progress_mode": mode}
	var fields map[string]string
	if plugin == "feishu" {
		options = nil
		fields = map[string]string{"app_id": "cli_fixture", "app_secret": "fixture"}
	}
	if _, err = c.channels.Configure(ctx, "native-test", 1, workspace, options, true); err != nil {
		t.Fatal(err)
	}
	if _, err = c.channels.LoginWithFields(ctx, "native-test", "login.start", "", "", fields); err != nil {
		t.Fatal(err)
	}
}

func putFeedbackMessage(t *testing.T, dir string, n int, text string) {
	t.Helper()
	putFeedbackMessageAt(t, dir, n, text, time.Now().UnixMilli())
}

func putFeedbackMessageAt(t *testing.T, dir string, n int, text string, createdMS int64) {
	t.Helper()
	msg := channelproto.Message{ID: strconv.Itoa(n), Sender: "alice", Conversation: "alice", Context: "fixture-context", Text: text, CreatedMS: createdMS}
	body, _ := json.Marshal(msg)
	target := filepath.Join(dir, fmt.Sprintf("in-%d.json", n))
	if err := os.WriteFile(target+".tmp", body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(target+".tmp", target); err != nil {
		t.Fatal(err)
	}
}

// feedbackWaitTimeout bounds waits that include starting the plugin process (a
// copy of the large test binary) and is generous for loaded CI machines.
const feedbackWaitTimeout = 30 * time.Second

func waitFeedbackFile(t *testing.T, dir, pattern string, check func([]byte) bool) []byte {
	t.Helper()
	body, err := awaitFeedbackFile(t.Context(), dir, pattern, check)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func awaitFeedbackFile(ctx context.Context, dir, pattern string, check func([]byte) bool) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, feedbackWaitTimeout)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		paths, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, path := range paths {
			body, err := os.ReadFile(path)
			if err == nil && json.Valid(body) && check(body) {
				return body, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for %s: %w", pattern, ctx.Err())
		case <-ticker.C:
		}
	}
}

// awaitTypingStarts waits until n feedback processes have shown typing, one per
// started run.
func awaitTypingStarts(ctx context.Context, dir string, n int) error {
	ctx, cancel := context.WithTimeout(ctx, feedbackWaitTimeout)
	defer cancel()
	for {
		paths, _ := filepath.Glob(filepath.Join(dir, "typing-*.json"))
		started := 0
		for _, path := range paths {
			if body, err := os.ReadFile(path); err == nil && strings.Contains(string(body), `"active":true`) {
				started++
			}
		}
		if started >= n {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %d typing starts: %w", n, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func feedbackReply(t *testing.T, dir string, n int) channelproto.Send {
	t.Helper()
	body := waitFeedbackFile(t, dir, fmt.Sprintf("reply-%d.json", n), func([]byte) bool { return true })
	var reply channelproto.Send
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestChannelNativeFeedbackAndTextFallbackThroughPlugin(t *testing.T) {
	for _, mode := range []string{"native", "unknown_tool", "failed", "timeout", "summary"} {
		t.Run(mode, func(t *testing.T) {
			dir, workspace := t.TempDir(), testutil.CanonicalTempDir(t)
			nativeSuccess := mode == "native" || mode == "unknown_tool"
			toolName := "read_file"
			if mode == "unknown_tool" {
				toolName = "PRIVATE-UNKNOWN-TOOL"
			}
			var calls atomic.Int32
			cfg := Config{DataDir: t.TempDir(), Engine: engineFunc(func(ctx context.Context, r harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
				calls.Add(1)
				for _, kind := range []string{"tool_start", "tool_execute"} {
					status := "pending"
					if kind == "tool_execute" {
						status = "in_progress"
					}
					if err := emit(ctx, harness.RunEvent{Kind: kind, ToolCallID: "PRIVATE-ID", ToolName: toolName, Status: status, Arguments: json.RawMessage(`{"path":"PRIVATE-ARGUMENT"}`)}); err != nil {
						return harness.RunResult{}, err
					}
				}
				// The model cannot finish until feedback reaches the plugin: this
				// detects accidental end-of-turn buffering. Summary mode has no
				// native progress, so it waits for the typing indicator instead;
				// an answer ready before the plugin starts intentionally skips
				// typing, which made a fast engine race the plugin process start.
				pattern, marker := "progress-*.json", `"phase":"start"`
				if mode == "summary" {
					pattern, marker = "typing-*.json", `"active":true`
				}
				if _, err := awaitFeedbackFile(ctx, dir, pattern, func(body []byte) bool { return strings.Contains(string(body), marker) }); err != nil {
					return harness.RunResult{}, err
				}
				if err := emit(ctx, harness.RunEvent{Kind: "tool_end", ToolCallID: "PRIVATE-ID", ToolName: toolName, Status: "completed", Content: []harness.Content{{Type: "text", Text: "PRIVATE-OUTPUT"}}}); err != nil {
					return harness.RunResult{}, err
				}
				return harness.RunResult{StopReason: "end_turn"}, emit(ctx, harness.RunEvent{Kind: "text_delta", Text: "final answer"})
			})}
			c, err := Open(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if mode == "failed" {
				if err := os.WriteFile(filepath.Join(dir, "fail-progress"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "timeout" {
				if err := os.WriteFile(filepath.Join(dir, "hang-progress"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			setting := "native"
			if mode == "summary" {
				setting = "summary"
			}
			setupNativeFeedbackFixture(t, c, workspace, dir, setting)
			putFeedbackMessage(t, dir, 1, "read a file")
			reply := feedbackReply(t, dir, 1)
			if calls.Load() != 1 || !strings.Contains(reply.Text, "final answer") || strings.Contains(reply.Text, "工具调用摘要") == nativeSuccess || strings.Contains(reply.Text, "PRIVATE") {
				t.Fatal("wrong final/fallback reply", reply.Text, calls.Load())
			}
			waitFeedbackFile(t, dir, "typing-*.json", func(body []byte) bool { return strings.Contains(string(body), `"active":false`) })
			paths, _ := filepath.Glob(filepath.Join(dir, "progress-*.json"))
			if mode == "summary" && len(paths) != 0 || nativeSuccess && len(paths) != 2 {
				t.Fatal("duplicate or unwanted native progress", paths)
			}
			for _, path := range paths {
				body, _ := os.ReadFile(path)
				label := "read_file"
				if mode == "unknown_tool" {
					label = "扩展工具"
				}
				if strings.Contains(string(body), "PRIVATE") || !strings.Contains(string(body), label) {
					t.Fatal("unsafe or missing tool label", string(body))
				}
			}
		})
	}
}

func TestChannelNativeFeedbackOnPermissionWaitAndResume(t *testing.T) {
	for _, plugin := range []string{"wechat", "feishu"} {
		for _, command := range []string{"/approve", "/deny"} {
			t.Run(plugin+command, func(t *testing.T) { testChannelPermissionReply(t, plugin, command) })
		}
	}
}

func testChannelPermissionReply(t *testing.T, plugin, command string) {
	t.Helper()
	dir := t.TempDir()
	workspace, cfg := skillFixture(t)
	cfg.PermissionMode = harness.PermissionModeAsk
	var toolCalls, modelCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		toolCalls.Add(1)
		w.Write([]byte("fixture result"))
	}))
	defer target.Close()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A real model call outlasts the per-run feedback process start. The
		// instant fixture must not finish (or reach the permission wait) before
		// that process is up, or native progress correctly degrades to the
		// text summary and the native assertions below race process startup.
		call := modelCalls.Add(1)
		if plugin == "wechat" {
			if err := awaitTypingStarts(r.Context(), dir, int(call)); err != nil {
				t.Error(err)
			}
		}
		var req struct {
			Stream   bool
			Messages []struct{ Role string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		for _, msg := range req.Messages {
			if msg.Role == "tool" {
				skillToolResponse(w, req.Stream, "", "", "resumed answer")
				return
			}
		}
		args, _ := json.Marshal(map[string]string{"url": target.URL})
		skillToolResponse(w, req.Stream, "web_fetch", string(args), "")
	}))
	defer provider.Close()
	cfg.BuiltinTools = []harness.BuiltinToolConfig{{Name: "web_fetch"}}
	cfg.Provider, cfg.Model, cfg.BaseURL, cfg.APIKey = "openai", "fixture", provider.URL+"/v1", "fixture"
	c, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	setupFeedbackPlugin(t, c, workspace, dir, "native", plugin)
	status, err := c.channels.Status(t.Context(), "native-test")
	if err != nil {
		t.Fatal(err)
	}
	binding := status.(map[string]any)
	if binding["approval"] != harness.ApprovalAuto {
		t.Fatal("new channel should start in Auto even when global mode is Ask")
	}
	if _, err = c.channels.SetPermissions(t.Context(), "native-test", binding["revision"].(int64), harness.ApprovalAsk); err != nil {
		t.Fatal(err)
	}
	firstCreatedMS := time.Now().UnixMilli()
	if plugin == "feishu" {
		// Send at the first valid provider timestamp after binding. The host
		// clock can still be in the preceding millisecond when login returns.
		if err := c.store.DB().QueryRowContext(t.Context(),
			`SELECT json_extract(config, '$.active_since_ms') FROM harness_channels WHERE id='native-test'`,
		).Scan(&firstCreatedMS); err != nil {
			t.Fatal(err)
		}
	}
	putFeedbackMessageAt(t, dir, 1, "fetch", firstCreatedMS)
	first := feedbackReply(t, dir, 1)
	code := regexp.MustCompile(`/approve ([A-Z2-7]{12})`).FindStringSubmatch(first.Text)
	if len(code) != 2 || !strings.Contains(first.Text, "直接发送 /approve") || toolCalls.Load() != 0 {
		t.Fatal("permission notice or execution boundary lost", first.Text)
	}
	if plugin == "wechat" {
		waitFeedbackFile(t, dir, "progress-*.json", func(body []byte) bool { return strings.Contains(string(body), `"status":"blocked"`) })
	}
	confirmationSentMS := waitForConfirmationReceipt(t, c, 1)
	putFeedbackMessageAt(t, dir, 2, command, max(firstCreatedMS, confirmationSentMS)+1)
	final := feedbackReply(t, dir, 2)
	if command == "/deny" {
		if !strings.Contains(final.Text, "已拒绝本次工具调用") || !strings.Contains(final.Text, "resumed answer") || toolCalls.Load() != 0 || modelCalls.Load() != 2 {
			t.Fatal("rejected call ran or lost its reply", final.Text, toolCalls.Load(), modelCalls.Load())
		}
		return
	}
	if !strings.Contains(final.Text, "已批准本次工具调用") || !strings.Contains(final.Text, "resumed answer") || toolCalls.Load() != 1 || modelCalls.Load() != 2 {
		t.Fatal("resume lost progress, answer or replay protection", final.Text, toolCalls.Load(), modelCalls.Load())
	}
	if plugin == "feishu" {
		return
	}
	if strings.Contains(final.Text, "工具调用摘要") {
		t.Fatal("native progress lost", final.Text)
	}
	waitFeedbackFile(t, dir, "progress-*.json", func(body []byte) bool { return strings.Contains(string(body), `"status":"completed"`) })
	paths, _ := filepath.Glob(filepath.Join(dir, "progress-*.json"))
	if len(paths) != 4 {
		t.Fatal("expected start/blocked and resumed start/completed", len(paths))
	}
}

func waitForConfirmationReceipt(t *testing.T, c *Client, n int) int64 {
	t.Helper()
	// The fixture writes the reply just before acknowledging send. Wait for
	// the host's durable delivery receipt before simulating the human response.
	ctx, cancel := context.WithTimeout(t.Context(), feedbackWaitTimeout)
	defer cancel()
	var confirmationSentMS int64
	for {
		var sent bool
		if err := c.store.DB().QueryRowContext(ctx, `SELECT status='sent',confirmation_sent_ms FROM harness_channel_messages WHERE instance='native-test' AND id=?`, strconv.Itoa(n)).Scan(&sent, &confirmationSentMS); err != nil {
			t.Fatal(err)
		}
		if sent {
			if confirmationSentMS == 0 {
				t.Fatal("permission notice lacks a delivery timestamp")
			}
			return confirmationSentMS
		}
		time.Sleep(10 * time.Millisecond)
	}
}
