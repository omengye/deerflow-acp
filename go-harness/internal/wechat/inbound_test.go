package wechat

import (
	"bytes"
	"context"
	"crypto/aes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

func encryptTestAES128ECB(key, plain []byte) []byte {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	out := make([]byte, len(plain)+pad)
	copy(out, plain)
	for i := len(plain); i < len(out); i++ {
		out[i] = byte(pad)
	}
	for i := 0; i < len(out); i += aes.BlockSize {
		block.Encrypt(out[i:i+aes.BlockSize], out[i:i+aes.BlockSize])
	}
	return out
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWeChatPollInboundMediaAndVoice(t *testing.T) {
	p := NewPlugin()
	p.client.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/ilink/bot/getupdates" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		payload := map[string]any{
			"ret": 0, "errcode": 0, "get_updates_buf": "cur-2",
			"msgs": []any{
				map[string]any{
					"message_id": "m-img", "message_type": 1, "from_user_id": "u1", "context_token": "ctx1",
					"item_list": []any{
						map[string]any{"type": 1, "text_item": map[string]any{"text": "看看这张图"}},
						map[string]any{"type": 2, "image_item": map[string]any{
							"aeskey":   "00112233445566778899aabbccddeeff",
							"mid_size": 1024,
							"media":    map[string]any{"encrypt_query_param": "img-param", "encrypt_type": 1},
						}},
					},
				},
				map[string]any{
					"message_id": "m-file", "message_type": 1, "from_user_id": "u1", "context_token": "ctx2",
					"item_list": []any{
						map[string]any{"type": 4, "file_item": map[string]any{
							"file_name": "../report.pdf", "len": "4096",
							"media": map[string]any{"encrypt_query_param": "file-param", "aes_key": base64.StdEncoding.EncodeToString([]byte("00112233445566778899aabbccddeeff")), "encrypt_type": 1},
						}},
					},
				},
				map[string]any{
					"message_id": "m-voice", "message_type": 1, "from_user_id": "u1", "context_token": "ctx3",
					"item_list": []any{
						map[string]any{"type": 3, "voice_item": map[string]any{
							"encode_type": 6, "playtime": 3400, "text": "帮我查一下今天的日程",
							"media": map[string]any{"encrypt_query_param": "voice-param", "aes_key": base64.StdEncoding.EncodeToString(make([]byte, 16)), "encrypt_type": 1},
						}},
					},
				},
				map[string]any{
					"message_id": "m-video", "message_type": 1, "from_user_id": "u1", "context_token": "ctx4",
					"item_list": []any{map[string]any{"type": 5}},
				},
			},
		}
		raw, _ := json.Marshal(payload)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header)}, nil
	})}

	secret, _ := json.Marshal(Credentials{Token: "tok", BotID: "bot1"})
	params, _ := json.Marshal(channelproto.Poll{Auth: channelproto.Auth{Account: "bot1", Owner: "u1", Secret: secret}, Cursor: "cur-1"})
	res, err := p.Handle(context.Background(), "poll", params)
	if err != nil {
		t.Fatal(err)
	}
	batch := res.(channelproto.Batch)
	if len(batch.Messages) != 4 {
		t.Fatalf("got %d messages", len(batch.Messages))
	}
	imgMsg := batch.Messages[0]
	if imgMsg.Unsupported || imgMsg.Text != "看看这张图" || len(imgMsg.Attachments) != 1 || imgMsg.Attachments[0].Kind != "image" {
		t.Fatalf("bad image message: %+v", imgMsg)
	}
	fileMsg := batch.Messages[1]
	if fileMsg.Unsupported || len(fileMsg.Attachments) != 1 || fileMsg.Attachments[0].Kind != "file" || fileMsg.Attachments[0].Name != "report.pdf" || fileMsg.Attachments[0].Size != 4096 {
		t.Fatalf("bad file message: %+v", fileMsg)
	}
	voiceMsg := batch.Messages[2]
	if voiceMsg.Unsupported || len(voiceMsg.Attachments) != 1 || voiceMsg.Attachments[0].Kind != "voice" || voiceMsg.Attachments[0].Transcript != "帮我查一下今天的日程" || voiceMsg.Attachments[0].DurationMS != 3400 {
		t.Fatalf("bad voice message: %+v", voiceMsg)
	}
	if !batch.Messages[3].Unsupported {
		t.Fatalf("expected unknown video item to remain unsupported: %+v", batch.Messages[3])
	}
}

