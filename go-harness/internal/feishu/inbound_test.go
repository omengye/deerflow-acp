package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeFeishuEvent(t *testing.T, msgType, content string) *larkim.P2MessageReceiveV1 {
	t.Helper()
	encodedContent, _ := json.Marshal(content)
	raw := `{"schema":"2.0","header":{"event_type":"im.message.receive_v1","event_id":"evt_1","app_id":"cli_demo","tenant_key":"tenant1"},"event":{"sender":{"sender_id":{"open_id":"ou_person"},"sender_type":"user","tenant_key":"tenant1"},"message":{"message_id":"om_original","chat_id":"oc_dm","chat_type":"p2p","message_type":"` + msgType + `","create_time":"1800000000000","content":` + string(encodedContent) + `}}}`
	var e larkim.P2MessageReceiveV1
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		t.Fatal(err)
	}
	return &e
}

func TestFeishuNormalizeInboundImageFileAudioPost(t *testing.T) {
	imgEvent := makeFeishuEvent(t, "image", `{"image_key":"img_v3_001"}`)
	msg, ok := normalize("cli_demo", imgEvent)
	if !ok || msg.Unsupported || len(msg.Attachments) != 1 || msg.Attachments[0].Kind != "image" {
		t.Fatalf("bad image event: ok=%v msg=%+v", ok, msg)
	}

	fileEvent := makeFeishuEvent(t, "file", `{"file_key":"file_v3_001","file_name":"../quarterly.xlsx"}`)
	msg, ok = normalize("cli_demo", fileEvent)
	if !ok || msg.Unsupported || len(msg.Attachments) != 1 || msg.Attachments[0].Kind != "file" || msg.Attachments[0].Name != "quarterly.xlsx" {
		t.Fatalf("bad file event: ok=%v msg=%+v", ok, msg)
	}

	audioEvent := makeFeishuEvent(t, "audio", `{"file_key":"file_v3_audio","duration":4200}`)
	msg, ok = normalize("cli_demo", audioEvent)
	if !ok || msg.Unsupported || len(msg.Attachments) != 1 || msg.Attachments[0].Kind != "voice" || msg.Attachments[0].DurationMS != 4200 || msg.Attachments[0].MimeType != "audio/ogg" {
		t.Fatalf("bad audio event: ok=%v msg=%+v", ok, msg)
	}

	postEvent := makeFeishuEvent(t, "post", `{"title":"周报","content":[[{"tag":"text","text":"请分析这张图："},{"tag":"img","image_key":"img_v3_post1"}]]}`)
	msg, ok = normalize("cli_demo", postEvent)
	if !ok || msg.Unsupported || !strings.Contains(msg.Text, "周报") || !strings.Contains(msg.Text, "请分析这张图") || len(msg.Attachments) != 1 || msg.Attachments[0].Kind != "image" {
		t.Fatalf("bad post event: ok=%v msg=%+v", ok, msg)
	}

	videoEvent := makeFeishuEvent(t, "media", `{"file_key":"file_v3_vid"}`)
	msg, ok = normalize("cli_demo", videoEvent)
	if !ok || !msg.Unsupported {
		t.Fatalf("expected video media event to stay unsupported: %+v", msg)
	}
}

