package wechat

import (
	"bytes"
	"crypto/aes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

func TestWeChatNativeFileThroughPlugin(t *testing.T) {
	original := []byte("ID3\x00fixture-raw-audio")
	path := filepath.Join(t.TempDir(), "private.blob")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"ok", "bad_owner", "mixed", "invalid_name", "expired", "cdn_failed", "lost_ack"} {
		t.Run(mode, func(t *testing.T) {
			in := channelproto.Send{
				Auth:    channelproto.Auth{Account: "bot", Owner: "alice", Secret: json.RawMessage(`{"bot_token":"test","ilink_bot_id":"bot"}`)},
				Message: channelproto.Message{Sender: "alice", Conversation: "alice", Context: "reply-token"},
				Key:     "reply-file-1",
				File:    &channelproto.File{Name: "测试 音频.mp3", MimeType: "audio/mpeg", Path: path, Size: int64(len(original)), SHA256: fmt.Sprintf("%x", sha256.Sum256(original))},
			}
			var want error
			network := true
			switch mode {
			case "bad_owner":
				in.Message.Sender = "bob"
				want, network = channelproto.ErrFileNotSent, false
			case "mixed":
				in.Image = &channelproto.Image{}
				want, network = channelproto.ErrFileNotSent, false
			case "invalid_name":
				in.File.Name = "../secrets"
				want, network = channelproto.ErrFileNotSent, false
			case "expired":
				want = channelproto.ErrAuthExpired
			case "cdn_failed":
				want = channelproto.ErrFileNotSent
			}
			var key string
			var uploads, sends int
			p := NewPlugin()
			p.client = fakeClient(func(r *http.Request) (*http.Response, error) {
				if !network {
					t.Fatal("invalid attachment reached network")
				}
				switch r.URL.Path {
				case "/ilink/bot/getuploadurl":
					if mode == "expired" {
						return response(`{"errcode":-14}`), nil
					}
					var metadata struct {
						Type    int    `json:"media_type"`
						RawSize int    `json:"rawsize"`
						Key     string `json:"aeskey"`
						To      string `json:"to_user_id"`
					}
					if json.NewDecoder(r.Body).Decode(&metadata) != nil || metadata.Type != 3 || metadata.RawSize != len(original) || metadata.To != "alice" {
						t.Fatal("wrong file upload metadata")
					}
					key = metadata.Key
					return response(`{"upload_param":"temporary"}`), nil
				case "/c2c/upload":
					uploads++
					if r.Header.Get("Authorization") != "" {
						t.Fatal("bot token sent to CDN")
					}
					if mode == "cdn_failed" {
						res := response("")
						res.StatusCode = 400
						return res, nil
					}
					data, err := io.ReadAll(r.Body)
					secret, _ := hex.DecodeString(key)
					block, blockErr := aes.NewCipher(secret)
					if err != nil || blockErr != nil || len(data)%aes.BlockSize != 0 || len(data) <= len(original) {
						t.Fatal("invalid encrypted upload")
					}
					for n := 0; n < len(data); n += aes.BlockSize {
						block.Decrypt(data[n:n+aes.BlockSize], data[n:n+aes.BlockSize])
					}
					if !bytes.Equal(data[:len(original)], original) {
						t.Fatal("file bytes changed")
					}
					res := response("")
					res.Header.Set("x-encrypted-param", "file-param")
					return res, nil
				case "/ilink/bot/sendmessage":
					sends++
					var payload struct {
						Msg struct {
							ID    string `json:"client_id"`
							To    string `json:"to_user_id"`
							Token string `json:"context_token"`
							Items []struct {
								Type int `json:"type"`
								File struct {
									Name  string `json:"file_name"`
									Len   string `json:"len"`
									Media struct {
										Param string `json:"encrypt_query_param"`
										Key   string `json:"aes_key"`
										Type  int    `json:"encrypt_type"`
									} `json:"media"`
								} `json:"file_item"`
							} `json:"item_list"`
						} `json:"msg"`
					}
					if json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Msg.ID != in.Key || payload.Msg.To != "alice" || payload.Msg.Token != "reply-token" || len(payload.Msg.Items) != 1 {
						t.Fatal("wrong destination or file message shape")
					}
					item := payload.Msg.Items[0]
					if item.Type != 4 || item.File.Name != in.File.Name || item.File.Len != strconv.Itoa(len(original)) ||
						item.File.Media.Key != base64.StdEncoding.EncodeToString([]byte(key)) || item.File.Media.Param != "file-param" || item.File.Media.Type != 1 {
						t.Fatal("wrong file reference")
					}
					if mode == "lost_ack" {
						return nil, errors.New("lost response")
					}
					return response(`{"ret":0}`), nil
				default:
					t.Fatal("unexpected request")
					return nil, nil
				}
			})
			raw, _ := json.Marshal(in)
			_, err := p.Handle(t.Context(), "send", raw)
			if !Descriptor().OutboundFiles {
				t.Fatal("missing file capability")
			}
			if mode == "lost_ack" {
				if err == nil || errors.Is(err, channelproto.ErrFileNotSent) || sends != 1 {
					t.Fatal("ambiguous send lost", err, sends)
				}
			} else if !errors.Is(err, want) || mode == "ok" && (uploads != 1 || sends != 1) || mode != "ok" && sends != 0 {
				t.Fatalf("err=%v uploads=%d sends=%d", err, uploads, sends)
			}
		})
	}
}
