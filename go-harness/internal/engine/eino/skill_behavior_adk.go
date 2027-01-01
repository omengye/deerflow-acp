package eino

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/hosttools"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/skillbehavior"
	"github.com/omengye/deerflow-acp/go-harness/internal/skillmaintenance"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/adk/v2/platform"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

// An evaluation owns one isolated Runner, fixture directory and receipt
// broker. The provider configuration is immutable across concurrent cases.
type behaviorCase struct {
	model.LLM
	cfg       harness.SkillBehaviorModelConfig
	broker    *behaviorBroker
	trace     behaviorTrace
	workspace *behaviorWorkspace // nil for metadata-only selection
	seen      map[string]bool
	answer    *model.LLMResponse
	code      string
	failure   error
}

var errBehaviorStop = errors.New("behavior case stopped")

// GenerateContent meters exactly one ADK model call. Hold the final response
// until accounting commits. ADK owns the next tool and model dispatch.
func (b *behaviorCase) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if b.code != "" || b.failure != nil {
			yield(nil, errBehaviorStop)
			return
		}
		payload, err := json.Marshal(req)
		if err != nil || len(payload) > b.cfg.MaxInputBytes {
			b.code = "output_limit"
			yield(nil, errBehaviorStop)
			return
		}
		var final *model.LLMResponse
		var stopped bool
		err = accountSkillCall(ctx, b.broker, b.cfg.Route, "behavior", payload, b.cfg.MaxOutputTokens, func() (*harness.Usage, error) {
			for r, callErr := range b.LLM.GenerateContent(ctx, req, stream) {
				if callErr != nil {
					if errors.Is(callErr, openaimodel.ErrNoTextOrToolContent) {
						b.code = "invalid_model_response"
						return nil, nil
					}
					return nil, callErr
				}
				if r == nil {
					continue
				}
				if r.Partial {
					if !yield(r, nil) {
						stopped = true
						return nil, context.Canceled
					}
					continue
				}
				if final != nil {
					return nil, harness.ErrModelResponseInvalid
				}
				final = r
			}
			if final == nil || !final.TurnComplete || final.Interrupted || final.ErrorCode != "" {
				return nil, harness.ErrModelResponseInvalid
			}
			u := final.UsageMetadata
			if u == nil {
				return nil, nil
			}
			return &harness.Usage{InputTokens: int64(u.PromptTokenCount), OutputTokens: int64(u.CandidatesTokenCount) + int64(u.ThoughtsTokenCount), TotalTokens: int64(u.TotalTokenCount)}, nil
		})
		if err != nil {
			b.failure = err
			if !stopped {
				yield(nil, err)
			}
			return
		}
		if b.code != "" {
			yield(nil, errBehaviorStop)
			return
		}
		// The SDK can assign missing call IDs during agent dispatch. Selection
		// must reject those, and reject collisions before any tool effect.
		calls := slices.Collect(final.FunctionCalls())
		if b.workspace == nil && len(calls) > 1 {
			b.code = "invalid_model_response"
		} else if len(calls) > b.cfg.MaxToolCalls {
			b.code = "tool_limit"
		}
		for _, fc := range calls {
			if fc.ID == "" || !skillbehavior.Text(fc.ID, 256) || b.seen[fc.ID] {
				b.code = "duplicate_tool_call"
				if b.workspace == nil {
					b.code = "invalid_model_response"
				}
			}
			b.seen[fc.ID] = true
		}
		if b.code != "" {
			yield(nil, errBehaviorStop)
			return
		}
		yield(final, nil)
	}
}

func behaviorText(r *model.LLMResponse) string {
	var text strings.Builder
	for _, p := range r.Content.Parts {
		if p != nil && !p.Thought {
			text.WriteString(p.Text)
		}
	}
	return text.String()
}

