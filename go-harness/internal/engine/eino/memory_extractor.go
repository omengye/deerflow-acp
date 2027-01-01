package eino

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
)

type MemoryExtractor struct {
	chat     *provider.Text
	identity string
}

type MemoryRequest struct {
	input       provider.TextRequest
	Digest      string
	InputTokens int64
}

// Provider retries are disabled. The worker must reserve and dispatch every
// request, and durably save its response/usage before closing the attempt.
func NewMemoryExtractor(ctx context.Context, cfg Config) (*MemoryExtractor, error) {
	route := harness.ModelRoute{ProviderOwnsKey: cfg.ProviderOwnsKey, Provider: cfg.Provider, API: cfg.API, Model: cfg.Model, APIKey: cfg.APIKey, BaseURL: cfg.BaseURL, OutputTokenParameter: cfg.OutputTokenParameter, Network: cfg.Network}
	if ref := auxiliaryReference(cfg.AuxiliaryModel, "memory"); ref != "" && ref != cfg.Model {
		if r, ok := cfg.ModelRoutes[ref]; ok {
			if !r.Network.Proxy.Enabled && r.Network.Proxy.URL == "" {
				r.Network = cfg.Network
			}
			route = r
		} else if cfg.ModelRoutes == nil {
			for _, choice := range cfg.Models {
				if choice.Value == ref {
					route.Model = ref
					break
				}
			}
		}
	}
	chat, err := provider.NewText(ctx, route)
	if err != nil {
		return nil, err
	}
	return &MemoryExtractor{chat: chat, identity: route.Provider + "/" + string(route.API) + "/" + route.Model + "/" + route.BaseURL}, nil
}

func (e *MemoryExtractor) Prepare(instruction, input string) (MemoryRequest, error) {
	req := MemoryRequest{input: provider.TextRequest{System: instruction, User: input}}
	raw, err := req.input.AccountingInput()
	if err != nil {
		return req, err
	}
	req.Digest = fmt.Sprintf("%x", sha256.Sum256(append([]byte(e.identity+"\x00"), raw...)))
	// Existing reservations include two message envelopes and an empty
	// tool list. Keep those units identical when resuming a queued job.
	req.InputTokens = budget.EstimatedTextTokens(raw) + budget.EstimatedTextTokens([]byte("null")) + 2*8
	return req, nil
}

func (e *MemoryExtractor) Stream(ctx context.Context, req MemoryRequest, outputCap int) memory.JobResponse {
	req.input.MaxOutputTokens = outputCap
	answer, err := e.chat.Generate(ctx, req.input)
	if err != nil {
		return memory.JobResponse{ErrorCode: "model_request_failed"}
	}
	// The official connector drains the complete stream, including the
	// trailing usage. Consume its final snapshot exactly once.
	var out memoryOutput
	out.observe(answer)
	return out.finish()
}

type memoryOutput struct {
	result                    memory.JobResponse
	known, terminal, oversize bool
}

func (out *memoryOutput) observe(part provider.TextResult) {
	if out.result.ErrorCode != "" {
		return
	}
	if len(out.result.Raw)+len(part.Text) > 16384 {
		out.oversize = true
	} else if !out.oversize {
		out.result.Raw += part.Text
	}
	if part.Finish != "" {
		out.terminal = true
	}
	if u := part.Usage; u != nil {
		if u.InputTokens < 0 || u.OutputTokens < 0 || u.TotalTokens < 0 {
			out.result.ErrorCode = "invalid_usage"
			return
		}
		out.known = out.known || out.terminal
		current := &out.result.Usage
		current.InputTokens = max(current.InputTokens, u.InputTokens)
		current.OutputTokens = max(current.OutputTokens, u.OutputTokens)
		current.TotalTokens = max(current.TotalTokens, u.TotalTokens)
	}
}

func (out *memoryOutput) finish() memory.JobResponse {
	result := out.result
	if result.ErrorCode != "" {
		return result
	}
	result.Complete = out.known && out.terminal
	switch {
	case !out.terminal:
		result.ErrorCode = "stream_incomplete"
	case !out.known:
		result.ErrorCode = "usage_missing"
	case out.oversize:
		result.ErrorCode = "response_too_large"
	}
	return result
}