func TestWeChatDownloadDecryptsAES128ECB(t *testing.T) {
	keyHex := "00112233445566778899aabbccddeeff"
	key, _ := hex.DecodeString(keyHex)
	pngBytes := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("A", 32))
	ciphertext := encryptTestAES128ECB(key, pngBytes)

	p := NewPlugin()
	p.client.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" {
			t.Fatal("bot credentials leaked to CDN")
		}
		if r.URL.Hostname() != "novac2c.cdn.weixin.qq.com" || r.URL.Path != "/c2c/download" {
			t.Fatalf("unexpected CDN url %s", r.URL.String())
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(ciphertext)), Header: make(http.Header)}, nil
	})}

	secret, _ := json.Marshal(Credentials{Token: "tok", BotID: "bot1"})
	for _, tc := range []struct {
		name string
		src  downloadSource
	}{
		{"raw hex aeskey", downloadSource{EncryptQueryParam: "p1", RawAESKeyHex: keyHex, EncryptType: 1}},
		{"base64 raw key", downloadSource{EncryptQueryParam: "p2", AESKey: base64.StdEncoding.EncodeToString(key), EncryptType: 1}},
		{"base64 hex key", downloadSource{EncryptQueryParam: "p3", AESKey: base64.StdEncoding.EncodeToString([]byte(keyHex)), EncryptType: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage := filepath.Join(t.TempDir(), "img.bin")
			if err := os.WriteFile(stage, nil, 0600); err != nil {
				t.Fatal(err)
			}
			srcRaw, _ := json.Marshal(tc.src)
			reqRaw, _ := json.Marshal(channelproto.Download{
				Auth:       channelproto.Auth{Account: "bot1", Owner: "u1", Secret: secret},
				Message:    channelproto.Message{ID: "m1", Conversation: "u1", Sender: "u1"},
				Attachment: channelproto.InboundAttachment{ID: "0", Kind: "image", Source: srcRaw},
				Path:       stage,
				MaxBytes:   1 << 20,
			})
			resAny, err := p.Handle(context.Background(), "download", reqRaw)
			if err != nil {
				t.Fatal(err)
			}
			res := resAny.(channelproto.DownloadResult)
			if res.MimeType != "image/png" || res.Size != int64(len(pngBytes)) {
				t.Fatalf("unexpected download result: %+v", res)
			}
			got, err := channelproto.ReadDownload(context.Background(), stage, res.SHA256, res.Size, 1<<20)
			if err != nil || !bytes.Equal(got, pngBytes) {
				t.Fatalf("decrypted bytes mismatch: %v", err)
			}
		})
	}

	// Reject non-weixin CDN URL
	badSrc, _ := json.Marshal(downloadSource{FullURL: "https://evil.example/file", RawAESKeyHex: keyHex, EncryptType: 1})
	stage := filepath.Join(t.TempDir(), "bad.bin")
	_ = os.WriteFile(stage, nil, 0600)
	reqRaw, _ := json.Marshal(channelproto.Download{
		Auth:       channelproto.Auth{Account: "bot1", Owner: "u1", Secret: secret},
		Message:    channelproto.Message{ID: "m1", Conversation: "u1", Sender: "u1"},
		Attachment: channelproto.InboundAttachment{ID: "0", Kind: "image", Source: badSrc},
		Path:       stage,
		MaxBytes:   1 << 20,
	})
	if _, err := p.Handle(context.Background(), "download", reqRaw); !errors.Is(err, channelproto.ErrDownloadFailed) {
		t.Fatalf("expected ErrDownloadFailed for untrusted CDN host, got %v", err)
	}
}