func TestFeishuDownloadResource(t *testing.T) {
	pngBytes := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("B", 24))
	oggBytes := []byte("OggS" + strings.Repeat("C", 24))
	tokens := 0
	p := NewPlugin()
	p.domain = "https://open.feishu.cn"
	p.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/v3/tenant_access_token/internal"):
			tokens++
			body := `{"code":0,"tenant_access_token":"tok-1","expire":7200}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
		case r.URL.Path == "/open-apis/im/v1/messages/om_original/resources/img_v3_001":
			if r.URL.Query().Get("type") != "image" || r.Header.Get("Authorization") != "Bearer tok-1" {
				t.Fatalf("bad image resource request: %s auth=%s", r.URL.RawQuery, r.Header.Get("Authorization"))
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(pngBytes)), Header: http.Header{"Content-Type": {"image/png"}}}, nil
		case r.URL.Path == "/open-apis/im/v1/messages/om_original/resources/file_v3_audio":
			if r.URL.Query().Get("type") != "file" {
				t.Fatalf("bad audio resource query: %s", r.URL.RawQuery)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(oggBytes)), Header: http.Header{"Content-Type": {"application/octet-stream"}}}, nil
		case r.URL.Path == "/open-apis/im/v1/messages/om_original/resources/file_v3_denied":
			return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(`{"code":99991672}`)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
			return nil, nil
		}
	})}
	defer p.Close()

	secret, _ := json.Marshal(credentials{AppID: "cli_demo", Secret: "sec"})
	auth := channelproto.Auth{Account: "cli_demo", Owner: "tenant1:ou_person", Secret: secret}
	rc, _ := json.Marshal(replyContext{Message: "om_original", Chat: "oc_dm", Sender: "tenant1:ou_person"})
	msg := channelproto.Message{ID: "tenant1:om_original", Conversation: "oc_dm", Sender: "tenant1:ou_person", Context: string(rc)}

	// Image download
	imgSrc, _ := marshalResourceSource("om_original", "img_v3_001", "image")
	stage := filepath.Join(t.TempDir(), "img.bin")
	_ = os.WriteFile(stage, nil, 0600)
	reqRaw, _ := json.Marshal(channelproto.Download{
		Auth: auth, Message: msg,
		Attachment: channelproto.InboundAttachment{ID: "0", Kind: "image", Source: imgSrc},
		Path:       stage, MaxBytes: 1 << 20,
	})
	resAny, err := p.Handle(context.Background(), "download", reqRaw)
	if err != nil {
		t.Fatal(err)
	}
	res := resAny.(channelproto.DownloadResult)
	if res.MimeType != "image/png" || res.Size != int64(len(pngBytes)) || tokens != 1 {
		t.Fatalf("unexpected image result: %+v tokens=%d", res, tokens)
	}
	got, err := channelproto.ReadDownload(context.Background(), stage, res.SHA256, res.Size, 1<<20)
	if err != nil || !bytes.Equal(got, pngBytes) {
		t.Fatalf("image bytes mismatch: %v", err)
	}

	// Audio download
	audioSrc, _ := marshalResourceSource("om_original", "file_v3_audio", "file")
	stageAudio := filepath.Join(t.TempDir(), "audio.bin")
	_ = os.WriteFile(stageAudio, nil, 0600)
	reqRaw, _ = json.Marshal(channelproto.Download{
		Auth: auth, Message: msg,
		Attachment: channelproto.InboundAttachment{ID: "0", Kind: "voice", Source: audioSrc},
		Path:       stageAudio, MaxBytes: 1 << 20,
	})
	resAny, err = p.Handle(context.Background(), "download", reqRaw)
	if err != nil {
		t.Fatal(err)
	}
	res = resAny.(channelproto.DownloadResult)
	if res.MimeType != "audio/ogg" || res.Size != int64(len(oggBytes)) {
		t.Fatalf("unexpected audio result: %+v", res)
	}

	// 403 permission denied -> ErrDownloadDenied
	deniedSrc, _ := marshalResourceSource("om_original", "file_v3_denied", "file")
	stageDenied := filepath.Join(t.TempDir(), "denied.bin")
	_ = os.WriteFile(stageDenied, nil, 0600)
	reqRaw, _ = json.Marshal(channelproto.Download{
		Auth: auth, Message: msg,
		Attachment: channelproto.InboundAttachment{ID: "0", Kind: "file", Source: deniedSrc},
		Path:       stageDenied, MaxBytes: 1 << 20,
	})
	if _, err := p.Handle(context.Background(), "download", reqRaw); !errors.Is(err, channelproto.ErrDownloadDenied) {
		t.Fatalf("expected ErrDownloadDenied, got %v", err)
	}

	// Cross-message tampering rejected
	tamperedSrc, _ := marshalResourceSource("om_other", "img_v3_001", "image")
	stageTampered := filepath.Join(t.TempDir(), "tampered.bin")
	_ = os.WriteFile(stageTampered, nil, 0600)
	reqRaw, _ = json.Marshal(channelproto.Download{
		Auth: auth, Message: msg,
		Attachment: channelproto.InboundAttachment{ID: "0", Kind: "image", Source: tamperedSrc},
		Path:       stageTampered, MaxBytes: 1 << 20,
	})
	if _, err := p.Handle(context.Background(), "download", reqRaw); !errors.Is(err, channelproto.ErrDownloadFailed) {
		t.Fatalf("expected ErrDownloadFailed on cross-message source, got %v", err)
	}
}
