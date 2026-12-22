package deerflow

import (
	"context"
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/skillmaintenance"
)

type sdkMatchingExtractor struct{ calls atomic.Int32 }

func (e *sdkMatchingExtractor) Identity() string { return "sdk-matching-extract-v1" }
func (e *sdkMatchingExtractor) Extract(ctx context.Context, input harness.SkillLearningInput) ([]harness.SkillExperienceCandidate, error) {
	if err := sdkMatchingCall(ctx, "experience_extract"); err != nil {
		return nil, err
	}
	e.calls.Add(1)
	refs := []string{}
	for _, ref := range input.References {
		if ref.Kind == "user" || ref.Kind == "tool_observation" && ref.ToolName == "read_file" && ref.State == "completed" {
			refs = append(refs, ref.ID)
		}
	}
	return []harness.SkillExperienceCandidate{{Kind: "proven_recipe", Goal: "Inspect full structured source", Applicability: "Project JSON input", Resolution: "Read complete source and verify fields", Steps: []string{"Read complete text"}, Verification: "Complete local receipt", Outcome: "observed_execution", References: refs}}, nil
}

type sdkExperienceMatcher struct{ calls atomic.Int32 }

func (e *sdkExperienceMatcher) Identity() string { return "sdk-match-v1" }
func (e *sdkExperienceMatcher) Match(ctx context.Context, input harness.SkillExperienceMatchInput) (harness.SkillExperienceMatchDecision, error) {
	if err := sdkMatchingCall(ctx, "skill_match"); err != nil {
		return harness.SkillExperienceMatchDecision{}, err
	}
	e.calls.Add(1)
	if len(input.Skills) == 0 {
		return harness.SkillExperienceMatchDecision{Relation: "new_capability", Reason: "No authorized skill exists"}, nil
	}
	return harness.SkillExperienceMatchDecision{Relation: "body_gap", SkillID: input.Skills[0].ID, Reason: "Missing full structured source instruction"}, nil
}

func sdkMatchingCall(ctx context.Context, stage string) error {
	b, ok := skillmaintenance.BrokerFromContext(ctx)
	if !ok {
		return harness.ErrSkillValidation
	}
	r, err := b.Reserve(ctx, skillmaintenance.ModelCall{Stage: stage, ModelIdentity: strings.Repeat("c", 64), InputDigest: strings.Repeat("d", 64), InputTokens: 100, MaxOutputTokens: 100})
	if err != nil {
		return err
	}
	return b.Settle(ctx, r, skillmaintenance.Usage{InputTokens: 10, OutputTokens: 5, Known: true})
}

