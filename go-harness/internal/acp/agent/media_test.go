package agent_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
	"github.com/omengye/deerflow-acp/go-harness/internal/assets"
)

func enableMedia(t *testing.T, f *fixture, vision ...string) {
	t.Helper()
	store, err := assets.NewStore(context.Background(), filepath.Join(filepath.Dir(f.cwd), "assets"), f.db.DB())
	if err != nil {
		t.Fatal(err)
	}
	f.service.Assets = store
	f.service.Media = harness.MediaConfig{VisionModels: vision}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
}
func mediaImage(n int) harness.Content {
	if n < 32 {
		n = 32
	}
	data := make([]byte, n)
	copy(data, []byte("\x89PNG\r\n\x1a\n"))
	return harness.Content{Type: "image", MimeType: "image/png", Data: base64.StdEncoding.EncodeToString(data)}
}
func mediaFileURI(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}
func mediaInitialize(t *testing.T, c *client) bool {
	t.Helper()
	id := c.request(t, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	var response struct {
		Caps struct {
			Prompt struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
		} `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(c.success(t, id), &response); err != nil {
		t.Fatal(err)
	}
	return response.Caps.Prompt.Image
}

func TestPreviewResourceBlocksUseClientContent(t *testing.T) {
	accepted := make(chan []harness.Content, 1)
	f := newFixture(t, engineFunc(func(_ context.Context, req harness.RunRequest, _ harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		accepted <- req.Input
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	enableMedia(t, f, "fake-model")
	c := connect(t, f.service)
	c.success(t, c.request(t, "initialize", map[string]any{"protocolVersion": 1, "clientInfo": map[string]string{"name": "deerflow-acp-v2-backend", "version": "1"}}))
	sid := c.newSession(t, f.cwd)
	outside := filepath.Join(t.TempDir(), "private.txt")
	if err := os.WriteFile(outside, []byte("contents from disk"), 0600); err != nil {
		t.Fatal(err)
	}
	uri := mediaFileURI(outside)
	id := c.request(t, "session/prompt", map[string]any{"sessionId": sid, "_meta": map[string]any{"deerflow": map[string]any{"v2Submission": map[string]string{"requestId": "resource-input"}}},
		"prompt": []any{
			map[string]any{"type": "resource_link", "name": "private.txt", "uri": uri},
			map[string]any{"type": "resource", "resource": map[string]string{"uri": uri, "text": "supplied by client"}},
			map[string]any{"type": "resource", "resource": map[string]string{"uri": "example:binary", "mimeType": "application/octet-stream", "blob": "Ymlu"}},
		}})
	if msg := c.read(t); msg.Method != "_deerflow/prompt_inserted" {
		t.Fatalf("input not accepted: %+v", msg)
	}
	stopReason(t, c.success(t, id), "end_turn")
	input := <-accepted
	if len(input) != 3 || input[0].Type != "resource_reference" || input[0].Asset != nil || input[0].URI != uri ||
		input[1].Type != "resource" || input[1].Text != "supplied by client" || input[2].Asset == nil || input[2].Data != "" {
		t.Fatalf("incorrect normalized resource blocks: %+v", input)
	}
	id = c.request(t, "_deerflow/sync_session", map[string]any{"sessionId": sid, "cwd": f.cwd, "replay": true})
	first := update(t, c.read(t), sid, "user_message_chunk")
	var link harness.Content
	if err := json.Unmarshal(first.Update.Content, &link); err != nil || link.Type != "resource_link" || link.URI != uri {
		t.Fatalf("replayed link: %s", first.Update.Content)
	}
	for _, want := range []struct{ uri, key, body string }{{uri, "text", "supplied by client"}, {"example:binary", "blob", "Ymlu"}} {
		chunk := update(t, c.read(t), sid, "user_message_chunk")
		var block struct {
			Type     string
			Resource map[string]string
		}
		if err := json.Unmarshal(chunk.Update.Content, &block); err != nil || block.Type != "resource" || block.Resource["uri"] != want.uri || block.Resource[want.key] != want.body {
			t.Fatalf("replayed resource: %s", chunk.Update.Content)
		}
	}
	c.success(t, id)
}

func TestGeneratedImageEventCommitsAndReplaysAsACPImage(t *testing.T) {
	var f *fixture
	raw := mediaImage(64)
	f = newFixture(t, engineFunc(func(ctx context.Context, req harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		image, err := f.service.Assets.StageModelImage(ctx, req.Session, req.RunID, raw)
		if err != nil {
			return harness.RunResult{}, err
		}
		if err := emit(ctx, harness.RunEvent{Kind: "image_delta", Content: []harness.Content{image}}); err != nil {
			return harness.RunResult{}, err
		}
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	enableMedia(t, f, "fake-model")
	c := connect(t, f.service)
	mediaInitialize(t, c)
	sid := c.newSession(t, f.cwd)
	id := c.request(t, "session/prompt", map[string]any{"sessionId": sid, "prompt": []harness.Content{{Type: "text", Text: "draw"}}})
	updates, result := collectMediaResponse(t, c, id)
	if result.Error != nil {
		t.Fatal(result.Error)
	}
	check := func(updates []sessionUpdate) {
		t.Helper()
		var images int
		for _, update := range updates {
			if update.Update.Kind != "agent_message_chunk" {
				continue
			}
			var content harness.Content
			if err := json.Unmarshal(update.Update.Content, &content); err != nil {
				t.Fatal(err)
			}
			if content.Type == "image" {
				images++
				if content.Data != raw.Data || content.MimeType != raw.MimeType || content.Asset != nil || content.URI != "" {
					t.Fatalf("invalid ACP image: %+v", content)
				}
			}
		}
		if images != 1 {
			t.Fatalf("ACP image chunks=%d", images)
		}
	}
	check(updates)
	var assetsCount int
	if err := f.db.DB().QueryRow(`SELECT count(*) FROM harness_assets WHERE session_id=?`, sid).Scan(&assetsCount); err != nil || assetsCount != 1 {
		t.Fatalf("asset commit count=%d err=%v", assetsCount, err)
	}
	var stored string
	if err := f.db.DB().QueryRow(`SELECT CAST(event AS TEXT) FROM harness_events WHERE session_id=? AND CAST(event AS TEXT) LIKE '%image_delta%'`, sid).Scan(&stored); err != nil || strings.Contains(stored, raw.Data) || !strings.Contains(stored, "deerflow-asset://") {
		t.Fatalf("event stored image bytes or lost reference: %v %q", err, stored)
	}
	id = c.request(t, "session/load", map[string]any{"sessionId": sid, "cwd": f.cwd, "mcpServers": []any{}})
	updates, result = collectMediaResponse(t, c, id)
	if result.Error != nil {
		t.Fatal(result.Error)
	}
	check(updates)
}
func collectMediaResponse(t *testing.T, c *client, id int) ([]sessionUpdate, wireMessage) {
	t.Helper()
	var updates []sessionUpdate
	deadline := time.NewTimer(45 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case err := <-c.readErrors:
			t.Fatal(err)
		case <-deadline.C:
			t.Fatal("media response timeout")
		case msg, ok := <-c.messages:
			if !ok {
				t.Fatal("media connection closed")
			}
			if msg.Method == "" {
				if string(msg.ID) != strconv.Itoa(id) {
					t.Fatalf("unexpected response: %+v", msg)
				}
				return updates, msg
			}
			if msg.Method != "session/update" {
				t.Fatalf("unexpected method: %s", msg.Method)
			}
			var u sessionUpdate
			if err := json.Unmarshal(msg.Params, &u); err != nil {
				t.Fatal(err)
			}
			updates = append(updates, u)
		}
	}
}

func TestLongHistoryReplaysFinalImageWithBackpressure(t *testing.T) {
	var f *fixture
	raw := mediaImage(3 * 1024 * 1024)
	f = newFixture(t, engineFunc(func(ctx context.Context, req harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		image, err := f.service.Assets.StageModelImage(ctx, req.Session, req.RunID, raw)
		if err != nil {
			return harness.RunResult{}, err
		}
		if err := emit(ctx, harness.RunEvent{Kind: "image_delta", Content: []harness.Content{image}}); err != nil {
			return harness.RunResult{}, err
		}
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	enableMedia(t, f, "fake-model")
	c := connect(t, f.service)
	mediaInitialize(t, c)
	sid := c.newSession(t, f.cwd)
	const chunks = 512
	for i := 0; i < chunks; i++ {
		_, err := f.service.Store.Append(t.Context(), harness.RunEvent{SessionID: sid, RunID: "previous-run", Kind: "text_delta", Text: strings.Repeat("x", 2048)})
		if err != nil {
			t.Fatal(err)
		}
	}
	id := c.request(t, "session/prompt", map[string]any{"sessionId": sid, "prompt": []harness.Content{{Type: "text", Text: "draw"}}})
	_, response := collectMediaResponse(t, c, id)
	if response.Error != nil {
		t.Fatal(response.Error)
	}
	id = c.request(t, "session/load", map[string]any{"sessionId": sid, "cwd": f.cwd, "mcpServers": []any{}})
	// Fill the reader channel and OS pipe before consuming replay. A replay
	// must wait for this reader rather than closing the bounded live queue.
	time.Sleep(100 * time.Millisecond)
	updates, response := collectMediaResponse(t, c, id)
	if response.Error != nil {
		t.Fatal(response.Error)
	}
	textChunks, images := 0, 0
	for _, update := range updates {
		if update.Update.Kind != "agent_message_chunk" {
			continue
		}
		var content harness.Content
		if err := json.Unmarshal(update.Update.Content, &content); err != nil {
			t.Fatal(err)
		}
		switch content.Type {
		case "text":
			textChunks++
		case "image":
			images++
			if textChunks != chunks || content.Data != raw.Data {
				t.Fatal("final image was reordered or damaged")
			}
		}
	}
	if textChunks != chunks || images != 1 {
		t.Fatalf("replay text chunks=%d images=%d", textChunks, images)
	}
}

func TestMediaCapabilityRequiresAvailableVisionModelAndStorage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		storage bool
		vision  []string
		want    bool
	}{
		{"off", true, nil, false}, {"no storage", false, []string{"fake-model"}, false}, {"unavailable model", true, []string{"not-configured"}, false}, {"enabled", true, []string{"fake-model"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			if tc.storage {
				enableMedia(t, f, tc.vision...)
			} else {
				f.service.Media.VisionModels = tc.vision
			}
			c := connect(t, f.service)
			if got := mediaInitialize(t, c); got != tc.want {
				t.Fatalf("image=%v", got)
			}
		})
	}
}

func TestMediaPromptPersistsReferencesLoadHydratesAndResumeIsSilent(t *testing.T) {
	accepted := make(chan harness.RunRequest, 2)
	f := newFixture(t, engineFunc(func(_ context.Context, r harness.RunRequest, _ harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		accepted <- r
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	enableMedia(t, f, "fake-model")
	path := filepath.Join(f.cwd, "notes.txt")
	if err := os.WriteFile(path, []byte("original attachment"), 0600); err != nil {
		t.Fatal(err)
	}
	c := connect(t, f.service)
	if !mediaInitialize(t, c) {
		t.Fatal("vision missing")
	}
	sid := c.newSession(t, f.cwd)
	img := mediaImage(32)
	prompt := []harness.Content{{Type: "text", Text: "inspect"}, img, {Type: "resource_link", URI: mediaFileURI(path), Name: "notes.txt"}}
	id := c.request(t, "session/prompt", map[string]any{"sessionId": sid, "prompt": prompt})
	stopReason(t, c.success(t, id), "end_turn")
	req := <-accepted
	if req.Input[1].Data != "" || req.Input[1].Asset == nil || req.Input[2].Asset == nil {
		t.Fatal("engine received raw media")
	}
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	id = c.request(t, "session/load", map[string]any{"sessionId": sid, "cwd": f.cwd, "mcpServers": []any{}})
	updates, result := collectMediaResponse(t, c, id)
	if result.Error != nil || len(updates) != 3 {
		t.Fatalf("load updates=%d error=%v", len(updates), result.Error)
	}
	var replayImage, replayFile harness.Content
	if err := json.Unmarshal(updates[1].Update.Content, &replayImage); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(updates[2].Update.Content, &replayFile); err != nil {
		t.Fatal(err)
	}
	if replayImage.Data != img.Data || replayImage.URI != "" || replayImage.Asset != nil || !strings.HasPrefix(replayFile.URI, "file:///") || replayFile.URI == mediaFileURI(path) || replayFile.Asset != nil {
		t.Fatal("wire projection failed")
	}
	for _, u := range updates {
		if u.Update.Kind != "user_message_chunk" || strings.Contains(string(u.Update.Content), "deerflow-asset") || strings.Contains(string(u.Update.Content), "\"asset\"") {
			t.Fatal("internal reference on wire")
		}
	}
	id = c.request(t, "session/resume", map[string]any{"sessionId": sid, "cwd": f.cwd, "mcpServers": []any{}})
	c.success(t, id)
	// Attachment-only prompts are valid.
	id = c.request(t, "session/prompt", map[string]any{"sessionId": sid, "prompt": []harness.Content{img}})
	stopReason(t, c.success(t, id), "end_turn")
	<-accepted
	var stored string
	if err := f.db.DB().QueryRow(`SELECT group_concat(CAST(content AS TEXT)) FROM harness_inputs`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, img.Data) || strings.Contains(stored, "\"data\"") {
		t.Fatal("inline image persisted")
	}
}

func TestMediaWireForgeryRemoteImagesAndNonVisionFailBeforeAcceptance(t *testing.T) {
	var calls atomic.Int32
	f := newFixture(t, engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		calls.Add(1)
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	enableMedia(t, f, "another-vision-model")
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	cases := []any{
		mediaImage(32),
		map[string]any{"type": "image", "data": mediaImage(32).Data, "mimeType": "image/png", "asset": map[string]any{"id": "forged"}},
		map[string]any{"type": "resource_link", "name": "forged", "uri": "deerflow-asset://another/id"},
		map[string]any{"type": "image", "uri": "https://example.invalid/photo.png", "mimeType": "image/png"},
		map[string]any{"type": "resource_link", "name": "photo.png", "uri": "https://example.invalid/photo"},
		map[string]any{"type": "resource_link", "name": "photo", "uri": "https://example.invalid/photo", "mimeType": "image/png"},
		map[string]any{"type": "image", "data": 12, "mimeType": "image/png"},
		map[string]any{"type": "resource_link", "name": "notes", "uri": mediaFileURI(filepath.Join(f.cwd, "notes.txt")), "size": nil},
	}
	for _, block := range cases {
		id := c.request(t, "session/prompt", map[string]any{"sessionId": sid, "prompt": []any{block}})
		msg := c.response(t, id)
		if msg.Error == nil || msg.Error.Code != protocol.InvalidParams {
			t.Fatalf("bad media accepted: %+v", msg)
		}
	}
	var n int
	if err := f.db.DB().QueryRow(`SELECT count(*) FROM harness_inputs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 || calls.Load() != 0 {
		t.Fatal("invalid input reached durable acceptance or engine")
	}
}

func TestACPArtifactAppearsOnceOnLiveAndLoadAndListRequiresOwner(t *testing.T) {
	f := newFixture(t, nil)
	enableMedia(t, f)
	dir := filepath.Join(f.cwd, ".deerflow", "outputs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.txt"), []byte("report"), 0600); err != nil {
		t.Fatal(err)
	}
	f.service.Engine = engineFunc(func(ctx context.Context, r harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		for _, phase := range []struct{ kind, status string }{{"tool_start", "pending"}, {"tool_execute", "in_progress"}} {
			if err := emit(ctx, harness.RunEvent{Kind: phase.kind, ToolCallID: "present", ToolName: "present_files", Status: phase.status, Arguments: json.RawMessage(`{"paths":["report.txt"]}`)}); err != nil {
				return harness.RunResult{}, err
			}
		}
		if _, err := f.service.Assets.StageArtifacts(ctx, r.Session, r.RunID, "present", []string{"report.txt"}); err != nil {
			return harness.RunResult{}, err
		}
		err := emit(ctx, harness.RunEvent{Kind: "tool_end", ToolCallID: "present", ToolName: "present_files", Status: "completed"})
		return harness.RunResult{StopReason: "end_turn"}, err
	})
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	id := c.request(t, "session/prompt", promptParams(sid, "create report"))
	updates, msg := collectMediaResponse(t, c, id)
	if msg.Error != nil {
		t.Fatal(msg.Error)
	}
	assertOne := func(updates []sessionUpdate) {
		t.Helper()
		var links int
		for _, u := range updates {
			var content harness.Content
			if json.Unmarshal(u.Update.Content, &content) == nil && content.Type == "resource_link" {
				links++
				if u.Update.Kind != "agent_message_chunk" || !strings.HasPrefix(content.URI, "file:///") {
					t.Fatal("invalid artifact update")
				}
			}
			if strings.Contains(string(u.Update.Content), "deerflow-asset://") || strings.Contains(string(u.Update.Content), "\"asset\"") {
				t.Fatal("artifact metadata leaked")
			}
		}
		if links != 1 {
			t.Fatalf("artifact links=%d", links)
		}
	}
	assertOne(updates)
	id = c.request(t, "session/load", map[string]any{"sessionId": sid, "cwd": f.cwd, "mcpServers": []any{}})
	updates, msg = collectMediaResponse(t, c, id)
	if msg.Error != nil {
		t.Fatal(msg.Error)
	}
	assertOne(updates)
	id = c.request(t, "_deerflow/artifacts/list", map[string]any{"sessionId": sid})
	var listed struct {
		Artifacts []harness.Content `json:"artifacts"`
	}
	if err := json.Unmarshal(c.success(t, id), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Artifacts) != 1 || listed.Artifacts[0].Asset != nil || !strings.HasPrefix(listed.Artifacts[0].URI, "file:///") {
		t.Fatal("artifact listing invalid")
	}
	other := connect(t, f.service)
	other.initialize(t)
	id = other.request(t, "_deerflow/artifacts/list", map[string]any{"sessionId": sid})
	if msg := other.response(t, id); msg.Error == nil {
		t.Fatal("foreign owner listed artifacts")
	}
}

func TestPreviewResourceLinkFallbacksAndBounds(t *testing.T) {
	accepted := make(chan []harness.Content, 1)
	f := newFixture(t, engineFunc(func(_ context.Context, req harness.RunRequest, _ harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		accepted <- req.Input
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	enableMedia(t, f, "fake-model")
	c := connect(t, f.service)
	c.success(t, c.request(t, "initialize", map[string]any{"protocolVersion": 1, "clientInfo": map[string]string{"name": "deerflow-acp-v2-backend", "version": "1"}}))
	sid := c.newSession(t, f.cwd)

	// Workspace directory, .svg file, and external >25 MiB file:// link all remain reference-only.
	subDir := filepath.Join(f.cwd, "src")
	if err := os.Mkdir(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	svgFile := filepath.Join(f.cwd, "diagram.svg")
	if err := os.WriteFile(svgFile, []byte("<svg></svg>"), 0600); err != nil {
		t.Fatal(err)
	}
	outsideLarge := filepath.Join(t.TempDir(), "archive.bin")

	id := c.request(t, "session/prompt", map[string]any{
		"sessionId": sid,
		"_meta":     map[string]any{"deerflow": map[string]any{"v2Submission": map[string]string{"requestId": "ref-fallbacks"}}},
		"prompt": []any{
			map[string]any{"type": "resource_link", "name": "src", "title": "Source Dir", "uri": mediaFileURI(subDir)},
			map[string]any{"type": "resource_link", "name": "diagram.svg", "uri": mediaFileURI(svgFile)},
			map[string]any{"type": "resource_link", "name": "archive.bin", "uri": mediaFileURI(outsideLarge), "size": 30 << 20},
			map[string]any{"type": "resource", "resource": map[string]string{"uri": "example://dir/" + strings.Repeat("a", 1200) + ".bin", "mimeType": "application/octet-stream", "blob": "Ymlu"}},
		},
	})
	if msg := c.read(t); msg.Method != "_deerflow/prompt_inserted" {
		t.Fatalf("input not accepted: %+v", msg)
	}
	stopReason(t, c.success(t, id), "end_turn")
	input := <-accepted
	if len(input) != 4 {
		t.Fatalf("expected 4 items, got %+v", input)
	}
	for idx := range 3 {
		if input[idx].Type != "resource_reference" || input[idx].Asset != nil {
			t.Fatalf("item %d should stay reference-only: %+v", idx, input[idx])
		}
	}
	if input[3].Asset == nil || len(input[3].Asset.Name) > 255 {
		t.Fatalf("resource_blob asset name not bounded: %+v", input[3].Asset)
	}

	// Description > 2048 bytes is rejected before durable commit.
	oversized := c.request(t, "session/prompt", map[string]any{
		"sessionId": sid,
		"_meta":     map[string]any{"deerflow": map[string]any{"v2Submission": map[string]string{"requestId": "too-long", "idempotencyKey": "k-too-long"}}},
		"prompt": []any{
			map[string]any{"type": "resource_link", "name": "doc", "uri": "https://example.invalid/doc", "description": strings.Repeat("x", 2049)},
		},
	})
	if msg := c.response(t, oversized); msg.Error == nil {
		t.Fatal("oversized description should fail before commit")
	}
}
