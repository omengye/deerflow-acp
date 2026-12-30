package main

import (
	"bufio"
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
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type bridgeV2Frame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type bridgeV2Client struct {
	cmd         *exec.Cmd
	input       io.WriteCloser
	frames      chan bridgeV2Frame
	done        chan error
	stderr      bytes.Buffer
	nextID      int
	updates     []json.RawMessage
	seen        []json.RawMessage
	approve     bool
	permissions int
}

func launchBridgeV2(t *testing.T, bridge, dataDir, runtimeDir string) *bridgeV2Client {
	t.Helper()
	// Keep the release binary's portable profile separate from this fixture's database.
	bridge = copyPortableBinary(t, bridge, t.TempDir(), filepath.Base(bridge))
	return launchStdioClient(t, exec.Command(bridge, "--protocol", "v2", "--no-auto-start", "--data-dir", dataDir, "--runtime-dir", runtimeDir))
}

func launchStdioClient(t *testing.T, cmd *exec.Cmd) *bridgeV2Client {
	t.Helper()
	cmd.WaitDelay = 5 * time.Second
	client := &bridgeV2Client{cmd: cmd, frames: make(chan bridgeV2Frame, 128), done: make(chan error, 1)}
	var err error
	client.input, err = client.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := client.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	client.cmd.Stderr = &client.stderr
	if err := client.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		scanner := bufio.NewScanner(output)
		scanner.Buffer(make([]byte, 4096), 64<<20)
		for scanner.Scan() {
			var frame bridgeV2Frame
			if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
				client.frames <- bridgeV2Frame{Error: json.RawMessage(`{"message":"invalid JSON from Bridge"}`)}
				break
			}
			client.frames <- frame
		}
		close(client.frames)
	}()
	go func() {
		client.done <- client.cmd.Wait()
		close(client.done)
	}()
	t.Cleanup(func() {
		_ = client.input.Close()
		select {
		case <-client.done:
		case <-time.After(5 * time.Second):
			_ = client.cmd.Process.Kill()
			<-client.done
		}
	})
	return client
}

func (c *bridgeV2Client) send(t *testing.T, value any) {
	t.Helper()
	if err := json.NewEncoder(c.input).Encode(value); err != nil {
		t.Fatalf("Bridge send: %v; %s", err, c.stderr.String())
	}
}

