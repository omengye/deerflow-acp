package channels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

func inboundFixture(t *testing.T, payloads map[string][]byte, downloadErr error) (*Manager, *instance, *[][]harness.Content, *[]string) {
	t.Helper()
	var seenContents [][]harness.Content
	var replies []string
	m, i := feishuFixture(t)
	i.manifest.Descriptor.InboundImages = true
	i.manifest.Descriptor.InboundFiles = true
	i.manifest.Descriptor.InboundVoice = true
	m.run = func(ctx context.Context, session, workspace, prompt, approval string, bind func(string) error) (automation.Outcome, error) {
		if session == "" {
			session = "sess-inbound"
		}
		if err := bind(session); err != nil {
			return automation.Outcome{}, err
		}
		seenContents = append(seenContents, InboundContentFromContext(ctx))
		return automation.Outcome{SessionID: session, Status: "completed", Text: "收到并已处理"}, nil
	}
	m.start = func(_ context.Context, _ Manifest) (transport, channelproto.Descriptor, error) {
		p := &fakeTransport{call: func(ctx context.Context, method string, in, out any) error {
			if method != "download" {
				return errors.New("unexpected method " + method)
			}
			if downloadErr != nil {
				return downloadErr
			}
			dl := in.(channelproto.Download)
			data, ok := payloads[dl.Attachment.ID]
			if !ok {
				return channelproto.ErrDownloadFailed
			}
			digest, size, err := channelproto.WriteDownload(ctx, dl.Path, dl.MaxBytes, bytes.NewReader(data))
			if err != nil {
				return err
			}
			return assign(out, channelproto.DownloadResult{SHA256: digest, Size: size, Name: dl.Attachment.Name})
		}}
		return p, i.manifest.Descriptor, nil
	}
	return m, i, &seenContents, &replies
}

func runOneInbound(t *testing.T, m *Manager, i *instance, msg channelproto.Message) string {
	t.Helper()
	ctx := t.Context()
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
		t.Fatal(err)
	}
	var sentReply string
	p := &fakeTransport{call: func(_ context.Context, op string, in, out any) error {
		if op == "send" {
			sentReply = in.(channelproto.Send).Text
			return assign(out, map[string]bool{"sent": true})
		}
		return nil
	}}
	if handled, err := m.process(ctx, i, p, i.auth, i.cfg); err != nil || !handled {
		t.Fatalf("process failed: handled=%v err=%v", handled, err)
	}
	return sentReply
}

func TestInboundImageFileAndVoiceTranscript(t *testing.T) {
	pngBytes := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("P", 32))
	csvBytes := []byte("name,count\na,1\nb,2\n")
	pyBytes := []byte("print('hello')\n")
	wavBytes := append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), make([]byte, 24)...)

	m, i, seen, _ := inboundFixture(t, map[string][]byte{
		"img1": pngBytes,
		"csv1": csvBytes,
		"py1":  pyBytes,
		"wav1": wavBytes,
	}, nil)

	// 1. Image-only message
	msg := message("m-img", "alice")
	msg.CreatedMS, msg.Text = 10, ""
	msg.Attachments = []channelproto.InboundAttachment{{ID: "img1", Kind: "image", Source: json.RawMessage(`{"k":"1"}`)}}
	reply := runOneInbound(t, m, i, msg)
	if reply != "收到并已处理" {
		t.Fatalf("unexpected reply: %q", reply)
	}
	if len(*seen) != 1 || len((*seen)[0]) != 2 || (*seen)[0][1].Type != "image" || (*seen)[0][1].MimeType != "image/png" {
		t.Fatalf("unexpected image content: %+v", *seen)
	}

	// 2. CSV + Python file message
	msg2 := message("m-files", "alice")
	msg2.CreatedMS, msg2.Text = 11, "分析这两个文件"
	msg2.Attachments = []channelproto.InboundAttachment{
		{ID: "csv1", Kind: "file", Name: "metrics.csv", Source: json.RawMessage(`{"k":"2"}`)},
		{ID: "py1", Kind: "file", Name: "script.py", Source: json.RawMessage(`{"k":"3"}`)},
	}
	runOneInbound(t, m, i, msg2)
	got := (*seen)[1]
	if len(got) != 3 || got[1].Type != "attachment" || got[1].Name != "metrics.csv" || got[2].Type != "resource" || got[2].Name != "script.py" {
		t.Fatalf("unexpected file contents: %+v", got)
	}

	// 3. WeChat-style voice message with provider transcript (must not require download!)
	msg3 := message("m-voice-text", "alice")
	msg3.CreatedMS, msg3.Text = 12, ""
	msg3.Attachments = []channelproto.InboundAttachment{{ID: "missing-no-download", Kind: "voice", DurationMS: 3200, Transcript: "明天上午九点提醒我开会"}}
	runOneInbound(t, m, i, msg3)
	gotVoice := (*seen)[2]
	if len(gotVoice) != 1 || gotVoice[0].Type != "text" || !strings.Contains(gotVoice[0].Text, "明天上午九点提醒我开会") || !strings.Contains(gotVoice[0].Text, "3秒") {
		t.Fatalf("unexpected voice transcript content: %+v", gotVoice)
	}

	// 4. Native WAV voice message -> audio block
	msg4 := message("m-voice-wav", "alice")
	msg4.CreatedMS, msg4.Text = 13, ""
	msg4.Attachments = []channelproto.InboundAttachment{{ID: "wav1", Kind: "voice", Source: json.RawMessage(`{"k":"4"}`)}}
	runOneInbound(t, m, i, msg4)
	gotWav := (*seen)[3]
	if len(gotWav) != 2 || gotWav[1].Type != "audio" || gotWav[1].MimeType != "audio/wav" {
		t.Fatalf("unexpected wav audio content: %+v", gotWav)
	}

	// 5. History preview shows media summary for textless messages
	page, err := m.SessionMessages(t.Context(), i.id, i.auth.Account, "sess-inbound", 0)
	if err != nil || len(page.Items) < 4 {
		t.Fatalf("history: %+v %v", page, err)
	}
	foundImgPreview := false
	for _, item := range page.Items {
		if item.ID == "m-img" && item.Preview == "[图片]" {
			foundImgPreview = true
		}
	}
	if !foundImgPreview {
		t.Fatalf("missing image preview in session messages: %+v", page.Items)
	}
}

