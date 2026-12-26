package deerflow

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func TestChannelInboundMultimodalThroughClient(t *testing.T) {
	workspace := testutil.CanonicalTempDir(t)
	var seen []harness.Content
	cfg := Config{
		DataDir: t.TempDir(),
		Model:   "default",
		Media: harness.MediaConfig{
			VisionModels: []string{"default"},
			AudioModels:  []string{"default"},
		},
		Engine: engineFunc(func(ctx context.Context, r harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
			seen = append([]harness.Content(nil), r.Input...)
			return harness.RunResult{StopReason: "end_turn"}, emit(ctx, harness.RunEvent{Kind: "text_delta", Text: "ok"})
		}),
	}
	c, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. Image + CSV attachment reach engine as durable session assets
	wavBytes := append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), make([]byte, 24)...)
	ctx := channels.WithInboundContent(t.Context(), []harness.Content{
		{Type: "text", Text: "请分析图片、表格和语音"},
		{Type: "image", Name: "shot.png", MimeType: "image/png", Data: imageFixture(t)},
		{Type: "attachment", Name: "data.csv", Text: "col,val\nx,1\n"},
		{Type: "audio", Name: "clip.wav", MimeType: "audio/wav", Data: base64.StdEncoding.EncodeToString(wavBytes)},
	})
	var boundSession string
	out, err := c.channelRun(ctx, "", workspace, "", harness.ApprovalAuto, func(id string) error {
		boundSession = id
		return nil
	})
	if err != nil || out.Status != "completed" || out.Text != "ok" {
		t.Fatalf("channelRun failed: out=%+v err=%v", out, err)
	}
	if len(seen) != 4 || seen[1].Type != "image" || seen[1].Asset == nil ||
		seen[2].Type != "resource_link" || seen[2].Asset == nil ||
		seen[3].Type != "audio" || seen[3].Asset == nil {
		t.Fatalf("expected normalized session assets, got %+v", seen)
	}
	x, err := c.service.Store.Session(t.Context(), boundSession)
	if err != nil {
		t.Fatal(err)
	}
	chunk, err := c.assets.ReadAttachment(t.Context(), x, seen[2].Asset.ID, 0, 4096)
	if err != nil || !strings.Contains(chunk.Text, "col,val") {
		t.Fatalf("expected readable inbound CSV attachment: %+v %v", chunk, err)
	}
}

func TestChannelInboundMediaCapabilityNotices(t *testing.T) {
	workspace := testutil.CanonicalTempDir(t)
	cfg := Config{
		DataDir: t.TempDir(),
		Engine: engineFunc(func(ctx context.Context, r harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
			return harness.RunResult{StopReason: "end_turn"}, nil
		}),
	}
	c, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Vision disabled -> clear Chinese guidance
	imgCtx := channels.WithInboundContent(t.Context(), []harness.Content{
		{Type: "text", Text: "看看图"},
		{Type: "image", Name: "shot.png", MimeType: "image/png", Data: imageFixture(t)},
	})
	out, err := c.channelRun(imgCtx, "", workspace, "", harness.ApprovalAuto, func(string) error { return nil })
	if err == nil || !strings.Contains(out.Attention, "支持图片输入") {
		t.Fatalf("expected vision guidance, out=%+v err=%v", out, err)
	}

	// Audio disabled -> clear Chinese guidance
	wavBytes := append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), make([]byte, 24)...)
	audioCtx := channels.WithInboundContent(t.Context(), []harness.Content{
		{Type: "text", Text: "听一下"},
		{Type: "audio", Name: "clip.wav", MimeType: "audio/wav", Data: base64.StdEncoding.EncodeToString(wavBytes)},
	})
	out, err = c.channelRun(audioCtx, "", workspace, "", harness.ApprovalAuto, func(string) error { return nil })
	if err == nil || !strings.Contains(out.Attention, "支持音频输入") {
		t.Fatalf("expected audio guidance, out=%+v err=%v", out, err)
	}
}
