package eino

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/skillbehavior"
	"github.com/omengye/deerflow-acp/go-harness/internal/skillmaintenance"
)

func (e *skillBehaviorEvaluator) evaluateTrigger(ctx context.Context, broker skillmaintenance.Broker, in harness.SkillBehaviorInput) (result harness.SkillBehaviorResult, err error) {
	started := time.Now()
	trace := behaviorTrace{sha256.New()}
	result = harness.SkillBehaviorResult{CaseID: in.CaseID, Variant: in.Variant, Version: in.Version, Repetition: in.Repetition, StopReason: "failed", ErrorCode: "invalid_input", OutputDigest: skillbehavior.Hash(nil), TraceDigest: skillbehavior.Hash(nil), Checks: []harness.SkillBehaviorCheck{{ID: in.Case.Assertions[0].ID, ActualDigest: skillbehavior.Hash(nil)}}}
	defer func() {
		result.TraceDigest = fmt.Sprintf("%x", trace.Sum(nil))
		result.ElapsedMillis = time.Since(started).Milliseconds()
	}()
	catalog, digest, err := skillbehavior.SelectionCatalog(in)
	if err != nil {
		return result, err
	}

	binding, _ := json.Marshal([]any{e.identity, in.EvaluationID, in.CaseID, in.Variant, in.Version, in.Repetition, in.SkillName, in.Case, digest})
	measured := &behaviorBroker{inner: broker, result: &result, binding: skillbehavior.Hash(binding), calls: map[string]skillmaintenance.ModelCall{}}
	defer func() { result.UsageEstimated = result.UsageEstimated || len(measured.calls) != 0 }()
	sample := &behaviorCase{broker: measured, trace: trace}
	if err = e.runCase(ctx, sample, in.Case.Prompt, "Complete the user's task using only the available skill catalog. Do not invent tools or external effects.", catalog); err != nil {
		result.ErrorCode = behaviorErrorCode(err)
		return result, skillMaintenanceFailure(err)
	}
	if sample.code != "" {
		result.ErrorCode = sample.code
		return result, nil
	}
	calls := slices.Collect(sample.answer.FunctionCalls())
	if len(calls) == 0 && strings.TrimSpace(behaviorText(sample.answer)) == "" {
		result.ErrorCode = "invalid_model_response"
		return result, nil
	}
	selected := ""
	if len(calls) == 1 {
		call := calls[0]
		if call.Name != "skill" {
			result.ErrorCode = "unknown_tool"
			return result, nil
		}
		raw, _ := json.Marshal(call.Args)
		args, err := skillbehavior.Arguments(raw, map[string]harness.SkillBehaviorParameter{"skill": {Type: "string", Required: true}, "args": {Type: "string"}})
		if err != nil {
			result.ErrorCode = "invalid_tool_arguments"
			return result, nil
		}
		var values struct{ Skill string }
		_ = json.Unmarshal(args, &values)
		for _, sk := range catalog {
			if sk.Name == values.Skill {
				selected = sk.Name
			}
		}
		if selected == "" {
			result.ErrorCode = "invalid_tool_arguments"
			return result, nil
		}
	}
	result.Selection = &harness.SkillBehaviorSelection{RuleVersion: skillbehavior.SelectionRuleVersion, TargetName: in.SkillName, SelectedName: selected, CatalogDigest: digest}
	result.Checks[0] = skillbehavior.SelectionCheck(in.Case.Assertions[0], *result.Selection)
	result.OutputDigest = result.Checks[0].ActualDigest
	result.StopReason, result.ErrorCode, result.Passed = "completed", "", result.Checks[0].Passed
	if !result.Passed {
		result.ErrorCode = "assertion_failed"
	}
	return result, nil
}