func TestSkillLearningMatchingSDKLifecycleSharedDispatcherAndBudget(t *testing.T) {
	for _, mode := range []string{"learning-only", "generation-shared", "high-usage", "tools-denied"} {
		t.Run(mode, func(t *testing.T) {
			workspace, cfg := skillFixture(t)
			extractor, consolidator, matcher := &sdkMatchingExtractor{}, &sdkExperienceConsolidator{}, &sdkExperienceMatcher{}
			budget := harness.SkillMaintenancePolicy{MaxJobSeconds: 60, Workers: 1}
			cfg.SkillLearning = &harness.SkillLearningOptions{Idle: time.Second, Policy: budget, Consolidation: &harness.SkillGenerationModelConfig{}, Matching: &harness.SkillGenerationModelConfig{}}
			if mode == "tools-denied" {
				cfg.ToolPolicy.Denylist = []string{"skill", "read_skill_file"}
			}
			cfg.SkillExperienceExtractor, cfg.SkillExperienceConsolidator, cfg.SkillExperienceMatcher = extractor, consolidator, matcher
			cfg.Skills.Install = []harness.SkillInstall{{SourceID: "project", Directory: "research", Enabled: true}}
			cfg.Engine = engineFunc(func(ctx context.Context, req harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
				for _, kind := range []string{"tool_start", "tool_execute", "tool_end"} {
					event := harness.RunEvent{SessionID: req.Session.ID, RunID: req.RunID, Kind: kind, ToolName: "read_file", ToolCallID: "read-full-json", Status: "pending"}
					if kind == "tool_start" {
						event.Arguments = []byte(`{"path":"input.json"}`)
					} else if kind == "tool_execute" {
						event.Status = "in_progress"
					} else {
						event.Status, event.Content = "completed", []harness.Content{{Type: "text", Text: `{"verified":true}`}}
					}
					if err := emit(ctx, event); err != nil {
						return harness.RunResult{}, err
					}
				}
				return harness.RunResult{StopReason: "end_turn"}, nil
			})
			if mode == "generation-shared" {
				route := harness.ModelRoute{Provider: "openai", Model: "fixture", BaseURL: "http://127.0.0.1:1", APIKey: "fixture-not-used"}
				var err error
				cfg.SkillValidator, err = NewSkillModelValidator(context.Background(), harness.SkillModelReviewConfig{Moderation: route, Evaluation: route})
				if err != nil {
					t.Fatal(err)
				}
				cfg.SkillGeneration = &harness.SkillGenerationOptions{Model: harness.SkillGenerationModelConfig{Route: route}, Policy: budget, Sources: []string{"project"}}
			}
			// Opening the store and running all three stages can be slow under -race.
			// Bound the whole scenario by the configured job budget.
			ctx, cancel := context.WithTimeout(t.Context(), time.Duration(budget.MaxJobSeconds)*time.Second)
			defer cancel()
			c, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if mode == "high-usage" {
				if _, err = c.store.DB().Exec(`INSERT INTO df_skill_maintenance_days(day,model_calls,actual_tokens) VALUES(?,1000000,1000000000)`, time.Now().UTC().Format("2006-01-02")); err != nil {
					t.Fatal(err)
				}
			}
			x, err := c.NewSession(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.Run(ctx, x.ID, []harness.Content{{Type: "text", Text: "Inspect full JSON source"}}, nil, nil); err != nil {
				t.Fatal(err)
			}
			var jobState, jobCode string
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for {
				err = c.store.DB().QueryRowContext(ctx, `SELECT j.state,j.error_code FROM df_learning_matches m JOIN df_skill_maintenance_jobs j ON j.id=m.job_id WHERE m.session_id=?`, x.ID).Scan(&jobState, &jobCode)
				if err != nil && err != sql.ErrNoRows {
					t.Fatal("query matching job", err)
				}
				if jobState == "completed" {
					break
				}
				if jobState == "failed" {
					t.Fatal("matching job failed", jobCode)
				}
				select {
				case <-ctx.Done():
					t.Fatal("waiting for matching job", jobState, jobCode, ctx.Err())
				case <-tick.C:
				}
			}
			page, err := c.SkillExperienceMatches(ctx, x.ID, "", 10)
			want, wantCalls := 1, int32(1)
			if err != nil || len(page.Matches) != want || matcher.calls.Load() != wantCalls || extractor.calls.Load() != 1 || consolidator.calls.Load() != 1 {
				var pending string
				_ = c.store.DB().QueryRow(`SELECT group_concat(state||':'||reason) FROM df_learning_match_inputs`).Scan(&pending)
				t.Fatal("matching pipeline did not finish", page, jobState, jobCode, pending, err)
			}
			if mode == "tools-denied" && page.Matches[0].Target != nil {
				t.Fatal("tool policy denial still exposed a skill", page)
			}
			if mode != "tools-denied" {
				m := page.Matches[0]
				if m.Target == nil || m.Target.SourceID != "project" || m.Target.Name != "research" || len(m.ActualReads) != 0 || m.SourceState != "not_revalidated" {
					t.Fatal("host-fixed identity or read attribution lost", m)
				}
			}
			if _, err = skillManagementCall(t, c, map[string]any{"operation": "skill.learning.matches", "session_id": x.ID, "limit": 10}); err != nil {
				t.Fatal(err)
			}
			if _, err = skillManagementCall(t, c, map[string]any{"operation": "skill.learning.matches", "session_id": x.ID, "target_source": "foreign"}); err == nil {
				t.Fatal("management match query accepted target authority")
			}
			var generated, calls int
			if err = c.store.DB().QueryRow(`SELECT count(*) FROM df_skill_maintenance_jobs WHERE owner_kind='skill'`).Scan(&generated); err != nil || generated != 0 {
				t.Fatal("matching created skill jobs", generated, err)
			}
			if err = c.store.DB().QueryRow(`SELECT count(*) FROM df_skill_maintenance_calls`).Scan(&calls); err != nil || calls != 2+int(wantCalls) {
				t.Fatal("shared producer accounting incorrect", calls, err)
			}
			if mode == "high-usage" {
				var dailyCalls, tokens int64
				if err = c.store.DB().QueryRow(`SELECT SUM(model_calls),SUM(actual_tokens) FROM df_skill_maintenance_days`).Scan(&dailyCalls, &tokens); err != nil || dailyCalls != 1000003 || tokens != 1000000045 {
					t.Fatal("large usage must remain telemetry while every learning stage completes", dailyCalls, tokens, err)
				}
			}
			if _, err = c.SetSkillLearningControl(ctx, x.ID, harness.SkillLearningControlRequest{ExpectedEpoch: 1}); err != nil {
				t.Fatal(err)
			}
			page, err = c.SkillExperienceMatches(ctx, x.ID, "", 10)
			if err != nil || len(page.Matches) != 0 {
				t.Fatal("opt-out retained matching text", page, err)
			}
		})
	}
}

func TestSkillLearningMatchingSDKRejectsAdapterWithoutOptIn(t *testing.T) {
	cfg := Config{DataDir: t.TempDir(), SkillExperienceMatcher: &sdkExperienceMatcher{}}
	if c, err := Open(context.Background(), cfg); err == nil {
		_ = c.Close()
		t.Fatal("matcher activated paid work without opt-in")
	}
}
