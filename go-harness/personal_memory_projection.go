package deerflow

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// Revocation changes model input, never the immutable execution contract.
func currentPersonalMemory(ctx context.Context, store *memory.Store, cfg Config, req harness.RunRequest, pinned []memorySnapshot) ([]memorySnapshot, error) {
	current := slices.Clone(pinned)
	for i := range current {
		scope, err := memoryRunScope(cfg, req, current[i].Scope)
		if err != nil {
			return nil, err
		}
		current[i].Facts = make([]memorySnippet, 0, len(pinned[i].Facts))
		for _, snippet := range pinned[i].Facts {
			fact, err := store.Get(ctx, scope, snippet.ID)
			if errors.Is(err, harness.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if fact.Revision == snippet.Revision {
				snippet.Provenance = memory.Provenance(fact)
				current[i].Facts = append(current[i].Facts, snippet)
			}
		}
	}
	return current, nil
}

// Native checkpoints retain their system messages. Project the host's exact
// memory block at the model boundary too, without rewriting native history or
// touching user/tool messages. New facts remain available through memory tools.
type personalMemoryProjection struct {
	store            *memory.Store
	config           Config
	request          harness.RunRequest
	pinned, injected []memorySnapshot
}

// ADKBeforeModel rechecks revisions on every model call, including the next
// step after a memory tool. Only the host instruction is projected. The
// checkpoint and user/tool content are deliberately left untouched.
func (p *personalMemoryProjection) ADKBeforeModel() llmagent.BeforeModelCallback {
	return func(ctx agent.Context, req *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
		if req.Config == nil || req.Config.SystemInstruction == nil {
			return nil, nil
		}
		rewrite, err := p.rewrite(ctx)
		if err != nil {
			return nil, err
		}
		instruction := req.Config.SystemInstruction
		var copy *genai.Content
		for i, part := range instruction.Parts {
			if part == nil || part.Text == "" {
				continue
			}
			updated := rewrite(part.Text)
			if updated == part.Text {
				continue
			}
			if copy == nil {
				value := *instruction
				value.Parts = slices.Clone(instruction.Parts)
				copy = &value
			}
			value := *part
			value.Text = updated
			copy.Parts[i] = &value
		}
		if copy != nil {
			cfg := *req.Config
			cfg.SystemInstruction = copy
			req.Config = &cfg
		}
		return nil, nil
	}
}

func (p *personalMemoryProjection) rewrite(ctx context.Context) (func(string) string, error) {
	current, err := currentPersonalMemory(ctx, p.store, p.config, p.request, p.pinned)
	if err != nil {
		return nil, err
	}
	replacement := memoryBlock(current)
	original, injected := memoryBlock(p.pinned), memoryBlock(p.injected)
	return func(content string) string {
		for _, block := range []string{original, injected} {
			if block != "" && block != replacement {
				content = strings.ReplaceAll(content, block, replacement)
			}
		}
		return content
	}, nil
}