func (b *behaviorCase) observe(_ agent.Context, r *model.LLMResponse, err error) (*model.LLMResponse, error) {
	if err != nil || r == nil || r.Partial {
		return nil, err
	}
	b.trace.add(r.Content)
	if r.FinishReason != genai.FinishReasonStop || r.Content == nil || r.Content.Role != genai.RoleModel || !skillbehavior.Text(behaviorText(r), 65536) {
		b.code = "invalid_model_response"
		return nil, errBehaviorStop
	}
	if b.workspace == nil {
		b.answer = r
		return nil, errBehaviorStop
	}
	calls := slices.Collect(r.FunctionCalls())
	if len(calls) == 0 {
		if strings.TrimSpace(behaviorText(r)) == "" {
			b.code = "invalid_model_response"
			return nil, errBehaviorStop
		}
		b.answer = r
		return nil, nil
	}
	if b.broker.result.ToolCalls+int64(len(calls)) > int64(b.cfg.MaxToolCalls) {
		b.code = "tool_limit"
		return nil, errBehaviorStop
	}
	for _, fc := range calls {
		fixture, ok := b.workspace.fixtures[fc.Name]
		if !ok && !skillbehavior.Builtin(fc.Name) || fc.Name == "run_script" && !skillbehavior.HasScripts(b.workspace.files) {
			b.code = "unknown_tool"
			return nil, errBehaviorStop
		}
		parameters := fixture.Parameters
		if !ok {
			parameters = builtinBehaviorParameters(fc.Name)
		}
		raw, _ := json.Marshal(fc.Args)
		if _, err = skillbehavior.Arguments(raw, parameters); err != nil {
			b.code = "invalid_tool_arguments"
			return nil, errBehaviorStop
		}
	}
	return nil, nil
}

func (b *behaviorCase) invoke(ctx agent.Context, name string, args map[string]any) (map[string]any, error) {
	if b.code != "" || b.failure != nil {
		return nil, errBehaviorStop
	}
	data, err := json.Marshal(args)
	if err != nil || b.workspace == nil || !b.seen[ctx.FunctionCallID()] {
		b.code = "invalid_tool_arguments"
		return nil, errBehaviorStop
	}
	b.broker.result.ToolCalls++
	output, code := b.workspace.invoke(ctx, name, string(data))
	b.trace.add([]any{ctx.FunctionCallID(), name, string(data), output, code})
	if code != "" {
		b.code = code
		if code == "blocked_runtime" {
			b.failure = skillmaintenance.ErrBlockedRuntime
		}
		return nil, errBehaviorStop
	}
	return map[string]any{"result": output}, nil
}

func (e *skillBehaviorEvaluator) runCase(ctx context.Context, b *behaviorCase, prompt, instruction string, catalog []harness.SkillBehaviorTriggerSkill) error {
	cfg := e.base
	b.LLM, b.cfg, b.seen = cfg.Model, e.config, map[string]bool{}
	cfg.Model = b
	cfg.GenerateContentConfig = &genai.GenerateContentConfig{MaxOutputTokens: int32(e.config.MaxOutputTokens)}
	cfg.InstructionProvider = func(agent.ReadonlyContext) (string, error) { return instruction, nil }
	cfg.AfterModelCallbacks = append(slices.Clone(cfg.AfterModelCallbacks), b.observe)
	if b.workspace == nil {
		set, err := hosttools.SkillSelection(ctx, catalog)
		if err != nil {
			return err
		}
		cfg.Toolsets = []tool.Toolset{set}
	} else {
		for _, info := range b.workspace.infos() {
			fn, err := functiontool.New(functiontool.Config{Name: info.Name, Description: info.Description, InputSchema: info.InputSchema}, func(ctx agent.Context, args map[string]any) (map[string]any, error) {
				return b.invoke(ctx, info.Name, args)
			})
			if err != nil {
				return err
			}
			cfg.Tools = append(cfg.Tools, fn)
		}
	}
	root, err := llmagent.New(cfg)
	if err != nil {
		return err
	}
	const app, user = "skill_behavior", "fixture"
	id := rand.Text()
	svc := session.InMemoryService()
	if _, err = svc.Create(ctx, &session.CreateRequest{AppName: app, UserID: user, SessionID: id}); err != nil {
		return err
	}
	r, err := runner.New(runner.Config{AppName: app, Agent: root, SessionService: svc})
	if err != nil {
		return err
	}
	// Fixture exchanges and file updates are ordered. Use ADK's execution
	// policy to run each parallel tool batch in declaration order.
	ctx = platform.WithTaskRunner(ctx, func(c context.Context, tasks []func(context.Context)) {
		for _, task := range tasks {
			task(c)
		}
	})
	for _, runErr := range r.Run(ctx, user, id, genai.NewContentFromText(prompt, genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: b.cfg.MaxModelCalls}) {
		if runErr != nil {
			err = runErr
			break
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if b.failure != nil {
		return b.failure
	}
	if b.code != "" {
		return nil
	}
	if errors.Is(err, agent.ErrLLMCallsLimitExceeded) {
		b.code = "model_limit"
		return nil
	}
	if errors.Is(err, provider.ErrInvalidToolCall) {
		b.code = "invalid_tool_arguments"
		return nil
	}
	if err != nil && !(b.workspace == nil && b.answer != nil && errors.Is(err, errBehaviorStop)) {
		return err
	}
	if b.answer == nil {
		b.code = "invalid_model_response"
	}
	return nil
}