func (c *bridgeV2Client) next(t *testing.T) bridgeV2Frame {
	t.Helper()
	select {
	case frame, ok := <-c.frames:
		if !ok {
			t.Fatalf("Bridge closed stdout: %s", c.stderr.String())
		}
		if frame.Method == "session/update" {
			c.updates = append(c.updates, frame.Params)
			c.seen = append(c.seen, frame.Params)
		}
		if frame.Method == "session/request_permission" {
			c.permissions++
			if !c.approve {
				t.Fatalf("unexpected permission request: %s", frame.Params)
			}
			var request struct {
				Options []struct {
					OptionID string `json:"optionId"`
					Kind     string `json:"kind"`
				} `json:"options"`
			}
			if err := json.Unmarshal(frame.Params, &request); err != nil {
				t.Fatal(err)
			}
			for _, option := range request.Options {
				if option.Kind == "allow_once" {
					c.send(t, map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": option.OptionID}}})
					return frame
				}
			}
			t.Fatalf("permission request has no allow_once option: %s", frame.Params)
		}
		return frame
	case <-time.After(20 * time.Second):
		t.Fatalf("Bridge response timeout: %s", c.stderr.String())
		return bridgeV2Frame{}
	}
}

func (c *bridgeV2Client) sendRequest(t *testing.T, method string, params any) int {
	t.Helper()
	c.nextID++
	c.send(t, map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": method, "params": params})
	return c.nextID
}

func (c *bridgeV2Client) response(t *testing.T, id int) bridgeV2Frame {
	t.Helper()
	for {
		frame := c.next(t)
		if frame.Method != "" {
			continue
		}
		if string(frame.ID) != fmt.Sprint(id) {
			t.Fatalf("unexpected response while waiting for ID %d: %+v", id, frame)
		}
		return frame
	}
}

func (c *bridgeV2Client) request(t *testing.T, method string, params any) json.RawMessage {
	t.Helper()
	frame := c.response(t, c.sendRequest(t, method, params))
	if len(frame.Error) != 0 {
		t.Fatalf("Bridge %s: %s; %s", method, frame.Error, c.stderr.String())
	}
	return frame.Result
}

func promptMessageID(t *testing.T, result json.RawMessage) string {
	t.Helper()
	var response struct {
		MessageID string `json:"messageId"`
	}
	if err := json.Unmarshal(result, &response); err != nil || response.MessageID == "" {
		t.Fatalf("prompt response has no messageId: %s (%v)", result, err)
	}
	return response.MessageID
}

func requireBridgeConfig(t *testing.T, result json.RawMessage, configID, want string) {
	t.Helper()
	var response struct {
		Options []struct {
			ConfigID string `json:"configId"`
			Value    any    `json:"currentValue"`
		} `json:"configOptions"`
	}
	if err := json.Unmarshal(result, &response); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, option := range response.Options {
		if option.ConfigID == "" {
			t.Fatalf("configuration option missing v2 configId: %s", result)
		}
		if option.ConfigID == configID {
			found = true
			if option.Value != want {
				t.Fatalf("config %q: got %v, want %q", configID, option.Value, want)
			}
		}
	}
	if !found {
		t.Fatalf("missing config %q: %s", configID, result)
	}
}

func requireBridgeError(t *testing.T, frame bridgeV2Frame, code int, sessionID string) {
	t.Helper()
	var response struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(frame.Error, &response); err != nil || response.Code != code {
		t.Fatalf("want error %d, got result %s, error %s", code, frame.Result, frame.Error)
	}
	if sessionID != "" {
		var data struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(response.Data, &data); err != nil || data.SessionID != sessionID {
			t.Fatalf("want error.data.sessionId %q, got %s", sessionID, frame.Error)
		}
	}
}

func requireUserMessage(t *testing.T, updates []json.RawMessage, sessionID, messageID string) {
	t.Helper()
	for _, raw := range updates {
		var event struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind      string `json:"sessionUpdate"`
				MessageID string `json:"messageId"`
			} `json:"update"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		if event.SessionID == sessionID && event.Update.MessageID == messageID &&
			(event.Update.Kind == "user_message" || event.Update.Kind == "user_message_chunk") {
			return
		}
	}
	t.Fatalf("missing user message %q in session %q", messageID, sessionID)
}

// Pass only updates received before the resume response. Waiting afterwards
// would allow a Bridge to return success before it synchronized the session.
func requireResumeSync(t *testing.T, updates []json.RawMessage, sessionID string, replay bool) {
	t.Helper()
	var marker, info, snapshot bool
	for _, raw := range updates {
		var event struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind  string          `json:"sessionUpdate"`
				State string          `json:"state"`
				Title json.RawMessage `json:"title"`
			} `json:"update"`
		}
		if err := json.Unmarshal(raw, &event); err != nil || event.SessionID != sessionID {
			t.Fatalf("unexpected resume update for %q: %s", sessionID, raw)
		}
		switch event.Update.Kind {
		case "replay_complete":
			if !replay || marker || snapshot {
				t.Fatalf("unexpected replay_complete: %s", raw)
			}
			marker = true
		case "session_info_update":
			if replay && !marker {
				t.Fatalf("metadata sent as historical replay: %s", raw)
			}
			if event.Update.Title != nil {
				t.Fatalf("resuming an untitled session would replace the client's title: %s", raw)
			}
			info = true
		case "state_update":
			if replay && !marker || event.Update.State != "idle" {
				t.Fatalf("unexpected state during idle session resume: %s", raw)
			}
			snapshot = true
		case "user_message", "user_message_chunk", "agent_message", "agent_message_chunk", "agent_thought", "agent_thought_chunk", "tool_call_update":
			if !replay || marker {
				t.Fatalf("unexpected historical update: %s", raw)
			}
		}
	}
	if replay != marker || !info || !snapshot {
		t.Fatalf("resume response preceded synchronization: replay=%t marker=%t info=%t snapshot=%t", replay, marker, info, snapshot)
	}
}

func (c *bridgeV2Client) waitState(t *testing.T, sessionID, state string) map[string]any {
	t.Helper()
	for {
		for len(c.updates) > 0 {
			raw := c.updates[0]
			c.updates = c.updates[1:]
			var event struct {
				SessionID string         `json:"sessionId"`
				Update    map[string]any `json:"update"`
			}
			if err := json.Unmarshal(raw, &event); err != nil {
				t.Fatal(err)
			}
			if event.SessionID == sessionID && event.Update["sessionUpdate"] == "state_update" && event.Update["state"] == state {
				return event.Update
			}
		}
		frame := c.next(t)
		if len(frame.Error) != 0 {
			t.Fatalf("Bridge frame error: %s", frame.Error)
		}
	}
}

func (c *bridgeV2Client) close(t *testing.T) {
	t.Helper()
	_ = c.input.Close()
	c.waitForExit(t)
}

func (c *bridgeV2Client) waitForExit(t *testing.T) {
	t.Helper()
	select {
	case err := <-c.done:
		if err != nil {
			t.Fatalf("Bridge exit: %v; %s", err, c.stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Bridge did not exit after EOF")
	}
}

func (c *bridgeV2Client) assertUpdateSession(t *testing.T, start int, sessionID string) {
	t.Helper()
	if len(c.seen) == start {
		t.Fatal("prompt emitted no session updates")
	}
	for _, raw := range c.seen[start:] {
		var event struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(raw, &event); err != nil || event.SessionID != sessionID {
			t.Fatalf("cross-session update while prompting %s: %s %v", sessionID, raw, err)
		}
	}
}

// This is an optional cross-language test. Set DEERFLOW_TEST_BRIDGE to a built
// native Rust binary; the test still launches the real Go daemon and Eino model
// adapter, using only a local model fixture.
func TestExistingRustBridgeV2RuntimeStatus(t *testing.T) {
	bridge := os.Getenv("DEERFLOW_TEST_BRIDGE")
	if bridge == "" {
		t.Skip("set DEERFLOW_TEST_BRIDGE to the Rust bridge binary")
	}
	dataDir, runtimeDir := t.TempDir(), t.TempDir()
	daemon := launchDaemon(t, dataDir, runtimeDir, "http://127.0.0.1:1/v1")
	daemon.endpoint(t, runtimeDir)
	client := launchBridgeV2(t, bridge, dataDir, runtimeDir)
	caps := client.request(t, "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "status-test", "version": "1"},
		"capabilities": map[string]any{"_meta": map[string]any{"io.github.omengye.deerflow/extensions": map[string]int{"runtimeStatus": 1}}}})
	if !bytes.Contains(caps, []byte(`"statusNotification":"_deerflow/runtime/status_changed"`)) {
		t.Fatalf("missing end-to-end capability: %s", caps)
	}
	raw := client.request(t, "session/new", map[string]any{"cwd": t.TempDir(), "mcpServers": []any{}})
	var session struct{ SessionID string }
	if err := json.Unmarshal(raw, &session); err != nil || session.SessionID == "" {
		t.Fatalf("session/new: %s %v", raw, err)
	}
	id := client.sendRequest(t, "_deerflow/session/budget/set", map[string]any{
		"sessionId": session.SessionID, "operationId": "bridge-budget", "expectedVersion": 1,
		"limits": map[string]int{"maxModelCalls": 2, "maxToolCalls": 3, "maxTokens": 0},
	})
	var saved, notified bool
	for !saved || !notified {
		frame := client.next(t)
		if string(frame.ID) == fmt.Sprint(id) {
			if len(frame.Error) != 0 || !bytes.Contains(frame.Result, []byte(`"version":2`)) {
				t.Fatalf("budget response: %+v", frame)
			}
			saved = true
		}
		if frame.Method == "_deerflow/runtime/status_changed" {
			var change struct {
				SessionID               string
				Revision                int
				Budget, Tree, Execution bool
				Overview                *bool
			}
			if err := json.Unmarshal(frame.Params, &change); err != nil || change.SessionID != session.SessionID || change.Revision < 1 {
				t.Fatalf("invalid notification: %s %v", frame.Params, err)
			}
			if change.Overview == nil || *change.Overview {
				t.Fatalf("initial/budget notice must explicitly exclude overview: %s", frame.Params)
			}
			notified = change.Budget && !change.Tree && !change.Execution
		}
	}
}

func TestExistingRustBridgeV2Lifecycle(t *testing.T) {
	bridge := os.Getenv("DEERFLOW_TEST_BRIDGE")
	if bridge == "" || testing.Short() {
		t.Skip("set DEERFLOW_TEST_BRIDGE to a native Bridge executable")
	}
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	encodedImage := base64.StdEncoding.EncodeToString(pngData.Bytes())
	var imageReachedModel atomic.Bool
	var answerReachedModel atomic.Bool
	var modelCalls atomic.Int64
	modelStarted := make(chan struct{}, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelCalls.Add(1)
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if bytes.Contains(body, []byte("data:image/png;base64,"+encodedImage)) {
			imageReachedModel.Store(true)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if bytes.Contains(body, []byte("bridge-question-turn")) {
			if !bytes.Contains(body, []byte(`"role":"tool"`)) {
				fmt.Fprintln(w, `data: {"id":"fixture","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"question-v2","type":"function","function":{"name":"ask_user_question","arguments":"{\"questions\":[{\"question\":\"Which environment?\",\"options\":[]}]}"}}]},"finish_reason":null}]}`)
				fmt.Fprint(w, "\n")
				fmt.Fprintln(w, `data: {"id":"fixture","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
				fmt.Fprint(w, "\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			answerReachedModel.Store(bytes.Contains(body, []byte("bridge-answer-staging")))
		}
		if bytes.Contains(body, []byte("wait-for-cancel")) {
			fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Working.\"},\"finish_reason\":null}]}\n\n")
			w.(http.Flusher).Flush()
			modelStarted <- struct{}{}
			<-r.Context().Done()
			return
		}
		if bytes.Contains(body, []byte("write-permission")) && !bytes.Contains(body, []byte(`"role":"tool"`)) {
			fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Preparing.\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"write-v2\",\"type\":\"function\",\"function\":{\"name\":\"write_file\",\"arguments\":\"{\\\"path\\\":\\\"v2-result.txt\\\",\\\"content\\\":\\\"approved\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Done.\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	dataDir, runtimeDir, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	daemon := launchDaemon(t, dataDir, runtimeDir, provider.URL+"/v1", "--vision-model", "fixture-model")
	ep := daemon.endpoint(t, runtimeDir)
	client := launchBridgeV2(t, bridge, dataDir, runtimeDir)
	requireBridgeError(t, client.response(t, client.sendRequest(t, "session/list", map[string]any{})), -32600, "")
	unsupported := client.response(t, client.sendRequest(t, "initialize", map[string]any{"protocolVersion": 1}))
	requireBridgeError(t, unsupported, -32022, "")
	var versionError struct {
		Data struct {
			Requested int   `json:"requested"`
			Supported []int `json:"supported"`
		} `json:"data"`
	}
	if err := json.Unmarshal(unsupported.Error, &versionError); err != nil || versionError.Data.Requested != 1 ||
		len(versionError.Data.Supported) != 1 || versionError.Data.Supported[0] != 2 {
		t.Fatalf("unexpected version negotiation error data: %s", unsupported.Error)
	}
	initialized := client.request(t, "initialize", map[string]any{"protocolVersion": 3, "capabilities": map[string]any{}, "info": map[string]string{"name": "go-v2-test", "version": "1"}})
	if !bytes.Contains(initialized, []byte(`"protocolVersion":2`)) {
		t.Fatalf("initialize: %s", initialized)
	}
	var capabilities struct {
		Capabilities struct {
			Session struct {
				Prompt map[string]json.RawMessage `json:"prompt"`
			} `json:"session"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(initialized, &capabilities); err != nil {
		t.Fatal(err)
	}
	if _, ok := capabilities.Capabilities.Session.Prompt["image"]; !ok {
		t.Fatalf("v2 image capability missing: %s", initialized)
	}
	v2Initialize := map[string]any{
		"protocolVersion": 2,
		"info":            map[string]string{"name": "go-v2-test", "version": "1"},
		"capabilities": map[string]any{"_meta": map[string]any{"io.github.omengye.deerflow/extensions": map[string]any{
			"userInput": map[string]any{"version": 1, "requestMethod": "_deerflow/ask_user_question"},
		}}},
	}
	public := client.request(t, "initialize", v2Initialize)
	if !bytes.Contains(public, []byte(`"io.github.omengye.deerflow/extensions"`)) ||
		!bytes.Contains(public, []byte(`"listMethod":"_deerflow/artifacts/list"`)) ||
		!bytes.Contains(public, []byte(`"command":"/goal"`)) || bytes.Contains(public, []byte("v2Submission")) {
		t.Fatalf("incorrect public DeerFlow v2 capabilities: %s", public)
	}
	create := func() string {
		t.Helper()
		raw := client.request(t, "session/new", map[string]any{"cwd": workspace, "additionalDirectories": []any{}, "mcpServers": []any{}})
		var value struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(raw, &value); err != nil || value.SessionID == "" {
			t.Fatalf("session/new: %s %v", raw, err)
		}
		return value.SessionID
	}
	first, second := create(), create()
	if artifacts := client.request(t, "_deerflow/artifacts/list", map[string]any{"sessionId": first}); !bytes.Contains(artifacts, []byte(`"artifacts":[]`)) {
		t.Fatalf("artifact list: %s", artifacts)
	}
	for _, method := range []string{"_deerflow/lookup_prompt", "_deerflow/sync_session", "_deerflow/prompt_inserted"} {
		requireBridgeError(t, client.response(t, client.sendRequest(t, method, map[string]any{"sessionId": first})), -32601, "")
	}
	listed := client.request(t, "session/list", map[string]any{"cwd": workspace})
	if !bytes.Contains(listed, []byte(first)) || !bytes.Contains(listed, []byte(second)) {
		t.Fatalf("session/list: %s", listed)
	}
	requireBridgeError(t, client.response(t, client.sendRequest(t, "initialize", v2Initialize)), -32600, "")
	unknown := "missing-session"
	for _, method := range []string{"session/prompt", "session/resume"} {
		params := map[string]any{"sessionId": unknown}
		switch method {
		case "session/prompt":
			params["prompt"] = []any{map[string]string{"type": "text", "text": "unknown"}}
		case "session/resume":
			params["cwd"] = workspace
		}
		requireBridgeError(t, client.response(t, client.sendRequest(t, method, params)), -32002, unknown)
	}
	client.request(t, "session/close", map[string]any{"sessionId": unknown})
	firstPrompt := map[string]any{"sessionId": first, "idempotencyKey": "same-submission", "prompt": []any{map[string]string{"type": "text", "text": "hello"}}}
	for _, invalidKey := range []any{"", 12, strings.Repeat("x", 256)} {
		badPrompt := map[string]any{"sessionId": first, "idempotencyKey": invalidKey, "prompt": firstPrompt["prompt"]}
		requireBridgeError(t, client.response(t, client.sendRequest(t, "session/prompt", badPrompt)), -32602, "")
	}
	firstStart := len(client.seen)
	firstMessage := promptMessageID(t, client.request(t, "session/prompt", firstPrompt))
	client.waitState(t, first, "running")
	if idle := client.waitState(t, first, "idle"); idle["stopReason"] != "end_turn" {
		t.Fatalf("first prompt idle: %+v", idle)
	}
	client.assertUpdateSession(t, firstStart, first)
	requireUserMessage(t, client.seen[firstStart:], first, firstMessage)
	var liveText bool
	for _, raw := range client.seen[firstStart:] {
		if bytes.Contains(raw, []byte("Done.")) {
			liveText = true
		}
	}
	if !liveText {
		t.Fatal("v2 facade lost live assistant text")
	}
	if retry := promptMessageID(t, client.request(t, "session/prompt", firstPrompt)); retry != firstMessage {
		t.Fatalf("retry returned %q, original message %q", retry, firstMessage)
	}
	imageID := promptMessageID(t, client.request(t, "session/prompt", map[string]any{"sessionId": first, "prompt": []any{map[string]string{"type": "text", "text": "inspect image"}, map[string]string{"type": "image", "data": encodedImage, "mimeType": "image/png"}}}))
	if imageID == firstMessage {
		t.Fatalf("distinct prompts shared message ID %q", firstMessage)
	}
	client.waitState(t, first, "running")
	if idle := client.waitState(t, first, "idle"); idle["stopReason"] != "end_turn" {
		t.Fatalf("image prompt idle: %+v", idle)
	}
	if !imageReachedModel.Load() {
		t.Fatal("v2 image was not delivered to the Eino model adapter")
	}
	if calls := modelCalls.Load(); calls != 2 {
		t.Fatalf("two inserted prompts and a retry produced %d model calls", calls)
	}
	// A normal workspace write is automatic in Auto. Exercise the
	// reverse permission exchange explicitly on the session under test.
	selected := client.request(t, "session/set_config_option", map[string]any{"sessionId": first, "configId": "approval", "type": "id", "value": "ask"})
	requireBridgeConfig(t, selected, "approval", "ask")
	client.approve = true
	permissionStart := len(client.seen)
	client.request(t, "session/prompt", map[string]any{"sessionId": first, "prompt": []any{map[string]string{"type": "text", "text": "write-permission"}}})
	client.waitState(t, first, "running")
	if idle := client.waitState(t, first, "idle"); idle["stopReason"] != "end_turn" {
		var updates []string
		for _, raw := range client.seen[permissionStart:] {
			updates = append(updates, string(raw))
		}
		t.Fatalf("permission prompt idle: %+v updates=%s", idle, strings.Join(updates, "\n"))
	}
	client.assertUpdateSession(t, permissionStart, first)
	var beforeToolID, afterToolID string
	for _, raw := range client.seen[permissionStart:] {
		var event struct {
			Update struct {
				MessageID string          `json:"messageId"`
				Content   json.RawMessage `json:"content"`
			} `json:"update"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		var content struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(event.Update.Content, &content) != nil {
			continue
		}
		switch content.Text {
		case "Preparing.":
			beforeToolID = event.Update.MessageID
		case "Done.":
			afterToolID = event.Update.MessageID
		}
	}
	if beforeToolID == "" || afterToolID == "" || beforeToolID == afterToolID {
		var updates []string
		for _, raw := range client.seen[permissionStart:] {
			updates = append(updates, string(raw))
		}
		t.Fatalf("tool-separated assistant messages lack distinct IDs: before=%q after=%q updates=%s", beforeToolID, afterToolID, strings.Join(updates, "\n"))
	}
	if client.permissions != 1 {
		t.Fatalf("v2 permission requests: %d", client.permissions)
	}
	if content, err := os.ReadFile(filepath.Join(workspace, "v2-result.txt")); err != nil || string(content) != "approved" {
		t.Fatalf("approved tool side effect: %q %v", content, err)
	}
	secondStart := len(client.seen)
	promptMessageID(t, client.request(t, "session/prompt", map[string]any{"sessionId": second, "prompt": []any{map[string]string{"type": "text", "text": "wait-for-cancel"}}}))
	client.waitState(t, second, "running")
	select {
	case <-modelStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("cancellation fixture model did not start")
	}
	held := client.sendRequest(t, "session/prompt", map[string]any{"sessionId": second, "prompt": []any{map[string]string{"type": "text", "text": "cancel-before-insertion"}}})
	// The list response fences the pending prompt while the provider is blocked.
	// DeerFlow queues this prompt for insertion after the active turn.
	client.request(t, "session/list", map[string]any{"cwd": workspace})
	client.send(t, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]string{"sessionId": second}})
	requireBridgeError(t, client.response(t, held), -32800, "")
	if idle := client.waitState(t, second, "idle"); idle["stopReason"] != "cancelled" {
		t.Fatalf("cancel idle: %+v", idle)
	}
	client.assertUpdateSession(t, secondStart, second)
	for _, update := range client.seen[secondStart:] {
		if bytes.Contains(update, []byte("cancel-before-insertion")) {
			t.Fatalf("cancelled held prompt was inserted: %s", update)
		}
	}
	questionSession := create()
	client.request(t, "session/prompt", map[string]any{"sessionId": questionSession, "prompt": []any{map[string]string{"type": "text", "text": "bridge-question-turn"}}})
	for {
		frame := client.next(t)
		if frame.Method != "_deerflow/ask_user_question" {
			continue
		}
		var params struct {
			SessionID string                `json:"sessionId"`
			Questions []struct{ ID string } `json:"questions"`
		}
		if err := json.Unmarshal(frame.Params, &params); err != nil || params.SessionID != questionSession || len(params.Questions) != 1 || params.Questions[0].ID == "" {
			t.Fatalf("invalid v2 question: %s", frame.Params)
		}
		client.waitState(t, questionSession, "requires_action")
		client.send(t, map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{
			"outcome": "accepted", "answers": []any{map[string]any{"questionId": params.Questions[0].ID, "answers": []string{"bridge-answer-staging"}}},
		}})
		break
	}
	if idle := client.waitState(t, questionSession, "idle"); idle["stopReason"] != "end_turn" || !answerReachedModel.Load() {
		t.Fatalf("v2 question did not reach the next model request: %+v", idle)
	}
	client.request(t, "session/close", map[string]string{"sessionId": questionSession})
	client.request(t, "session/delete", map[string]string{"sessionId": questionSession})
	client.request(t, "session/delete", map[string]string{"sessionId": questionSession})
	if listed := client.request(t, "session/list", map[string]string{"cwd": workspace}); bytes.Contains(listed, []byte(questionSession)) {
		t.Fatalf("deleted session is still listed: %s", listed)
	}
	client.close(t)

	conn, _, line := connectCommand(t, ep, "STOP")
	_ = conn.Close()
	if line != "OK" {
		t.Fatal(line)
	}
	daemon.wait(t, true)
	originalToken := ep.Token
	daemon = launchDaemon(t, dataDir, runtimeDir, provider.URL+"/v1", "--vision-model", "fixture-model")
	ep = daemon.endpoint(t, runtimeDir)
	resumed := launchBridgeV2(t, bridge, dataDir, runtimeDir)
	resumed.request(t, "initialize", map[string]any{"protocolVersion": 2, "capabilities": map[string]any{}, "info": map[string]string{"name": "go-v2-resume-test", "version": "1"}})
	resumed.request(t, "session/resume", map[string]any{"sessionId": first, "cwd": workspace, "additionalDirectories": []any{}, "mcpServers": []any{}, "replayFrom": map[string]string{"type": "start"}})
	requireResumeSync(t, resumed.seen, first, true)
	requireUserMessage(t, resumed.seen, first, firstMessage)
	var replayed bool
	for _, raw := range resumed.seen {
		if bytes.Contains(raw, []byte("Done.")) {
			replayed = true
		}
	}
	if !replayed {
		var rendered []string
		for _, raw := range resumed.seen {
			rendered = append(rendered, string(raw))
		}
		t.Fatalf("resume from start did not replay completed prompt: %s; Bridge stderr: %s", strings.Join(rendered, "\n"), resumed.stderr.String())
	}
	var replayedBefore, replayedAfter bool
	for _, raw := range resumed.seen {
		var event struct {
			Update struct {
				MessageID string          `json:"messageId"`
				Content   json.RawMessage `json:"content"`
			} `json:"update"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		var content struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(event.Update.Content, &content) != nil {
			continue
		}
		replayedBefore = replayedBefore || (content.Text == "Preparing." && event.Update.MessageID == beforeToolID)
		replayedAfter = replayedAfter || (content.Text == "Done." && event.Update.MessageID == afterToolID)
	}
	if !replayedBefore || !replayedAfter {
		t.Fatalf("tool-separated message IDs changed on replay: before=%v after=%v", replayedBefore, replayedAfter)
	}
	callsBeforeRetry := modelCalls.Load()
	if retry := promptMessageID(t, resumed.request(t, "session/prompt", firstPrompt)); retry != firstMessage {
		t.Fatalf("retry after restart returned %q, original message %q", retry, firstMessage)
	}
	resumed.request(t, "session/close", map[string]any{"sessionId": first})
	if calls := modelCalls.Load(); calls != callsBeforeRetry {
		t.Fatalf("retry after restart started another model call: %d -> %d", callsBeforeRetry, calls)
	}
	beforeResume := len(resumed.seen)
	resumed.request(t, "session/resume", map[string]any{"sessionId": second, "cwd": workspace, "additionalDirectories": []any{}, "mcpServers": []any{}})
	requireResumeSync(t, resumed.seen[beforeResume:], second, false)
	resumed.request(t, "session/close", map[string]any{"sessionId": second})

	conn, _, line = connectCommand(t, ep, "STOP")
	_ = conn.Close()
	if line != "OK" {
		t.Fatal(line)
	}
	daemon.wait(t, true)
	// Desktop stdin stays open across a daemon restart. EOF from the backend
	// must still retire this bridge and its old session attachments.
	resumed.waitForExit(t)
	if _, err := os.Stat(filepath.Join(runtimeDir, "endpoint.json")); !os.IsNotExist(err) {
		t.Fatalf("endpoint after stop: %v", err)
	}
	if strings.Contains(client.stderr.String(), originalToken) || strings.Contains(resumed.stderr.String(), ep.Token) {
		t.Fatal("Bridge leaked daemon token")
	}
	if strings.Contains(client.stderr.String(), "skipped unrepresentable") || strings.Contains(resumed.stderr.String(), "skipped unrepresentable") {
		t.Fatalf("Bridge dropped a v1 update during v2 conversion: %s %s", client.stderr.String(), resumed.stderr.String())
	}
}

func TestExistingRustBridgeV2QueuedPrompts(t *testing.T) {
	bridge := os.Getenv("DEERFLOW_TEST_BRIDGE")
	if bridge == "" || testing.Short() {
		t.Skip("set DEERFLOW_TEST_BRIDGE to a native Bridge executable")
	}
	var calls atomic.Int64
	modelInputs := make(chan string, 8)
	releaseFirst := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		var lastUser string
		for _, message := range body.Messages {
			if message.Role == "user" {
				lastUser = string(message.Content)
			}
		}
		calls.Add(1)
		select {
		case modelInputs <- lastUser:
		case <-r.Context().Done():
			return
		}
		if strings.Contains(lastUser, "queue-head") {
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"fifo\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"fifo\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	dataDir, runtimeDir, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	daemon := launchDaemon(t, dataDir, runtimeDir, provider.URL+"/v1")
	daemon.endpoint(t, runtimeDir)
	client := launchBridgeV2(t, bridge, dataDir, runtimeDir)
	client.request(t, "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "fifo-test", "version": "1"}, "capabilities": map[string]any{}})
	raw := client.request(t, "session/new", map[string]any{"cwd": workspace})
	var session struct {
		ID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &session); err != nil || session.ID == "" {
		t.Fatalf("invalid new session: %s", raw)
	}
	requireBridgeConfig(t, raw, "approval", "auto")
	configured := client.request(t, "session/set_config_option", map[string]any{"sessionId": session.ID, "configId": "approval", "type": "id", "value": "ask"})
	requireBridgeConfig(t, configured, "approval", "ask")
	client.request(t, "session/close", map[string]any{"sessionId": session.ID})
	start := len(client.seen)
	resumeResult := client.request(t, "session/resume", map[string]any{"sessionId": session.ID, "cwd": workspace, "replayFrom": map[string]string{"type": "start"}})
	requireBridgeConfig(t, resumeResult, "approval", "ask")
	requireResumeSync(t, client.seen[start:], session.ID, true)

	requireModelInput := func(want string) {
		t.Helper()
		select {
		case input := <-modelInputs:
			if !strings.Contains(input, want) {
				t.Fatalf("model input %s does not contain %q", input, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("model did not receive %q", want)
		}
	}
	prompt := func(text string) map[string]any {
		return map[string]any{"sessionId": session.ID, "prompt": []any{map[string]string{"type": "text", "text": text}}, "idempotencyKey": text}
	}
	head := promptMessageID(t, client.request(t, "session/prompt", prompt("queue-head")))
	requireModelInput("queue-head")
	middle := client.sendRequest(t, "session/prompt", prompt("queue-middle"))
	retry := client.sendRequest(t, "session/prompt", prompt("queue-middle"))
	tail := client.sendRequest(t, "session/prompt", prompt("queue-tail"))
	client.request(t, "session/list", map[string]any{"cwd": workspace})
	close(releaseFirst)

	messageIDs := make(map[string]string)
	for len(messageIDs) < 3 {
		frame := client.next(t)
		if frame.Method != "" {
			continue
		}
		if len(frame.Error) != 0 {
			t.Fatalf("held prompt failed: %s", frame.Error)
		}
		messageIDs[string(frame.ID)] = promptMessageID(t, frame.Result)
	}
	middleID, retryID, tailID := messageIDs[fmt.Sprint(middle)], messageIDs[fmt.Sprint(retry)], messageIDs[fmt.Sprint(tail)]
	if middleID == "" || tailID == "" || middleID != retryID || head == middleID || head == tailID || middleID == tailID {
		t.Fatalf("unexpected message IDs, head=%s queued=%v", head, messageIDs)
	}
	requireModelInput("queue-middle")
	requireModelInput("queue-tail")
	client.request(t, "session/close", map[string]any{"sessionId": session.ID})
	if got := calls.Load(); got != 3 {
		t.Fatalf("want 3 model calls after a duplicate pending prompt, got %d", got)
	}
}
