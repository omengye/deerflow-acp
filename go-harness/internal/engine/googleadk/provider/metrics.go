package provider

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/circuitbreaker"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// Metrics belongs to a single host attempt, shared by its agent and the
// admission plugin. A retry must first settle the original operation and
// acquire a fresh allowance from the host ledger.
type Metrics struct {
	Window            int
	Threshold         int64
	Breaker           *circuitbreaker.Registry
	CircuitKey, Model string
	Retry             func(context.Context, int, int, int, time.Duration) (int, error)
	Failure           func(error)
	// CanceledBeforeResponse is evidence for a draining background worker.
	// Never infer it from a missing model event or an incomplete SSE stream.
	CanceledBeforeResponse func(invocation string)
	ObserveWindow          func(context.Context, int64, bool)
	// WireArguments receives only a successfully checked complete batch.
	// It is an attempt-local transport hook, never an observation or log.
	WireArguments func(invocation, author, id, name, raw string)
	// SealSecrets seals secret_manage values inside GenerateContent before
	// yielding the LLMResponse to ADK so raw secrets never enter OTel spans.
	SealSecrets func(*model.LLMResponse) error
	// ADK runs the admission plugin before the agent's AfterModel callback.
	// Compare pre- and post-seal digests without retaining the secret.
	SealedArguments func(id string, before, after [32]byte) bool
	// ImageGeneration enables the Responses built-in image_generation tool
	// when the active model route supports it.
	ImageGeneration bool
}

func (m *Metrics) RecordWindow(ctx context.Context, r budget.Reservation, u harness.Usage, err error) {
	if m == nil || m.ObserveWindow == nil {
		return
	}
	if err == nil && !u.Estimated && u.InputTokens > 0 {
		m.ObserveWindow(ctx, u.InputTokens, true)
		return
	}
	var failure *httpFailure
	if !errors.As(err, &failure) || !errors.Is(failure, harness.ErrContextLimit) {
		return
	}
	n := failure.window
	if n == 0 && r.InputTokens >= 32000 && r.InputTokens <= 16_000_000 {
		n = r.InputTokens
	}
	if n > 0 {
		m.ObserveWindow(ctx, n, false)
	}
}

// Observation stores operational counters only. It is protected by the
// admission plugin's model lock. No transcript is retained for diagnostics.
type Observation struct {
	started, first time.Time
	attempt        int
	breakdown      *harness.ContextBreakdown
}

func (o *Observation) Start(req *model.LLMRequest, isMCP func(string) bool) {
	*o = Observation{attempt: 1, breakdown: contextBreakdown(req, isMCP), started: time.Now()}
}

func (o *Observation) Restart() {
	o.started = time.Now()
	o.first = time.Time{}
	o.attempt++
}

func (o *Observation) Progress(resp *model.LLMResponse) {
	if resp == nil || resp.Content == nil || !o.first.IsZero() {
		return
	}
	for _, p := range resp.Content.Parts {
		if p != nil && (p.Text != "" || p.FunctionCall != nil || p.InlineData != nil) {
			o.first = time.Now()
			return
		}
	}
}

func stopReason(err error) string {
	var stop harness.ModelStreamStop
	switch {
	case err == nil:
		return "completed"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.As(err, &stop):
		return string(stop)
	case errors.Is(err, harness.ErrModelRateLimited):
		return "rate_limited"
	case errors.Is(err, harness.ErrModelUnavailable):
		return "unavailable"
	case errors.Is(err, harness.ErrModelResponseInvalid):
		return "invalid_response"
	default:
		return "failed"
	}
}

