package feishu

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

// Only the test binary accepts an alternate provider endpoint. The released
// plugin uses the official Feishu endpoint for login, polling and replies.
func TestFeishuChildProcess(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "loopback-feishu" {
		return
	}
	out := os.Stdout
	os.Stdout = os.Stderr
	p := NewPlugin()
	p.domain = os.Args[len(os.Args)-1]
	err := channelproto.Serve(context.Background(), os.Stdin, out, p)
	p.Close()
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestBoundPrivateChatThroughHost(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	socket := make(chan *websocket.Conn, 1)
	answers := make(chan string, 4)
	sample, data := attachmentRequest(t)
	file := sample.File
	ref := harness.AssetRef{SessionID: "test-session", ID: "test-file", Name: file.Name, SHA256: file.SHA256, Size: file.Size, MimeType: file.MimeType, Kind: harness.AssetArtifact}
	var uploads atomic.Int32
	mux.HandleFunc("/open-apis/im/v1/files", func(w http.ResponseWriter, r *http.Request) {
		uploads.Add(1)
		part, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer part.Close()
		got, err := io.ReadAll(part)
		if err != nil || !bytes.Equal(data, got) || header.Filename != ref.Name || r.FormValue("file_type") != "stream" {
			t.Error("uploaded file changed across stdio")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":0,"data":{"file_key":"file_loopback"}}`)
	})
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":0,"tenant_access_token":"loopback-token","expire":7200}`)
	})
	mux.HandleFunc(larkws.GenEndpointUri, func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(larkws.EndpointResp{Data: &larkws.Endpoint{
			Url: "ws" + strings.TrimPrefix(server.URL, "http") + "/socket?service_id=1&device_id=test",
		}})
	})
	mux.HandleFunc("/socket", func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("websocket upgrade: %v", err)
			return
		}
		select {
		case socket <- conn:
		case <-ctx.Done():
			conn.Close()
		}
	})
	mux.HandleFunc("/open-apis/im/v1/messages/om_question/reply", func(w http.ResponseWriter, r *http.Request) {
		var reply struct {
			Content string
			Type    string `json:"msg_type"`
		}
		var body struct {
			Text    string
			FileKey string `json:"file_key"`
		}
		if json.NewDecoder(r.Body).Decode(&reply) != nil || json.Unmarshal([]byte(reply.Content), &body) != nil {
			t.Error("invalid reply body")
		}
		if reply.Type == "file" {
			answers <- body.FileKey
		} else {
			answers <- body.Text
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":0,"data":{"message_id":"om_outbound"}}`)
	})

	db, err := sqlite.Open(filepath.Join(t.TempDir(), "host.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var runs atomic.Int32
	host, err := channels.New(ctx, db.DB(), func(_ context.Context, _, _, prompt, approval string, bind func(string) error) (automation.Outcome, error) {
		runs.Add(1)
		if prompt != "hello" || approval != "auto" {
			t.Errorf("unexpected task: %q, %q", prompt, approval)
		}
		return automation.Outcome{Text: "completed on host [点击下载](" + harness.AssetURI(ref) + ")", Status: "completed", SessionID: ref.SessionID, Attachments: []harness.AssetRef{ref}}, bind(ref.SessionID)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	host.ResolveAttachment = func(_ context.Context, session, _ string, asset harness.AssetRef) (string, error) {
		if session != ref.SessionID || asset != ref {
			t.Error("wrong file reference reached the resolver")
		}
		return file.Path, nil
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(executable)
	manifest := channels.Manifest{ID: "feishu", Command: exe, SHA256: hex.EncodeToString(sum[:]),
		Args: []string{"-test.run=^TestFeishuChildProcess$", "loopback-feishu", server.URL}}
	if _, err := host.Install(ctx, "personal", manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Configure(ctx, "personal", 1, t.TempDir(), nil, true); err != nil {
		t.Fatal(err)
	}
	login, err := host.LoginWithFields(ctx, "personal", "login.start", "", "", map[string]string{"app_id": "cli_demo", "app_secret": "loopback-secret"})
	if err != nil {
		t.Fatal(err)
	}
	code := login.(map[string]any)["pairing_code"].(string)
	var conn *websocket.Conn
	select {
	case conn = <-socket:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer conn.Close()

	// File the same IM message twice under separate event IDs, as Feishu does
	// on redelivery. Check the database at the instant we observe each ACK.
	deliver := func(id, eventID, message string, created int64) {
		t.Helper()
		var headers larkws.Headers
		headers.Add(larkws.HeaderType, string(larkws.MessageTypeEvent))
		headers.Add(larkws.HeaderMessageID, eventID)
		payload := strings.NewReplacer("evt_one", eventID, "om_original", id, "hello", message,
			"1800000000000", strconv.FormatInt(created, 10)).Replace(testEvent)
		frame := larkws.Frame{Method: int32(larkws.FrameTypeData), Headers: headers, Payload: []byte(payload)}
		raw, err := frame.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, raw); err != nil {
			t.Fatal(err)
		}
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			var ack larkws.Frame
			if err := ack.Unmarshal(data); err != nil {
				t.Fatal(err)
			}
			if ack.Method != int32(larkws.FrameTypeData) {
				continue
			}
			var result larkws.Response
			if json.Unmarshal(ack.Payload, &result) != nil || result.StatusCode != 200 {
				t.Fatalf("delivery %s received %s", eventID, ack.Payload)
			}
			break
		}
	}
	now := time.Now().UnixMilli()
	deliver("om_pair", "pair", "/pair "+code, now)
	status, err := host.Status(ctx, "personal")
	if err != nil || status.(map[string]any)["owner"] != "tenant1:ou_person" {
		t.Fatal("pair was acknowledged before binding", err)
	}
	for i := range 2 {
		deliver("om_question", fmt.Sprint("delivery", i), "hello", now+1)
		var count int
		if err := db.DB().QueryRowContext(ctx, `SELECT count(*) FROM harness_channel_messages WHERE instance='personal' AND id='tenant1:om_question'`).Scan(&count); err != nil || count != 1 {
			t.Fatal("ACK without durable, unique question", count, err)
		}
	}
	for _, want := range []string{"👌 收到", "completed on host 附件「" + ref.Name + "」", "file_loopback"} {
		select {
		case got := <-answers:
			if got != want {
				t.Fatalf("reply = %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if n := runs.Load(); n != 1 || uploads.Load() != 1 {
		t.Fatalf("executed %d times, uploaded %d times", n, uploads.Load())
	}
}
