package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
)

func TestExistingRustBridgeV2ActiveResume(t *testing.T) {
	bridge := os.Getenv("DEERFLOW_TEST_BRIDGE")
	if bridge == "" || testing.Short() {
		t.Skip("set DEERFLOW_TEST_BRIDGE to a native Bridge executable")
	}
	started, release := make(chan struct{}, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"sync\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"after-resume\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"sync\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	dataDir, runtimeDir, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	daemon := launchDaemon(t, dataDir, runtimeDir, provider.URL+"/v1")
	daemon.endpoint(t, runtimeDir)
	client := launchBridgeV2(t, bridge, dataDir, runtimeDir)
	client.request(t, "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "active-resume-test", "version": "1"}, "capabilities": map[string]any{}})
	var session struct {
		ID string `json:"sessionId"`
	}
	raw := client.request(t, "session/new", map[string]any{"cwd": cwd})
	if err := json.Unmarshal(raw, &session); err != nil || session.ID == "" {
		t.Fatalf("invalid new session: %s", raw)
	}
	userID := promptMessageID(t, client.request(t, "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []any{map[string]string{"type": "text", "text": "sync session"}}}))
	select {
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatal("prompt never reached the model")
	}
	client.waitState(t, session.ID, "running")
	// The model is deliberately blocked until both synchronizations return.
	for _, replay := range []bool{false, true} {
		params := map[string]any{"sessionId": session.ID, "cwd": cwd}
		if replay {
			params["replayFrom"] = map[string]string{"type": "start"}
		}
		first := len(client.seen)
		setup := client.request(t, "session/resume", params)
		requireBridgeConfig(t, setup, "approval", "auto")
		var markers int
		var userText string
		var synchronized bool
		for _, raw := range client.seen[first:] {
			var frame struct {
				Update struct {
					Kind      string          `json:"sessionUpdate"`
					State     string          `json:"state"`
					MessageID string          `json:"messageId"`
					Content   json.RawMessage `json:"content"`
				} `json:"update"`
			}
			if err := json.Unmarshal(raw, &frame); err != nil {
				t.Fatal(err)
			}
			switch frame.Update.Kind {
			case "user_message", "user_message_chunk":
				if !replay || markers != 0 || frame.Update.MessageID != userID {
					t.Fatalf("unexpected replayed user message: %s", raw)
				}
				var blocks []struct {
					Text string `json:"text"`
				}
				if frame.Update.Kind == "user_message_chunk" {
					var block struct {
						Text string `json:"text"`
					}
					if err := json.Unmarshal(frame.Update.Content, &block); err != nil {
						t.Fatal(err)
					}
					userText += block.Text
				} else if frame.Update.Content != nil {
					if err := json.Unmarshal(frame.Update.Content, &blocks); err != nil {
						t.Fatal(err)
					}
					userText = ""
					for _, block := range blocks {
						userText += block.Text
					}
				}
			case "replay_complete":
				markers++
			case "state_update":
				if replay && markers == 0 {
					t.Fatal("current state preceded replay_complete")
				}
				synchronized = frame.Update.State == "running"
			}
		}
		if !synchronized || (replay && (markers != 1 || userText != "sync session")) || (!replay && markers != 0) {
			t.Fatalf("incomplete active resume, replay=%v markers=%d user content=%q running=%v", replay, markers, userText, synchronized)
		}
	}
	start := len(client.seen)
	client.updates = nil
	unblock()
	if idle := client.waitState(t, session.ID, "idle"); idle["stopReason"] != "end_turn" {
		t.Fatalf("work did not continue after resume: %v", idle)
	}
	var joined string
	for _, raw := range client.seen[start:] {
		var frame struct {
			Update struct {
				Kind    string `json:"sessionUpdate"`
				Content struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		}
		if json.Unmarshal(raw, &frame) == nil && frame.Update.Kind == "agent_message_chunk" {
			joined += frame.Update.Content.Text
		}
	}
	if joined != "after-resume" {
		t.Fatalf("lost or duplicated live output after replay: %q", joined)
	}
}