func (o *Observation) Finish(m *Metrics, grant budget.Reservation, u harness.Usage, resp *model.LLMResponse, err error) []harness.RunEvent {
	if m == nil || o.started.IsZero() {
		return nil
	}
	t := &harness.ModelTiming{StartedAt: o.started, DurationMS: time.Since(o.started).Milliseconds(), RequestAttempt: o.attempt, RootBudgetID: grant.Scope.RootBudgetID, AttemptID: grant.Scope.AttemptID,
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, Estimated: u.Estimated}
	if !o.first.IsZero() {
		ms := o.first.Sub(o.started).Milliseconds()
		t.FirstTokenMS = &ms
	}
	if !u.Estimated && u.InputTokens > 0 && u.CachedTokens >= 0 && u.CachedTokens <= u.InputTokens {
		cached := u.CachedTokens
		uncached := u.InputTokens - cached
		ratio := float64(cached) / float64(u.InputTokens)
		t.CachedTokens = &cached
		t.UncachedTokens = &uncached
		t.CacheHitRatio = &ratio
	}
	if resp != nil {
		switch resp.FinishReason {
		case genai.FinishReasonStop:
			t.FinishReason = "stop"
			for range resp.FunctionCalls() {
				t.FinishReason = "tool_calls"
				break
			}
		case genai.FinishReasonMaxTokens:
			t.FinishReason = "length"
		case genai.FinishReasonSafety:
			t.FinishReason = "content_filter"
		}
		if err == nil && (resp.Interrupted || resp.ErrorCode != "" || resp.FinishReason == "" || resp.FinishReason == genai.FinishReasonUnspecified) {
			err = harness.ErrModelResponseInvalid
		}
	}
	t.StopReason = stopReason(err)
	status := "completed"
	if err != nil {
		status = "failed"
	}
	result := []harness.RunEvent{{Kind: "model_timing", Status: status, Timing: t}}
	if m.Window > 0 && err == nil && u.InputTokens > 0 && !u.Estimated {
		reserve := min(max(0, grant.MaxOutputTokens), m.Window/2) + max(16, m.Window/50)
		result = append(result, harness.RunEvent{Kind: "context_usage", ContextUsage: &harness.ContextUsage{
			Size: int64(m.Window), Used: u.InputTokens + u.OutputTokens, CompactionThreshold: m.Threshold, OutputReserve: int64(reserve), Breakdown: o.breakdown,
		}})
	}
	return result
}

func contextBreakdown(req *model.LLMRequest, isMCP func(string) bool) *harness.ContextBreakdown {
	if req == nil {
		return nil
	}
	var b harness.ContextBreakdown
	estimate := func(v any) int64 { raw, _ := json.Marshal(v); return budget.EstimatedTextTokens(raw) }
	if c := req.Config; c != nil {
		if c.SystemInstruction != nil {
			b.System = estimate(c.SystemInstruction)
			for _, part := range c.SystemInstruction.Parts {
				if part == nil {
					continue
				}
				for _, marker := range []string{"# Skills System", "# Skill 系统"} {
					if start := strings.Index(part.Text, marker); start >= 0 {
						n := min(b.System, budget.EstimatedTextTokens([]byte(part.Text[start:])))
						b.System -= n
						b.Skills += n
						break
					}
				}
			}
		}
		for _, tools := range c.Tools {
			if tools == nil {
				continue
			}
			for _, f := range tools.FunctionDeclarations {
				if f == nil {
					continue
				}
				switch {
				case isMCP != nil && isMCP(f.Name):
					b.MCPToolSchemas += estimate(f)
				case skillTool(f.Name):
					b.Skills += estimate(f)
				default:
					b.ToolSchemas += estimate(f)
				}
			}
		}
	}
	for _, c := range req.Contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p == nil {
				continue
			}
			switch {
			case p.FileData != nil:
				var ref harness.AssetRef
				if json.Unmarshal([]byte(p.FileData.DisplayName), &ref) == nil && ref.Kind == harness.AssetAudio && ref.Size > 0 {
					n := int64(800)
					if ref.MimeType == "audio/wav" {
						n = 3200
					}
					b.Media += 1 + (ref.Size-1)/n
				} else {
					b.Media += 4096
				}
			case p.FunctionResponse != nil && skillTool(p.FunctionResponse.Name), strings.HasPrefix(strings.TrimSpace(p.Text), "<previously_loaded_skill_context>"):
				b.Skills += estimate(p)
			case p.FunctionResponse != nil:
				b.ToolOutputs += estimate(p)
				if raw := p.FunctionResponse.Response["deerflow_tool_images"]; raw != nil {
					var refs []json.RawMessage
					blob, _ := json.Marshal(raw)
					if json.Unmarshal(blob, &refs) == nil {
						b.Media += 4096 * int64(len(refs))
					}
				}
			default:
				b.History += estimate(p)
			}
		}
	}
	return &b
}

func skillTool(name string) bool {
	switch name {
	case "skill", "read_skill_file", "skill_inspect", "list_skills", "load_skill", "load_skill_resource", "use_skill":
		return true
	}
	return false
}
