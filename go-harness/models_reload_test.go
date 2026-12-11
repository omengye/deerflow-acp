package deerflow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
)

func TestReloadModelsDuringActiveRun(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseOld := func() {
		releaseOnce.Do(func() { close(release) })
	}
	var oldCalls atomic.Int32
	oldProvider := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
		oldCalls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		_ = modelstreamtest.WriteCompletion(w, map[string]any{
			"id":      "old-1",
			"object":  "chat.completion",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-old-model"}, "finish_reason": "stop"}},
		})
	}))
	defer oldProvider.Close()
	defer releaseOld()

	var newCalls atomic.Int32
	newProvider := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
		newCalls.Add(1)
		_ = modelstreamtest.WriteCompletion(w, map[string]any{
			"id":      "new-1",
			"object":  "chat.completion",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-new-model"}, "finish_reason": "stop"}},
		})
	}))
	defer newProvider.Close()

	workspace := t.TempDir()
	cfg := Config{
		DataDir:        t.TempDir(),
		PermissionMode: harness.PermissionModeAll,
		Provider:       "openai",
		Model:          "old-model",
		BaseURL:        oldProvider.URL + "/v1",
		APIKey:         "old-key",
		Models: []harness.ConfigValue{
			{Value: "old-model", Name: "Old Model"},
		},
	}

	ctx := context.Background()
	client, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer client.Close()

	sess1, err := client.NewSession(ctx, workspace)
	if err != nil {
		t.Fatalf("NewSession 1 failed: %v", err)
	}

	type runOut struct {
		res harness.RunResult
		err error
	}
	done1 := make(chan runOut, 1)
	go func() {
		res, err := client.Run(ctx, sess1.ID, []harness.Content{{Type: "text", Text: "run on old model"}}, nil, nil)
		done1 <- runOut{res: res, err: err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("active run never reached old provider")
	}

	// ReloadModels must succeed immediately while sess1 is blocked in the old provider.
	reloadDone := make(chan error, 1)
	go func() {
		reloadDone <- client.ReloadModels(ctx, Config{
			Provider: "openai",
			Model:    "new-model",
			BaseURL:  newProvider.URL + "/v1",
			APIKey:   "new-key",
			Models: []harness.ConfigValue{
				{Value: "old-model", Name: "Old Model"},
				{Value: "new-model", Name: "New Model"},
			},
			ModelRoutes: map[string]harness.ModelRoute{
				"old-model": {Provider: "openai", Model: "old-model", BaseURL: oldProvider.URL + "/v1", APIKey: "old-key"},
			},
			Media: harness.MediaConfig{
				VisionModels: []string{"new-model"},
			},
		})
	}()

	select {
	case err := <-reloadDone:
		if err != nil {
			t.Fatalf("ReloadModels failed during active run: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ReloadModels blocked on active run")
	}

	// New sessions and ConfigOptions must immediately see the new model list and default model
	// even while sess1 is still mid-flight.
	sess2, err := client.NewSession(ctx, workspace)
	if err != nil {
		t.Fatalf("NewSession 2 failed: %v", err)
	}
	if sess2.Model != "new-model" {
		t.Fatalf("expected new session default model new-model, got %q", sess2.Model)
	}
	opts, err := client.ConfigOptions(ctx, sess2.ID)
	if err != nil {
		t.Fatalf("ConfigOptions failed: %v", err)
	}
	var foundNew bool
	for _, opt := range opts {
		if opt.ID == "model" {
			for _, choice := range opt.Options {
				if choice.Value == "new-model" {
					foundNew = true
				}
			}
		}
	}
	if !foundNew {
		t.Fatalf("ConfigOptions missing reloaded model: %+v", opts)
	}
	var answer2 string
	res2, err := client.Run(ctx, sess2.ID, []harness.Content{{Type: "text", Text: "run on new model"}}, func(_ context.Context, e harness.RunEvent) error {
		if e.Kind == "text_delta" {
			answer2 += e.Text
		}
		return nil
	}, nil)
	if err != nil || res2.StopReason != "end_turn" {
		t.Fatalf("prompt on reloaded model failed: res=%+v err=%v", res2, err)
	}
	if newCalls.Load() != 1 || answer2 != "from-new-model" {
		t.Fatalf("expected new provider call with from-new-model, got calls=%d text=%q", newCalls.Load(), answer2)
	}

	// Release active run on old provider and verify it finishes cleanly.
	releaseOld()
	out1 := <-done1
	if out1.err != nil || out1.res.StopReason != "end_turn" {
		t.Fatalf("in-flight run failed after ReloadModels: res=%+v err=%v", out1.res, out1.err)
	}
	if oldCalls.Load() != 1 {
		t.Fatalf("expected 1 old provider call, got %d", oldCalls.Load())
	}
}
