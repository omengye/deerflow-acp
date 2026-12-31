package deerflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func TestChannelImageCollectionUsesOnlyCurrentCommittedOutputs(t *testing.T) {
	ref := harness.AssetRef{ID: "image", SessionID: "session", SHA256: "image-digest", MimeType: "image/png", Kind: harness.AssetImage}
	base := harness.RunEvent{SessionID: "session", Kind: "image_delta", Content: []harness.Content{{Type: "image", Asset: &ref}}}
	for _, mode := range []string{"model", "tool", "present_files", "view_image", "failed", "uncommitted", "foreign", "text_path"} {
		t.Run(mode, func(t *testing.T) {
			copyRef, event := ref, base
			event.Content = []harness.Content{{Type: "image", Asset: &copyRef}}
			want := 1
			switch mode {
			case "tool":
				event.Kind, event.ToolName, event.Status = "tool_end", "image_generator", "completed"
			case "present_files":
				event.Kind, event.ToolName, event.Status = "tool_end", "present_files", "completed"
				event.Content[0].Type, copyRef.Kind = "resource_link", harness.AssetArtifact
			case "view_image":
				event.Kind, event.ToolName, event.Status = "tool_end", "view_image", "completed"
				want = 0
			case "failed":
				event.Kind, event.Status = "tool_end", "failed"
				want = 0
			case "uncommitted":
				event.Content[0].Asset = nil
				event.Content[0].Data = "inline"
				want = 0
			case "foreign":
				copyRef.SessionID = "another-session"
				want = 0
			case "text_path":
				event.Kind, event.Text = "text_delta", "![](C:/private/photo.png)"
				want = 0
			}
			collector := channelAttachments{session: "session"}
			collector.observe(event)
			collector.observe(event)
			var out automation.Outcome
			collector.finish(&out)
			if len(out.Attachments) != want {
				t.Fatal("missing image or duplicate/leak", out.Attachments)
			}
		})
	}
	collector := channelAttachments{session: "session"}
	for n := 0; n < channelproto.MaxReplyImages+2; n++ {
		copyRef := ref
		copyRef.ID, copyRef.SHA256 = fmt.Sprint(n), fmt.Sprint(n)
		e := base
		e.Content = []harness.Content{{Type: "image", Asset: &copyRef}}
		collector.observe(e)
	}
	var out automation.Outcome
	collector.finish(&out)
	if len(out.Attachments) != channelproto.MaxReplyImages || !strings.Contains(out.Text, "数量超过") {
		t.Fatal("unbounded or silently truncated images")
	}
}

func TestChannelFilesRequireExplicitPublication(t *testing.T) {
	ref := harness.AssetRef{ID: "one", SessionID: "session", Name: "one.pdf", SHA256: "same-digest", Size: 42, MimeType: "application/pdf", Kind: harness.AssetArtifact}
	event := harness.RunEvent{SessionID: ref.SessionID, Kind: "tool_end", ToolName: "present_files", Status: "completed", Content: []harness.Content{{Type: "resource_link", Asset: &ref}}}
	collector := channelAttachments{session: ref.SessionID}
	for _, change := range []func(*harness.RunEvent){
		func(e *harness.RunEvent) { e.Kind, e.Text = "text_delta", harness.AssetURI(ref) },
		func(e *harness.RunEvent) { e.Kind = "image_delta" },
		func(e *harness.RunEvent) { e.Kind = "tool_update" },
		func(e *harness.RunEvent) { e.Status = "failed" },
		func(e *harness.RunEvent) { e.ToolName = "read_file" },
		func(e *harness.RunEvent) { e.SessionID = "other" },
		func(e *harness.RunEvent) { e.Content[0].Asset.SessionID = "other" },
		func(e *harness.RunEvent) { e.Content[0].Asset.Kind = harness.AssetFile },
		func(e *harness.RunEvent) { e.Content[0].Asset.Kind = harness.AssetToolOutput },
		func(e *harness.RunEvent) { e.Content[0].Asset = nil },
	} {
		e, other := event, ref
		e.Content = []harness.Content{{Type: "resource_link", Asset: &other}}
		change(&e)
		collector.observe(e)
	}
	var out automation.Outcome
	collector.finish(&out)
	if len(out.Attachments) != 0 {
		t.Fatal("a path, an input or an unpublished result escaped", out.Attachments)
	}
	collector.observe(event)
	ref.ID = "duplicate"
	collector.observe(event)
	ref.ID, ref.Name = "two", "two.pdf"
	collector.observe(event)
	collector.finish(&out)
	if len(out.Attachments) != 2 || out.Attachments[0].ID != "one" || out.Attachments[1].ID != "two" {
		t.Fatal("expected distinct named outputs in publication order", out.Attachments)
	}
}

