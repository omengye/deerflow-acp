package deerflow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
)

// A live model reload changes the background host policy hash. Tasks admitted
// before the reload must stay valid (and run on the reloaded catalog) instead
// of failing validation with ErrTaskOriginConflict and being retried forever.
func TestReloadModelsKeepsBackgroundTasksAdmittedBeforeReload(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "bad fixture request", http.StatusBadRequest)
			return
		}
		isChild, hasTool := false, false
		for _, m := range request.Messages {
			if m.Role == "user" && strings.Contains(string(m.Content), "CHILD_INSTRUCTION") {
				isChild = true
			}
			if m.Role == "tool" {
				hasTool = true
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if !isChild && !hasTool {
			args, _ := json.Marshal(`{"instruction":"CHILD_INSTRUCTION: report done","description":"child work"}`)
			fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"delegate-once\",\"type\":\"function\",\"function\":{\"name\":\"background_agent\",\"arguments\":%s}}]},\"finish_reason\":\"tool_calls\"}]}\n\n", args)
		} else {
			fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Work finished\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":30,\"total_tokens\":80}}\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	limits := harness.BudgetLimits{MaxModelCalls: 8, MaxToolCalls: 2, MaxTokens: 100000}
	cfg := Config{
		DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture",
		BaseURL: provider.URL + "/v1", BackgroundWorkers: 1, Budget: &limits,
		Models:            []harness.ConfigValue{{Value: "fixture", Name: "Fixture"}},
		ModelOutputLimits: fixtureModelOutputLimits(256, "fixture"),
	}
	c, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}()
	sess, err := c.NewSession(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Hold the worker before its first validation. Blocking at the provider
	// would allow the task to have passed validation before the reload.
	c.background.resourceAdmission.Lock()
	releaseWorker := sync.OnceFunc(c.background.resourceAdmission.Unlock)
	defer releaseWorker()
	result, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "Delegate the child work"}}, nil,
		func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
			return harness.AllowOnce, nil
		})
	if err != nil || result.Execution == nil || result.Execution.Status != harness.ExecutionCompleted {
		t.Fatalf("parent result=%+v err=%v", result, err)
	}
	tasks, err := c.BackgroundTasks(ctx, sess.ID, "", 10)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks=%+v err=%v", tasks, err)
	}
	task := tasks[0]
	if task.Status != "pending" || task.Attempt != 0 {
		t.Fatalf("expected a queued task before reload: %+v", task)
	}
	var bindingData []byte
	if err = c.store.DB().QueryRowContext(ctx, `SELECT payload FROM harness_background_bindings WHERE task_id=?`, task.ID).Scan(&bindingData); err != nil {
		t.Fatal(err)
	}
	var binding background.Binding
	if err = json.Unmarshal(bindingData, &binding); err != nil {
		t.Fatal(err)
	}
	if err = c.background.Validate(ctx, binding); err != nil {
		t.Fatalf("task invalid before reload: %v", err)
	}
	before := c.background.currentPolicies()

	if err = c.ReloadModels(ctx, withExtraFixtureRoute(cfg)); err != nil {
		t.Fatal(err)
	}
	after := c.background.currentPolicies()
	if after.policy == before.policy && after.legacyPolicy == before.legacyPolicy && after.roleV2Policy == before.roleV2Policy {
		t.Fatal("fixture reload did not change the host policy; the test would not exercise the regression")
	}
	if err = c.background.Validate(ctx, binding); err != nil {
		t.Fatalf("task admitted before a model reload became invalid: %v", err)
	}

	releaseWorker()
	for task.Status == "pending" || task.Status == "running" {
		task, err = c.WaitBackgroundTask(ctx, sess.ID, task.ID, task.Version)
		if err != nil {
			t.Fatal(err)
		}
	}
	if task.Status != "completed" || task.Attempt != 1 {
		t.Fatalf("task did not complete after reload: %+v", task)
	}
}

// Typical desktop edit: add a model with its own route.
func withExtraFixtureRoute(next Config) Config {
	next.Models = []harness.ConfigValue{{Value: "fixture", Name: "Fixture"}, {Value: "extra", Name: "Extra"}}
	next.ModelRoutes = map[string]harness.ModelRoute{
		"extra": {Provider: "openai", Model: "extra-wire", BaseURL: next.BaseURL, APIKey: "extra"},
	}
	next.ModelOutputLimits = fixtureModelOutputLimits(256, "fixture", "extra")
	return next
}

func TestReloadModelsKeepsCompletedTaskNotificationResumable(t *testing.T) {
	f := newContinuationFixture(t, false)
	if err := f.c.ReloadModels(f.ctx, withExtraFixtureRoute(f.cfg)); err != nil {
		t.Fatal(err)
	}
	result, err := f.c.ProcessBackgroundNotification(f.ctx, f.sess.ID, f.note.ID, nil, nil)
	if err != nil || result.Execution == nil || result.Execution.Status != harness.ExecutionCompleted {
		t.Fatalf("continuation after reload=%+v err=%v", result, err)
	}
}

// Reloads only ever supersede hashes; a hash that was never current (for
// example one pinned to a different permission mode) is still rejected.
func TestBackgroundPoliciesOnlyAcceptSupersededHashes(t *testing.T) {
	p := backgroundPolicies{policy: "new", superseded: map[string]struct{}{supersededPolicyKey(policySlotCatalog, "old"): {}}}
	if !p.accepts(policySlotCatalog, p.policy, "new") || !p.accepts(policySlotCatalog, p.policy, "old") {
		t.Fatal("current or superseded catalog policy rejected")
	}
	if p.accepts(policySlotCatalog, p.policy, "other") {
		t.Fatal("never-current policy accepted")
	}
	if p.accepts(policySlotLegacy, "", "old") {
		t.Fatal("superseded catalog policy accepted for a different spec slot")
	}
}