func TestInboundVoiceOGGTranscodeAndFallback(t *testing.T) {
	oggBytes := []byte("OggS" + strings.Repeat("O", 24))
	wavBytes := append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), make([]byte, 24)...)

	orig := transcodeAudioToWAV
	t.Cleanup(func() { transcodeAudioToWAV = orig })

	// Transcode succeeds -> audio/wav delivered to model
	transcodeAudioToWAV = func(_ context.Context, _, _ string, _ int64) ([]byte, error) {
		return wavBytes, nil
	}
	m, i, seen, _ := inboundFixture(t, map[string][]byte{"ogg1": oggBytes}, nil)
	msg := message("m-ogg-ok", "alice")
	msg.CreatedMS, msg.Text = 20, ""
	msg.Attachments = []channelproto.InboundAttachment{{ID: "ogg1", Kind: "voice", MimeType: "audio/ogg", Source: json.RawMessage(`{"k":"1"}`)}}
	reply := runOneInbound(t, m, i, msg)
	if reply != "收到并已处理" || len(*seen) != 1 || len((*seen)[0]) != 2 || (*seen)[0][1].Type != "audio" || (*seen)[0][1].MimeType != "audio/wav" {
		t.Fatalf("expected transcoded wav, reply=%q seen=%+v", reply, *seen)
	}

	// ffmpeg missing -> returns clear Chinese guidance without calling model
	transcodeAudioToWAV = func(_ context.Context, _, _ string, _ int64) ([]byte, error) {
		return nil, errFFmpegUnavailable
	}
	msg2 := message("m-ogg-no-ffmpeg", "alice")
	msg2.CreatedMS, msg2.Text = 21, ""
	msg2.Attachments = []channelproto.InboundAttachment{{ID: "ogg1", Kind: "voice", MimeType: "audio/ogg", Source: json.RawMessage(`{"k":"1"}`)}}
	reply2 := runOneInbound(t, m, i, msg2)
	if !strings.Contains(reply2, "ffmpeg") || len(*seen) != 1 {
		t.Fatalf("expected ffmpeg notice without model call, reply=%q calls=%d", reply2, len(*seen))
	}
}

func TestInboundDownloadDeniedDoesNotInvokeModel(t *testing.T) {
	m, i, seen, _ := inboundFixture(t, nil, channelproto.ErrDownloadDenied)
	msg := message("m-denied", "alice")
	msg.CreatedMS, msg.Text = 30, ""
	msg.Attachments = []channelproto.InboundAttachment{{ID: "img1", Kind: "image", Source: json.RawMessage(`{"k":"1"}`)}}
	reply := runOneInbound(t, m, i, msg)
	if !strings.Contains(reply, "拒绝") || !strings.Contains(reply, "im:resource") || len(*seen) != 0 {
		t.Fatalf("expected permission hint without model call, reply=%q calls=%d", reply, len(*seen))
	}
}