func TestChannelGeneratedImageThroughRuntimeAndStdioPlugin(t *testing.T) {
	dir, workspace := t.TempDir(), testutil.CanonicalTempDir(t)
	data, _ := base64.StdEncoding.DecodeString(imageFixture(t))
	// Bigger than a stdio frame, while still a valid PNG byte stream.
	data = append(data, bytes.Repeat([]byte{17}, channelproto.MaxFrame+1024)...)
	var calls atomic.Int32
	var c *Client
	cfg := Config{DataDir: t.TempDir(), Engine: engineFunc(func(ctx context.Context, r harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		if calls.Add(1) == 1 {
			content, err := c.assets.StageModelImage(ctx, r.Session, r.RunID, harness.Content{Type: "image", MimeType: "image/png", Data: base64.StdEncoding.EncodeToString(data)})
			if err != nil {
				return harness.RunResult{}, err
			}
			if err = emit(ctx, harness.RunEvent{Kind: "image_delta", Content: []harness.Content{content}}); err != nil {
				return harness.RunResult{}, err
			}
			return harness.RunResult{StopReason: "end_turn"}, nil
		}
		return harness.RunResult{StopReason: "end_turn"}, emit(ctx, harness.RunEvent{Kind: "text_delta", Text: "second answer"})
	})}
	var err error
	c, err = Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	setupNativeFeedbackFixture(t, c, workspace, dir, "summary")
	putFeedbackMessage(t, dir, 1, "draw a picture")
	body := waitFeedbackFile(t, dir, "image-1-*.json", func([]byte) bool { return true })
	var sent channelproto.Send
	if json.Unmarshal(body, &sent) != nil || sent.Image == nil || sent.Text != "" || sent.Image.Size != int64(len(data)) || sent.Image.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) {
		t.Fatal("image output did not reach plugin")
	}
	if len(body) >= channelproto.MaxFrame {
		t.Fatal("image data entered protocol")
	}
	putFeedbackMessage(t, dir, 2, "hello")
	if reply := feedbackReply(t, dir, 2); reply.Text != "second answer" {
		t.Fatal(reply.Text)
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "image-*.json"))
	if len(paths) != 1 || calls.Load() != 2 {
		t.Fatal("old image resent on next turn", len(paths), calls.Load())
	}
	var raw []byte
	if err := c.store.DB().QueryRow(`SELECT asset FROM harness_channel_images WHERE id='1'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var ref harness.AssetRef
	if err := json.Unmarshal(raw, &ref); err != nil {
		t.Fatal(err)
	}
	if _, err := c.channelAttachmentPath(t.Context(), ref.SessionID, t.TempDir(), ref); err == nil {
		t.Fatal("cross-workspace image was authorized")
	}
	if _, err := c.channelAttachmentPath(t.Context(), "another-session", workspace, ref); err == nil {
		t.Fatal("cross-session image was authorized")
	}
	if err := os.WriteFile(sent.Image.Path, []byte("mutated"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.channelAttachmentPath(t.Context(), ref.SessionID, workspace, ref); err == nil {
		t.Fatal("modified snapshot was authorized")
	}
}

func TestChannelPresentFilesImageIncludingPermissionResume(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%v", resume), func(t *testing.T) {
			dir, workspace := t.TempDir(), testutil.CanonicalTempDir(t)
			data, _ := base64.StdEncoding.DecodeString(imageFixture(t))
			path := filepath.Join(workspace, ".deerflow", "outputs", "drawing.png")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			// A synthetic MP3-sized artifact is larger than the entire RPC frame.
			audio := bytes.Repeat([]byte("ID3x"), 2595057)
			filePath := filepath.Join(filepath.Dir(path), "测试 音频.mp3")
			if err := os.WriteFile(filePath, audio, 0600); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var req struct {
					Stream   bool
					Messages []struct{ Role string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				for _, msg := range req.Messages {
					if msg.Role == "tool" {
						// The host must send the published snapshot, not this mutable source.
						if err := os.WriteFile(path, []byte("modified source"), 0600); err != nil {
							t.Error(err)
						}
						if err := os.WriteFile(filePath, []byte("modified audio"), 0600); err != nil {
							t.Error(err)
						}
						skillToolResponse(w, req.Stream, "", "", "drawing ready")
						return
					}
				}
				skillToolResponse(w, req.Stream, "present_files", `{"paths":[".deerflow/outputs/drawing.png","测试 音频.mp3"]}`, "")
			}))
			defer provider.Close()
			cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", DisableSubagents: true, PermissionMode: harness.PermissionModeFullAccess}
			if resume {
				cfg.PermissionMode = harness.PermissionModeAsk
			}
			c, err := Open(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			setupNativeFeedbackFixture(t, c, workspace, dir, "summary")
			status, err := c.channels.Status(t.Context(), "native-test")
			if err != nil {
				t.Fatal(err)
			}
			binding := status.(map[string]any)
			if binding["approval"] != harness.ApprovalAuto || binding["full_access_authorized"] != false {
				t.Fatalf("new binding inherited global permission %s", cfg.PermissionMode)
			}
			if _, err = c.channels.SetPermissions(t.Context(), "native-test", binding["revision"].(int64), string(cfg.PermissionMode)); err != nil {
				t.Fatal(err)
			}
			// A poll started at login may still carry the original Auto policy.
			// Let it finish with an empty inbox before offering the first message.
			changed := time.Now()
			for {
				state, err := c.channels.Status(t.Context(), "native-test")
				if err != nil {
					t.Fatal(err)
				}
				if state.(map[string]any)["last_success"].(time.Time).After(changed) {
					break
				}
				if time.Since(changed) >= feedbackWaitTimeout {
					t.Fatal("channel did not finish polling after permission change")
				}
				time.Sleep(25 * time.Millisecond)
			}
			putFeedbackMessage(t, dir, 1, "present the drawing")
			n := 1
			if resume {
				first := feedbackReply(t, dir, 1)
				if !strings.Contains(first.Text, "waiting_input") {
					t.Fatal("missing permission wait", first.Text)
				}
				status, err := c.channels.Status(t.Context(), "native-test")
				if err != nil {
					t.Fatal(err)
				}
				revision := status.(map[string]any)["revision"].(int64)
				// The fixture writes before the host records the send ACK and joins
				// optional feedback. Wait for that lifecycle before changing policy.
				deadline := time.NewTimer(5 * time.Second)
				ticker := time.NewTicker(25 * time.Millisecond)
				defer deadline.Stop()
				defer ticker.Stop()
				for {
					if _, err = c.channels.SetPermissions(t.Context(), "native-test", revision, harness.ApprovalFullAccess); err == nil {
						break
					}
					if !strings.Contains(err.Error(), "任务正在运行") && !strings.Contains(err.Error(), "正在处理消息") {
						t.Fatal(err)
					}
					select {
					case <-deadline.C:
						t.Fatal(err)
					case <-ticker.C:
					}
				}
				n = 2
				putFeedbackMessage(t, dir, n, "/resume")
				// Elevating the channel must not retroactively approve a waiting request.
				reply := feedbackReply(t, dir, n)
				images, err := filepath.Glob(filepath.Join(dir, "image-*.json"))
				files, fileErr := filepath.Glob(filepath.Join(dir, "file-*.json"))
				if err != nil || len(images) != 0 || fileErr != nil || len(files) != 0 || calls.Load() != 1 || !strings.Contains(reply.Text, "waiting_input") {
					t.Fatal("unexpected retroactive approval", reply.Text, calls.Load(), images, err)
				}
				return
			}
			if reply := feedbackReply(t, dir, n); !strings.Contains(reply.Text, "drawing ready") {
				t.Fatal("image run did not complete", reply.Text, calls.Load())
			}
			body := waitFeedbackFile(t, dir, fmt.Sprintf("image-%d-*.json", n), func([]byte) bool { return true })
			var sent channelproto.Send
			if json.Unmarshal(body, &sent) != nil || sent.Image == nil || sent.Image.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) {
				t.Fatal("present_files snapshot missing")
			}
			body = waitFeedbackFile(t, dir, fmt.Sprintf("file-%d-*.json", n), func([]byte) bool { return true })
			var fileSend channelproto.Send
			if len(body) >= channelproto.MaxFrame || json.Unmarshal(body, &fileSend) != nil || fileSend.File == nil ||
				fileSend.File.Name != filepath.Base(filePath) || fileSend.File.Size != int64(len(audio)) ||
				fileSend.File.SHA256 != fmt.Sprintf("%x", sha256.Sum256(audio)) || fileSend.File.Path == filePath ||
				!strings.HasSuffix(fileSend.Key, "-file-1") || fileSend.Message.ID != sent.Message.ID {
				t.Fatal("published file did not reach the original chat as a separate immutable snapshot")
			}
			var raw []byte
			if err := c.store.DB().QueryRow(`SELECT asset FROM harness_channel_images WHERE id='1' AND position=1`).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var ref harness.AssetRef
			if err := json.Unmarshal(raw, &ref); err != nil {
				t.Fatal(err)
			}
			if _, err := c.channelAttachmentPath(t.Context(), ref.SessionID, t.TempDir(), ref); err == nil {
				t.Fatal("attachment crossed workspaces")
			}
			ref.Name = "changed.mp3"
			if _, err := c.channelAttachmentPath(t.Context(), ref.SessionID, workspace, ref); err == nil {
				t.Fatal("altered metadata was accepted")
			}
			if calls.Load() != 2 {
				t.Fatal("unexpected model replay", calls.Load())
			}
		})
	}
}
