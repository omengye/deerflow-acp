package deerflow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

type sdkAutoPatchLearningEvaluator struct{}

func (*sdkAutoPatchLearningEvaluator) Identity() string { return "sdk-learning-auto-patch-fixture-v1" }
func (*sdkAutoPatchLearningEvaluator) Evaluate(context.Context, harness.SkillBehaviorInput) (harness.SkillBehaviorResult, error) {
	return harness.SkillBehaviorResult{}, harness.ErrPermissionDenied // No job is queued by this startup/status fixture.
}

func TestSkillLearningAutoPatchSDKStageReadinessAndManagementStatus(t *testing.T) {
	for _, mode := range []string{"on", "no-discovery", "no-learning", "no-matching"} {
		t.Run(mode, func(t *testing.T) {
			_, cfg := skillFixture(t)
			cfg.Engine = engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
				return harness.RunResult{StopReason: "end_turn"}, nil
			})
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				http.Error(w, "no model call authorized by this fixture", http.StatusServiceUnavailable)
			}))
			defer server.Close()
			budget := harness.SkillMaintenancePolicy{MaxJobSeconds: 60, Workers: 1}
			cfg.SkillLearning = &harness.SkillLearningOptions{Idle: time.Second, Policy: budget, Consolidation: &harness.SkillGenerationModelConfig{}, Matching: &harness.SkillGenerationModelConfig{}}
			cfg.SkillExperienceExtractor, cfg.SkillExperienceConsolidator, cfg.SkillExperienceMatcher = &sdkMatchingExtractor{}, &sdkExperienceMerge{}, &sdkExperienceMatcher{}
			cfg.SkillValidator = &sdkExperienceReview{}
			cfg.SkillGeneration = &harness.SkillGenerationOptions{Model: harness.SkillGenerationModelConfig{Route: harness.ModelRoute{Provider: "openai", Model: "fixture", BaseURL: server.URL, APIKey: "unused-fixture"}}, Policy: budget, Sources: []string{"project"}}
			cfg.SkillDiscovery = &harness.SkillDiscoveryOptions{RepeatThreshold: 2, RepeatWindowDays: 30, CooldownHours: 24, MaxPendingProposals: 20}
			cfg.SkillBehavior = &harness.SkillBehaviorOptions{Suites: []harness.SkillBehaviorSuite{{Version: "skill-behavior-v1", ID: "research-fixture", SourceID: "project", Name: "research", Cases: []harness.SkillBehaviorCase{
				{ID: "targeted", Kind: "targeted", Prompt: "Verify sources", Repetitions: 1, Files: map[string]string{}, Fixtures: []harness.SkillBehaviorFixture{}, Assertions: []harness.SkillBehaviorAssertion{{ID: "answer", Kind: "output_equals", Expected: "verified"}}},
				{ID: "regression", Kind: "regression", Holdout: true, Prompt: "Retain existing behavior", Repetitions: 1, Files: map[string]string{}, Fixtures: []harness.SkillBehaviorFixture{}, Assertions: []harness.SkillBehaviorAssertion{{ID: "answer", Kind: "output_equals", Expected: "retained"}}},
			}}}}
			cfg.SkillBehaviorEvaluator = &sdkAutoPatchLearningEvaluator{}
			cfg.SkillAutoPatch = &harness.SkillAutoPatchOptions{MaxChangedLines: 40, ObservationHours: 72, MinObservations: 3, RollbackFailureThreshold: 2}
			switch mode {
			case "no-discovery":
				cfg.SkillDiscovery = nil
			case "no-learning":
				cfg.SkillLearning, cfg.SkillExperienceExtractor, cfg.SkillExperienceConsolidator, cfg.SkillExperienceMatcher = nil, nil, nil, nil
			case "no-matching":
				cfg.SkillLearning.Matching, cfg.SkillExperienceMatcher = nil, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), testutil.IntegrationTimeout(10*time.Second))
			defer cancel()
			c, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			status, err := c.SkillLearningStatus(ctx)
			if err != nil || status.Mode != "automatic" || status.AutoPatchEnabled != (mode != "no-discovery") || status.ProposalDiscoveryEnabled != (mode != "no-discovery") || status.Enabled != (mode != "no-learning") || status.MatchingEnabled != (mode != "no-learning" && mode != "no-matching") {
				t.Fatal("automatic mode hides an unavailable pipeline stage", status, err)
			}
			data, err := c.ManageLocal(ctx, localhost.ManagementRequest{Operation: "skill.learning.status"})
			managed, ok := data.(harness.SkillLearningStatus)
			if err != nil || !ok || !reflect.DeepEqual(managed, status) {
				t.Fatal("management status differs from trusted SDK", data, status, err)
			}
			patch, err := c.SkillAutoPatchStatus(ctx)
			if err != nil || !patch.Enabled || patch.Options == nil || patch.PublishedToday != 0 {
				t.Fatal("automatic publication status", patch, err)
			}
			if calls.Load() != 0 {
				t.Fatal("startup/status unexpectedly called a model", calls.Load())
			}
		})
	}
}
