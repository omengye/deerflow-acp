package guard

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/progress"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// Inspect ADK's ordered, completed function responses before reserving another
// model call. Parallel tool completion order is not the model's input order.
// A resumed attempt keeps the warning and applies only new observations.
func (g *Guard) checkProgress(ctx context.Context, req *model.LLMRequest) error {
	s := &g.progress
	start := 0
	for i := len(req.Contents) - 1; i >= 0; i-- {
		msg := req.Contents[i]
		if msg == nil || msg.Role != genai.RoleUser {
			continue
		}
		var text strings.Builder
		response := false
		for _, part := range msg.Parts {
			if part == nil {
				continue
			}
			if part.FunctionResponse != nil {
				response = true
				break
			}
			text.WriteString(part.Text)
		}
		if !response && text.Len() != 0 {
			start = i + 1
			s.Request(text.String())
			break
		}
	}
	calls := make(map[string]*genai.FunctionCall)
	var results []*genai.FunctionResponse
	for _, msg := range req.Contents[start:] {
		if msg == nil {
			continue
		}
		for _, part := range msg.Parts {
			if part == nil {
				continue
			}
			if fc := part.FunctionCall; fc != nil && fc.ID != "" {
				calls[fc.ID] = fc
			}
			if fr := part.FunctionResponse; fr != nil && fr.ID != "" {
				if fr.ID == s.Last {
					results = nil
					continue
				}
				results = append(results, fr)
			}
		}
	}
	if len(results) == 0 {
		return nil
	}
	for _, fr := range results {
		fc := calls[fr.ID]
		if fc == nil || fc.Name != fr.Name {
			continue
		}
		args, err := json.Marshal(fc.Args)
		if err != nil {
			return err
		}
		content, plain := fr.Response["result"].(string)
		_, failed := fr.Response["error"]
		if !plain || len(fr.Response) != 1 {
			raw, err := json.Marshal(fr.Response)
			if err != nil {
				return err
			}
			content = string(raw)
		}
		s.Observe(fr.ID, fr.Name, string(args), content, true, failed)
	}
	if progress.ShouldStop(*s) {
		err := &progress.Stalled{}
		return errors.Join(err, g.cfg.Emit(ctx, harness.RunEvent{Kind: "no_progress", SessionID: g.cfg.SessionID, RunID: g.cfg.RunID, Text: "\n\n" + err.Error()}))
	}
	s.Warned = s.Warning != ""
	if s.Warned {
		req.Contents = append(req.Contents, genai.NewContentFromText(s.Warning, genai.RoleUser))
	}
	return nil
}

// Progress is read only after Runner has finished. No tool output or raw
// arguments are stored. Before the first observation there is nothing to save.
func (g *Guard) Progress() *progress.State {
	if g.progress.Last == "" {
		return nil
	}
	return &g.progress
}
