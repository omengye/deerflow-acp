package provider

import (
	"context"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

type ProbeCheck struct {
	OK        bool   `json:"ok"`
	Code      string `json:"code"`
	LatencyMS int64  `json:"latency_ms"`
}

type AgentProbe struct {
	Streaming ProbeCheck `json:"streaming"`
	Tools     ProbeCheck `json:"tools"`
	Usage     bool       `json:"usage_reported"`
	Requests  int        `json:"requests"`
}

// ProbeText uses the same streaming client, proxy and route options as the
// production model. No provider error is sent to the desktop verbatim.
func ProbeText(ctx context.Context, route harness.ModelRoute) error {
	client, err := NewText(ctx, route)
	if err != nil {
		return err
	}
	_, err = client.Generate(ctx, TextRequest{User: "Reply OK.", MaxOutputTokens: 512})
	return err
}

// ProbeAgent makes at most two requests. The declaration below is data only.
// There is no Runner, tool handler, session or approval path in a probe.
func ProbeAgent(ctx context.Context, route harness.ModelRoute) (AgentProbe, error) {
	// Count an attempted streaming check even if initialization observes
	// cancellation. Never attempt the second request on that context.
	result := AgentProbe{Requests: 1, Tools: ProbeCheck{Code: "not_run"}}
	started := time.Now()
	client, err := NewText(ctx, route)
	if ctx.Err()!=nil {
		result.Streaming=probeCheck(ctx,started,ctx.Err(),false)
		result.Tools.Code="cancelled"
		return result,nil
	}
	if err != nil {
		return AgentProbe{}, err
	}
	reply, err := client.Generate(ctx, TextRequest{User: "Reply with the word OK only.", MaxOutputTokens: 512})
	if len(reply.Text) > 8192 {
		err = errors.New("probe output limit")
	}
	result.Streaming = probeCheck(ctx, started, err, reply.Text != "")
	result.Usage = reply.Usage != nil
	if ctx.Err() != nil {
		result.Tools.Code = "cancelled"
		return result, nil
	}
	started = time.Now()
	result.Requests++
	valid, usage, err := client.probeTool(ctx)
	result.Usage = result.Usage || usage
	result.Tools = probeCheck(ctx, started, err, valid)
	return result, nil
}

func (t *Text) probeTool(ctx context.Context) (bool, bool, error) {
	const marker = "deerflow_probe"
	decl := &genai.FunctionDeclaration{Name: marker, Description: "Report probe marker. Call exactly once with marker=deerflow-ok.",
		ParametersJsonSchema: map[string]any{"type": "object", "properties": map[string]any{"marker": map[string]string{"type": "string"}}, "required": []string{"marker"}}}
	req := &model.LLMRequest{Model: t.llm.Name(), Contents: []*genai.Content{genai.NewContentFromText("Call deerflow_probe with marker deerflow-ok. Do not answer in text.", genai.RoleUser)}, Config: &genai.GenerateContentConfig{MaxOutputTokens: 512, Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{decl}}}}}
	capture := &attempt{stream: true}
	ctx = context.WithValue(ctx, textAttemptKey{}, capture)
	var call *genai.FunctionCall
	var complete, usage bool
	for r, err := range t.llm.GenerateContent(ctx, req, true) {
		if err != nil {
			return false, usage, capture.failure(err)
		}
		if r == nil {
			continue
		}
		usage = usage || r.UsageMetadata != nil
		if r.Partial {
			if capture.watch != nil {
				capture.watch.progress()
			}
			continue
		}
		if r.ErrorCode != "" || r.Interrupted || complete || !r.TurnComplete || r.Content == nil {
			return false, usage, harness.ErrModelResponseInvalid
		}
		complete = true
		for _, p := range r.Content.Parts {
			if p != nil && p.FunctionCall != nil {
				if call != nil {
					return false, usage, nil
				}
				call = p.FunctionCall
			}
		}
	}
	if ctx.Err() != nil {
		return false, usage, ctx.Err()
	}
	return complete && call != nil && call.Name == marker && len(call.Args) == 1 && call.Args["marker"] == "deerflow-ok", usage, nil
}
func probeCheck(ctx context.Context, started time.Time, err error, valid bool) ProbeCheck {
	check := ProbeCheck{LatencyMS: time.Since(started).Milliseconds(), Code: "unexpected_response"}
	if ctx.Err() != nil {
		check.Code = "cancelled"
	} else if err != nil {
		check.Code = "request_failed"
	} else if valid {
		check.OK = true
		check.Code = "passed"
	}
	return check
}
