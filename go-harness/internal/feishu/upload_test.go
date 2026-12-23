package feishu

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

func attachmentRequest(t *testing.T) (channelproto.Send, []byte) {
	t.Helper()
	var e larkim.P2MessageReceiveV1
	if err := json.Unmarshal([]byte(testEvent), &e); err != nil {
		t.Fatal(err)
	}
	msg, _ := normalize("cli_demo", &e)
	data := []byte("ID3\x00original audio bytes")
	path := filepath.Join(t.TempDir(), "private.blob")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return channelproto.Send{
		Message: msg, Key: "reply-file-0",
		Auth: channelproto.Auth{Owner: msg.Sender, Account: "cli_demo", Secret: json.RawMessage(`{"app_id":"cli_demo","app_secret":"fixture"}`)},
		File: &channelproto.File{Name: "测试 音频.mp3", Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Size: int64(len(data)), MimeType: "audio/mpeg"},
	}, data
}

func TestFeishuAttachmentUploadAndOriginalReply(t *testing.T) {
	for _, tc := range []struct {
		mode             string
		want             error
		uploads, replies int32
	}{
		{"file", nil, 1, 1}, {"image", nil, 1, 1}, {"upload_expired", nil, 2, 1},
		{"reply_expired", nil, 1, 2}, {"no_scope", channelproto.ErrUploadDenied, 1, 0},
		{"forbidden", channelproto.ErrUploadDenied, 1, 0}, {"rate_limited", channelproto.ErrRateLimited, 1, 0},
		{"missing_key", channelproto.ErrFileNotSent, 1, 0}, {"upload_error", channelproto.ErrFileNotSent, 1, 0},
		{"lost_reply", errUnavailable, 1, 1}, {"foreign_chat", channelproto.ErrReplyUnavailable, 0, 0},
		{"mixed", channelproto.ErrSendRejected, 0, 0}, {"tampered", channelproto.ErrFileNotSent, 0, 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			in, data := attachmentRequest(t)
			kind, name := "file", in.File.Name
			switch tc.mode {
			case "image":
				kind = "image"
				data = []byte("\x89PNG\r\n\x1a\nfixture")
				if err := os.WriteFile(in.File.Path, data, 0600); err != nil {
					t.Fatal(err)
				}
				in.Image = &channelproto.Image{Path: in.File.Path, Size: int64(len(data)), MimeType: "image/png", SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
				in.File = nil
			case "foreign_chat":
				in.Message.Conversation = "oc_wrong"
			case "mixed":
				in.Text = "wrong"
			case "tampered":
				in.File.SHA256 = "wrong"
			}
			var tokens, uploads, replies atomic.Int32
			var uuid atomic.Value
			mux := http.NewServeMux()
			mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"code":0,"tenant_access_token":"token%d","expire":7200}`, tokens.Add(1))
			})
			mux.HandleFunc("/open-apis/im/v1/"+kind+"s", func(w http.ResponseWriter, r *http.Request) {
				n := uploads.Add(1)
				if r.Method != "POST" || r.Header.Get("Authorization") != fmt.Sprintf("Bearer token%d", tokens.Load()) {
					t.Error("missing upload authorization")
				}
				part, header, err := r.FormFile(kind)
				if err != nil {
					t.Error(err)
					return
				}
				defer part.Close()
				got, err := io.ReadAll(part)
				if err != nil || !bytes.Equal(got, data) {
					t.Error("uploaded different content", err)
				}
				if kind == "file" && (r.FormValue("file_type") != "stream" || r.FormValue("file_name") != name || header.Filename != name) {
					t.Error("lost original file metadata", r.MultipartForm.Value, header.Filename)
				}
				if kind == "image" && r.FormValue("image_type") != "message" {
					t.Error("wrong image purpose")
				}
				w.Header().Set("Content-Type", "application/json")
				switch tc.mode {
				case "upload_expired":
					if n == 1 {
						io.WriteString(w, `{"code":99991663}`)
						return
					}
				case "no_scope":
					io.WriteString(w, `{"code":99991672,"msg":"private details"}`)
					return
				case "forbidden":
					w.WriteHeader(http.StatusForbidden)
					return
				case "rate_limited":
					w.WriteHeader(http.StatusTooManyRequests)
					return
				case "missing_key":
					io.WriteString(w, `{"code":0,"data":{}}`)
					return
				case "upload_error":
					http.Error(w, "private provider error", 502)
					return
				}
				fmt.Fprintf(w, `{"code":0,"data":{"%s_key":"fixture-key"}}`, kind)
			})
			mux.HandleFunc("/open-apis/im/v1/messages/om_original/reply", func(w http.ResponseWriter, r *http.Request) {
				n := replies.Add(1)
				var fields map[string]string
				if json.NewDecoder(r.Body).Decode(&fields) != nil || fields["msg_type"] != kind || fields["content"] != fmt.Sprintf(`{"%s_key":"fixture-key"}`, kind) || len(fields["uuid"]) != 48 {
					t.Error("unexpected reply", fields)
				}
				if n == 1 {
					uuid.Store(fields["uuid"])
				} else if uuid.Load() != fields["uuid"] {
					t.Error("changed reply uuid")
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.mode == "lost_reply" {
					io.WriteString(w, `{"code":0,"data":{}}`)
					return
				}
				if tc.mode == "reply_expired" && n == 1 {
					io.WriteString(w, `{"code":99991663}`)
					return
				}
				io.WriteString(w, `{"code":0,"data":{"message_id":"om_delivered"}}`)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			p := NewPlugin()
			defer p.Close()
			p.domain = server.URL
			raw, err := json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.Handle(t.Context(), "send", raw)
			if !errors.Is(err, tc.want) || uploads.Load() != tc.uploads || replies.Load() != tc.replies || tc.uploads == 0 && tokens.Load() != 0 {
				t.Fatalf("err=%v tokens=%d uploads=%d replies=%d", err, tokens.Load(), uploads.Load(), replies.Load())
			}
		})
	}
}
