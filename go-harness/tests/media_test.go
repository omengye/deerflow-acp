package tests

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestACPExecutableImageArtifactAndRestart(t *testing.T) {
	bin := acpExecutable(t)
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	encodedImage := base64.StdEncoding.EncodeToString(imageData.Bytes())
	var calls, reviews atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// Plain ACP has no authenticated desktop output grant. Its independent
		// review must not receive the image or advance the task conversation.
		var req mcpModelRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Error(err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if req.answerReview(w) {
			reviews.Add(1)
			if bytes.Contains(body, []byte(encodedImage)) || !bytes.Contains(body, []byte("present_files")) {
				t.Error("unexpected evidence for file presentation")
			}
			return
		}
		if !bytes.Contains(body, []byte("data:image/png;base64,"+encodedImage)) {
			t.Error("ACP image did not reach actual model adapter")
		}
		if bytes.Contains(body, []byte("deerflow-asset://")) && calls.Load() == 0 {
			t.Error("internal input reference reached provider")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			chunk := map[string]any{"id": "fixture", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "publish-output", "type": "function", "function": map[string]any{"name": "present_files", "arguments": `{"paths":["report.txt"]}`}}}}, "finish_reason": "tool_calls"}}}
			encoded, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", encoded)
		} else {
			fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Report ready\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer provider.Close()
	workspace, dataDir := t.TempDir(), t.TempDir()
	output := filepath.Join(workspace, ".deerflow", "outputs", "report.txt")
	if err := os.MkdirAll(filepath.Dir(output), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output, []byte("report snapshot"), 0600); err != nil {
		t.Fatal(err)
	}
	start := func() *wireProcess {
		p := launch(t, bin, dataDir, provider.URL+"/v1", "--vision-model", "fixture-model", "--disable-subagents")
		result := p.request(t, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
		var initialized struct {
			Capabilities struct {
				Prompt struct {
					Image bool `json:"image"`
				} `json:"promptCapabilities"`
			} `json:"agentCapabilities"`
		}
		if err := json.Unmarshal(result, &initialized); err != nil || !initialized.Capabilities.Prompt.Image {
			t.Fatalf("image capability missing: %s err=%v", result, err)
		}
		return p
	}
	p := start()
	created := p.request(t, "session/new", map[string]any{"cwd": workspace, "mcpServers": []any{}})
	var session struct {
		ID string `json:"sessionId"`
	}
	if err := json.Unmarshal(created, &session); err != nil || session.ID == "" {
		t.Fatalf("session=%s err=%v", created, err)
	}
	p.request(t, "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []any{map[string]any{"type": "image", "data": encodedImage, "mimeType": "image/png"}, map[string]any{"type": "text", "text": "Inspect image and present report.txt"}}})
	list := p.request(t, "_deerflow/artifacts/list", map[string]any{"sessionId": session.ID})
	if !bytes.Contains(list, []byte(`"type":"resource_link"`)) || !bytes.Contains(list, []byte(`"outputUri":"file:`)) || !bytes.Contains(list, []byte("/.deerflow/outputs/report.txt")) || bytes.Contains(list, []byte(`"asset"`)) {
		t.Fatalf("artifact projection=%s", list)
	}
	p.stop(t)
	if err := os.WriteFile(output, []byte("changed source"), 0600); err != nil {
		t.Fatal(err)
	}
	p = start()
	p.request(t, "session/load", map[string]any{"sessionId": session.ID, "cwd": workspace, "mcpServers": []any{}})
	var imageReplayed, artifactReplayed bool
	for _, event := range p.updates {
		value := string(event)
		imageReplayed = imageReplayed || strings.Contains(value, encodedImage)
		artifactReplayed = artifactReplayed || (strings.Contains(value, `"resource_link"`) && strings.Contains(value, `"outputUri":"file:`) && strings.Contains(value, "/.deerflow/outputs/report.txt"))
		if strings.Contains(value, "deerflow-asset://") || strings.Contains(value, `"asset"`) {
			t.Fatal("internal asset reference leaked into ACP replay")
		}
	}
	if !imageReplayed || !artifactReplayed {
		t.Fatalf("image replay=%v artifact replay=%v", imageReplayed, artifactReplayed)
	}
	if replay := p.request(t, "_deerflow/artifacts/list", map[string]any{"sessionId": session.ID}); !bytes.Equal(replay, list) {
		t.Fatalf("artifact URI changed after restart: before=%s after=%s", list, replay)
	}
	if calls.Load() != 2 || reviews.Load() != 1 {
		t.Fatalf("unexpected task or review replay: task calls=%d reviews=%d", calls.Load(), reviews.Load())
	}
	p.stop(t)
}
