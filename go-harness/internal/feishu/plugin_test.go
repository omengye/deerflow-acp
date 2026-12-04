package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

const testEvent = `{"schema":"2.0","header":{"event_type":"im.message.receive_v1","event_id":"evt_one","app_id":"cli_demo","tenant_key":"tenant1"},"event":{"sender":{"sender_id":{"open_id":"ou_person"},"sender_type":"user","tenant_key":"tenant1"},"message":{"message_id":"om_original","chat_id":"oc_dm","chat_type":"p2p","message_type":"text","create_time":"1800000000000","content":"{\"text\":\"hello\"}"}}}`

func TestPrivateTextAndAdmissionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, old, new      string
		accept, unsupported bool
	}{
		{"original", "", "", true, false}, {"alternate delivery", "evt_one", "evt_two", true, false},
		{"group", "p2p", "group", false, false}, {"bot", "\"user\"", "\"app\"", false, false},
		{"mismatched app", "cli_demo", "cli_other", false, false},
		{"missing sender", "ou_person", "", false, false},
		{"tenant mismatch", `"sender_type":"user","tenant_key":"tenant1"`, `"sender_type":"user","tenant_key":"tenant2"`, false, false},
		{"unsafe message id", "om_original", "om_x/other", false, false},
		{"attachment", `"message_type":"text"`, `"message_type":"image"`, true, true},
		{"quoted", `"message_type":"text"`, `"parent_id":"om_parent","message_type":"text"`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := testEvent
			if tc.old != "" {
				payload = strings.Replace(payload, tc.old, tc.new, 1)
			}
			var e larkim.P2MessageReceiveV1
			if err := json.Unmarshal([]byte(payload), &e); err != nil {
				t.Fatal(err)
			}
			msg, ok := normalize("cli_demo", &e)
			if ok != tc.accept || msg.Unsupported != tc.unsupported {
				t.Fatalf("accepted=%v unsupported=%v", ok, msg.Unsupported)
			}
			if !ok {
				return
			}
			if msg.ID != "tenant1:om_original" || msg.Sender != "tenant1:ou_person" || msg.CreatedMS != 1800000000000 {
				t.Fatalf("bad identity: %+v", msg)
			}
			if tc.unsupported && msg.Text != "" || !tc.unsupported && msg.Text != "hello" {
				t.Fatalf("bad text: %q", msg.Text)
			}
		})
	}
}

// Exercise the pinned SDK's actual protobuf WebSocket frames, including its
// error response when the host returns a batch but never commits its cursor.
func TestWebSocketAcknowledgesOnlyHostCommit(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	socket := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	mux.HandleFunc(larkws.GenEndpointUri, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(larkws.EndpointResp{Data: &larkws.Endpoint{Url: "ws" + strings.TrimPrefix(server.URL, "http") + "/events?service_id=1&device_id=x"}})
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		socket <- conn
	})
	p := NewPlugin()
	p.domain = server.URL
	p.use(credentials{"cli_demo", "test-secret"})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p.rx = p.startReceiver(ctx)
	defer p.Close()
	var conn *websocket.Conn
	select {
	case conn = <-socket:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer conn.Close()
	responses := make(chan int, 4)
	go func() {
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame larkws.Frame
			if frame.Unmarshal(raw) != nil || frame.Method != int32(larkws.FrameTypeData) {
				continue
			}
			var resp larkws.Response
			if json.Unmarshal(frame.Payload, &resp) == nil {
				responses <- resp.StatusCode
			}
		}
	}()
	send := func(delivery string) {
		t.Helper()
		var h larkws.Headers
		h.Add(larkws.HeaderType, string(larkws.MessageTypeEvent))
		h.Add(larkws.HeaderMessageID, delivery)
		frame := larkws.Frame{Method: int32(larkws.FrameTypeData), Headers: h, Payload: []byte(strings.Replace(testEvent, "evt_one", delivery, 1))}
		raw, err := frame.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if err = conn.WriteMessage(websocket.BinaryMessage, raw); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(want int) {
		t.Helper()
		select {
		case got := <-responses:
			if got != want {
				t.Fatalf("ACK=%d, want %d", got, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	send("first")
	first, err := p.rx.poll(ctx, "")
	if err != nil || len(first.Messages) != 1 {
		t.Fatalf("first batch: %+v, %v", first, err)
	}
	redrain, err := p.rx.poll(ctx, "stale epoch")
	if err != nil || !reflect.DeepEqual(redrain, first) {
		t.Fatalf("uncommitted batch changed")
	}
	expect(500)
	send("retry")
	second, err := p.rx.poll(ctx, first.Cursor)
	if err != nil || len(second.Messages) != 1 || second.Messages[0].ID != first.Messages[0].ID || second.Cursor == first.Cursor {
		t.Fatalf("redelivery: %+v, %v", second, err)
	}
	select {
	case got := <-responses:
		t.Fatalf("premature ACK %d", got)
	case <-time.After(30 * time.Millisecond):
	}
	done, stop := context.WithCancel(ctx)
	stop()
	_, _ = p.rx.poll(done, second.Cursor)
	expect(200)
}

func TestLoginReplyAndRateLimit(t *testing.T) {
	ids := make(chan string, 16)
	var sendCode atomic.Int32
	var attempts atomic.Int32
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		var c credentials
		_ = json.NewDecoder(r.Body).Decode(&c)
		w.Header().Set("Content-Type", "application/json")
		if c.Secret != "local-secret" {
			_, _ = io.WriteString(w, `{"code":10015}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"tenant_access_token":"test-token","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/om_original/reply", func(w http.ResponseWriter, r *http.Request) {
		var fields map[string]string
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
			t.Error(err)
		}
		if r.Header.Get("Authorization") != "Bearer test-token" || fields["content"] != `{"text":"world"}` || fields["msg_type"] != "text" || fields["uuid"] == "" {
			t.Errorf("invalid reply: %+v", fields)
		}
		ids <- fields["uuid"]
		w.Header().Set("Content-Type", "application/json")
		if attempts.Add(1) == 1 {
			w.Header().Set("x-ogw-ratelimit-reset", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": sendCode.Load(), "data": map[string]string{"message_id": "om_answer"}})
	})
	p := NewPlugin()
	p.domain = server.URL
	defer p.Close()
	ctx := t.Context()
	_, err := p.Handle(ctx, "login.start", json.RawMessage(`{"fields":{"app_id":"cli_demo","app_secret":"bad"}}`))
	if !errors.Is(err, channelproto.ErrInvalidCredentials) {
		t.Fatalf("invalid credentials: %v", err)
	}
	res, err := p.Handle(ctx, "login.start", json.RawMessage(`{"fields":{"app_id":"cli_demo","app_secret":"local-secret"}}`))
	if err != nil {
		t.Fatal(err)
	}
	login := res.(channelproto.Login)
	if login.State != "confirmed" || login.Auth.Owner != "" {
		t.Fatalf("unexpected login state")
	}
	login.Auth.Owner = "tenant1:ou_person"
	auth := *login.Auth
	var event larkim.P2MessageReceiveV1
	if err = json.Unmarshal([]byte(testEvent), &event); err != nil {
		t.Fatal(err)
	}
	msg, _ := normalize(auth.Account, &event)
	in := channelproto.Send{Auth: auth, Message: msg, Key: "durable-outbox-key", Text: "world"}
	raw, _ := json.Marshal(in)
	if _, err = p.Handle(ctx, "send", raw); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d", attempts.Load())
	}
	if first, second := <-ids, <-ids; first != second || len(first) > 50 {
		t.Fatalf("unstable uuid: %q, %q", first, second)
	}
	for _, tc := range []struct {
		code int
		want error
	}{{230013, channelproto.ErrPermissionDenied}, {230011, channelproto.ErrReplyUnavailable}, {230028, channelproto.ErrSendRejected}, {230049, errUnavailable}} {
		sendCode.Store(int32(tc.code))
		before := attempts.Load()
		if _, err = p.Handle(ctx, "send", raw); !errors.Is(err, tc.want) || attempts.Load() != before+1 {
			t.Fatalf("code %d: err=%v attempts=%d", tc.code, err, attempts.Load()-before)
		}
	}
	in.Message.Sender = "tenant2:ou_person"
	raw, _ = json.Marshal(in)
	before := attempts.Load()
	if _, err = p.Handle(ctx, "send", raw); !errors.Is(err, channelproto.ErrReplyUnavailable) || attempts.Load() != before {
		t.Fatal("cross-tenant reply accepted")
	}
}

func TestExpiredTokenRefreshAndAmbiguousReply(t *testing.T) {
	var tokens, replies atomic.Int32
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		token := "first"
		if tokens.Add(1) > 1 {
			token = "fresh"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": token, "expire": 7200})
	})
	var sameUUID string
	ids := make(chan string, 4)
	mux.HandleFunc("/open-apis/im/v1/messages/om_original/reply", func(w http.ResponseWriter, r *http.Request) {
		var fields map[string]string
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
			t.Error(err)
		}
		ids <- fields["uuid"]
		w.Header().Set("Content-Type", "application/json")
		switch replies.Add(1) {
		case 1:
			if r.Header.Get("Authorization") != "Bearer first" {
				t.Error("first bearer missing")
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":99991663}`)
		case 2:
			if r.Header.Get("Authorization") != "Bearer fresh" {
				t.Error("SDK retried the expired token")
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"message_id":"om_answer"}}`)
		case 3:
			_, _ = io.WriteString(w, `{"code":0,"data":{}}`)
		case 4:
			w.WriteHeader(http.StatusForbidden)
		default:
			t.Error("unexpected reply attempt")
		}
	})
	p := NewPlugin()
	p.domain = server.URL
	c := credentials{"cli_demo", "demo"}
	p.use(c)
	defer p.Close()
	var e larkim.P2MessageReceiveV1
	if err := json.Unmarshal([]byte(testEvent), &e); err != nil {
		t.Fatal(err)
	}
	msg, _ := normalize(c.AppID, &e)
	in := channelproto.Send{Auth: channelproto.Auth{Owner: msg.Sender}, Message: msg, Text: "run result", Key: "result-key"}
	if err := p.reply(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	sameUUID = <-ids
	if second := <-ids; second == "" || sameUUID != second || tokens.Load() != 2 {
		t.Fatalf("token refresh replay: %q, %q; tokens %d", sameUUID, second, tokens.Load())
	}
	if err := p.reply(t.Context(), in); !errors.Is(err, errUnavailable) || replies.Load() != 3 {
		t.Fatalf("malformed success: err %v; replies %d", err, replies.Load())
	}
	if err := p.reply(t.Context(), in); !errors.Is(err, channelproto.ErrPermissionDenied) || replies.Load() != 4 {
		t.Fatalf("empty forbidden: err %v; replies %d", err, replies.Load())
	}
}

func TestExceedConnLimitIsRetryableAndWhitespaceReplyIsSendRejected(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	mux.HandleFunc(larkws.GenEndpointUri, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(larkws.EndpointResp{Data: &larkws.Endpoint{Url: "ws" + strings.TrimPrefix(server.URL, "http") + "/events?service_id=1&device_id=x"}})
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Handshake-Status", "514")
		w.Header().Set("Handshake-Autherrcode", "1000040350")
		w.WriteHeader(http.StatusForbidden)
	})

	p := NewPlugin()
	p.domain = server.URL
	c := credentials{"cli_demo", "test-secret"}
	p.use(c)
	defer p.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p.rx = p.startReceiver(ctx)
	_, err := p.rx.poll(ctx, "")
	if errors.Is(err, channelproto.ErrInvalidCredentials) || !errors.Is(err, errUnavailable) {
		t.Fatalf("ExceedConnLimit must be retryable without wiping credentials, got %v", err)
	}

	var e larkim.P2MessageReceiveV1
	if err := json.Unmarshal([]byte(testEvent), &e); err != nil {
		t.Fatal(err)
	}
	msg, _ := normalize(c.AppID, &e)
	in := channelproto.Send{Auth: channelproto.Auth{Owner: msg.Sender}, Message: msg, Text: " \n\t ", Key: "ws-key"}
	if err := p.reply(ctx, in); !errors.Is(err, channelproto.ErrSendRejected) {
		t.Fatalf("expected ErrSendRejected for whitespace-only reply, got %v", err)
	}
}
