package host

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/session/compaction"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

const (
	maxCompactionOverflowShrinks = 3
	maxCompactionToolResultBytes = 8 * 1024
	compactionRetryInstruction   = "The previous summary attempt was empty, truncated, or too long. Rewrite a shorter, complete plain-text handoff summary strictly under 1000 tokens and 5000 UTF-8 bytes."
)

func (b *ADKBindings) configureCompaction(c harness.CompactionConfig, m *textCall, summaryWindow int) error {
	c, err := normalizeCompaction(c)
	if err != nil {
		return err
	}
	native, err := compaction.NewLLMSummarizer(compaction.LLMSummarizerConfig{
		Model: summaryModel{tracked: m, contextWindow: summaryWindow}, PromptTemplate: compaction.ConversationHistoryPlaceholder,
		Timeout: time.Minute,
	})
	if err != nil {
		return err
	}
	b.messages = c.ContextMessages
	b.Compaction = &compaction.Config{TokenThreshold: c.ContextTokens, EventRetentionSize: c.KeepRecentMessages, Summarizer: privateSummary{native, m}}
	return b.Compaction.Validate()
}

// CheckHistory applies the optional message-count trigger before each run.
// CompactionInterval counts invocations, not messages, and its sliding window
// can include the most recent work. Instead, ask ADK's tail retention to run
// on the next prompt; ADK alone chooses safe, closed tool groups to summarize.
// The counter is advisory and never edits or filters the persisted events.
func (b *ADKBindings) CheckHistory(ctx context.Context, svc session.Service, app, user, id string) error {
	if b.Compaction == nil {
		return nil
	}
	state, err := svc.Get(ctx, &session.GetRequest{AppName: app, UserID: user, SessionID: id})
	if errors.Is(err, session.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	type call struct{ invocation, id string }
	pending := map[call]bool{}
	var visible []*session.Event
	for event := range state.Session.Events().All() {
		if event == nil || event.Partial || event.Branch != "" || event.IsolationScope != "" {
			continue
		}
		for _, id := range event.LongRunningToolIDs {
			pending[call{event.InvocationID, id}] = true
		}
		if c := event.Content; c != nil {
			for _, p := range c.Parts {
				if p == nil {
					continue
				}
				if f := p.FunctionCall; f != nil && (f.Name == toolconfirmation.FunctionCallName || f.Name == "task") {
					pending[call{event.InvocationID, f.ID}] = true
				}
				if f := p.FunctionResponse; f != nil {
					key := call{event.InvocationID, f.ID}
					if (f.Name == "task_wait" || f.Name == "task") && f.Response["status"] == "pending" {
						pending[key] = true
					} else {
						delete(pending, key)
					}
				}
			}
		}
		if b.messages <= 0 {
			continue
		}
		if rec := event.Actions.Compaction; rec != nil && rec.CompactedContent != nil {
			retained := visible[:0]
			for _, old := range visible {
				if old.Timestamp.Before(rec.StartTimestamp) || old.Timestamp.After(rec.EndTimestamp) || excludedEvent(rec, old) {
					retained = append(retained, old)
				}
			}
			visible = retained
		} else if event.Content == nil || len(event.Content.Parts) == 0 {
			continue
		}
		visible = append(visible, event)
	}
	if len(pending) > 0 {
		// Approval and long-running task receipts need their original calls
		// intact. Keep the configuration so ADK still honors already
		// persisted summaries while resuming the interrupted invocation.
		b.Compaction.Summarizer = deferSummary{}
	} else if b.messages > 0 && len(visible)+1 >= b.messages {
		b.Compaction.TokenThreshold = 1
	}
	return nil
}

type deferSummary struct{}

func (deferSummary) SummarizeEvents(context.Context, []*session.Event) (compaction.SummarizeResult, error) {
	return compaction.SummarizeResult{}, nil
}

func excludedEvent(c *session.EventCompaction, e *session.Event) bool {
	for _, hole := range c.ExcludedEvents {
		if hole.InvocationID == e.InvocationID && hole.Timestamp.Equal(e.Timestamp) {
			return true
		}
	}
	return false
}

// ADK includes thoughts and full tool arguments in the default transcript.
// Pass only user-visible prose, compact non-secret tool call hints, and
// masked structured tool results. Raw secrets, approvals, image metadata and
// private reasoning stay in the original event.
type privateSummary struct {
	native  *compaction.LLMSummarizer
	tracked *textCall
}

func safeCallHints(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	var hints map[string]any
	for _, key := range []string{"path", "file_path", "directory", "pattern", "query", "url", "skill", "subagent_type", "role", "task_id", "description", "action"} {
		v, ok := args[key]
		if !ok {
			continue
		}
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			continue
		}
		if hints == nil {
			hints = make(map[string]any)
		}
		hints[key] = truncateCompactionText(secrets.MaskOutput(s), 256)
	}
	return hints
}

func compactToolResponse(resp map[string]any) string {
	if len(resp) == 0 {
		return ""
	}
	if result, ok := resp["result"].(string); ok && result != "" {
		return truncateCompactionText(secrets.MaskOutput(result), maxCompactionToolResultBytes)
	}
	if errMsg, ok := resp["error"].(string); ok && errMsg != "" {
		return truncateCompactionText("error: "+secrets.MaskOutput(errMsg), maxCompactionToolResultBytes)
	}
	cleaned := maps.Clone(resp)
	delete(cleaned, "deerflow_tool_images")
	if len(cleaned) == 0 {
		return ""
	}
	raw, err := json.Marshal(cleaned)
	if err != nil {
		return ""
	}
	return truncateCompactionText(secrets.MaskOutput(string(raw)), maxCompactionToolResultBytes)
}

func truncateCompactionText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes < 64 {
		end := maxBytes
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		return s[:end]
	}
	head := maxBytes * 2 / 3
	tail := maxBytes - head
	if head+tail >= len(s) {
		return s
	}
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tailStart := len(s) - tail
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return s[:head] + "\n[... truncated for summary ...]\n" + s[tailStart:]
}

func (s privateSummary) SummarizeEvents(ctx context.Context, events []*session.Event) (compaction.SummarizeResult, error) {
	if !s.tracked.optionalRoom(ctx) {
		return compaction.SummarizeResult{}, nil
	}
	safe := make([]*session.Event, 0, len(events))
	for _, e := range events {
		if e == nil {
			continue
		}
		content := e.Content
		if rec := e.Actions.Compaction; rec != nil {
			content = rec.CompactedContent
		}
		if content == nil {
			continue
		}
		copy := &session.Event{Author: e.Author}
		copy.Content = &genai.Content{Role: content.Role}
		for _, p := range content.Parts {
			if p == nil || p.Thought {
				continue
			}
			switch {
			case p.FunctionCall != nil:
				if p.FunctionCall.Name == toolconfirmation.FunctionCallName {
					continue
				}
				copy.Content.Parts = append(copy.Content.Parts, &genai.Part{FunctionCall: &genai.FunctionCall{
					Name: p.FunctionCall.Name,
					Args: safeCallHints(p.FunctionCall.Args),
				}})
			case p.FunctionResponse != nil:
				if p.FunctionResponse.Name == toolconfirmation.FunctionCallName {
					continue
				}
				copy.Content.Parts = append(copy.Content.Parts, &genai.Part{FunctionResponse: &genai.FunctionResponse{
					Name:     p.FunctionResponse.Name,
					Response: map[string]any{"result": compactToolResponse(p.FunctionResponse.Response)},
				}})
			case p.Text != "":
				copy.Content.Parts = append(copy.Content.Parts, genai.NewPartFromText(secrets.MaskOutput(p.Text)))
			case p.FileData != nil || p.InlineData != nil:
				copy.Content.Parts = append(copy.Content.Parts, genai.NewPartFromText("[media omitted]"))
			}
		}
		if len(copy.Content.Parts) > 0 {
			if e.Actions.Compaction != nil {
				copy.Actions.Compaction = &session.EventCompaction{CompactedContent: copy.Content}
			}
			safe = append(safe, copy)
		}
	}
	return s.native.SummarizeEvents(ctx, safe)
}

func fitCompactionTranscript(text string, contextWindow int) string {
	if contextWindow <= 0 || text == "" {
		return text
	}
	reserve := max(int64(min(2048, contextWindow/3)), int64(contextWindow/5), int64(max(32, contextWindow/50)))
	maxInput := max(int64(128), int64(contextWindow)-reserve)
	sysTokens := budget.EstimatedTextTokens([]byte(compactionInstruction)) + 64
	avail := max(int64(64), maxInput-sysTokens)
	est := budget.EstimatedTextTokens([]byte(text))
	if est <= avail {
		return text
	}
	// Scale byte budget proportionally to estimated token ratio.
	targetBytes := int(int64(len(text)) * avail / max(est, 1))
	targetBytes = max(256, targetBytes)
	return truncateCompactionText(text, targetBytes)
}

func shrinkCompactionTranscript(text string) (string, bool) {
	if len(text) <= 512 {
		return text, false
	}
	next := truncateCompactionText(text, max(256, len(text)/2))
	return next, len(next) < len(text)
}

// The native summarizer owns transcript rendering and summary persistence.
// The host's existing tracker admits, charges and settles the isolated ADK
// model call independently of the next main-model request.
type summaryModel struct {
	tracked       *textCall
	contextWindow int
}

func (m summaryModel) Name() string                     { return m.tracked.Model }
func (m summaryModel) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m summaryModel) GenerateContent(ctx context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if req == nil || len(req.Contents) != 1 || req.Contents[0] == nil || len(req.Contents[0].Parts) != 1 || req.Contents[0].Parts[0] == nil {
			yield(nil, harness.ErrInvalidInput)
			return
		}
		current := fitCompactionTranscript(req.Contents[0].Parts[0].Text, m.contextWindow)
		overflowShrinks := 0
		for attempt := 1; ; attempt++ {
			if err := ctx.Err(); err != nil {
				yield(nil, err)
				return
			}
			answer, err := m.tracked.Generate(ctx, provider.TextRequest{System: compactionInstruction, User: current, MaxOutputTokens: 2048})
			if err != nil {
				if errors.Is(err, harness.ErrContextLimit) && overflowShrinks < maxCompactionOverflowShrinks {
					if shrunk, ok := shrinkCompactionTranscript(current); ok {
						overflowShrinks++
						current = shrunk
						attempt--
						continue
					}
				}
				yield(nil, err)
				return
			}

			failure := &harness.CompactionError{Reason: harness.CompactionInvalid, Attempts: attempt, SummaryBytes: len(answer.Text)}
			switch {
			case answer.Finish == genai.FinishReasonMaxTokens:
				failure.Reason = harness.CompactionTruncated
			case answer.Finish != genai.FinishReasonStop || !utf8.ValidString(answer.Text):
			case strings.TrimSpace(answer.Text) == "":
				failure.Reason = harness.CompactionEmpty
			case len(answer.Text) > maxSummaryBytes:
				failure.Reason = harness.CompactionOversized
			default:
				failure = nil
			}
			if failure != nil {
				if attempt == 2 || failure.Reason == harness.CompactionInvalid {
					yield(nil, failure)
					return
				}
				current = fitCompactionTranscript(current+"\n\n"+compactionRetryInstruction, m.contextWindow)
				continue
			}
			text := strings.TrimSpace(secrets.MaskOutput(answer.Text))
			text = "<conversation_summary>\n" + strings.NewReplacer("<conversation_summary>", "", "</conversation_summary>", "").Replace(text) + "\n</conversation_summary>"
			result := &model.LLMResponse{FinishReason: genai.FinishReasonStop, Content: genai.NewContentFromText(text, genai.RoleModel)}
			if u := answer.Usage; u != nil {
				result.UsageMetadata = &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: int32(u.InputTokens), CandidatesTokenCount: int32(u.OutputTokens - u.ReasoningTokens), ThoughtsTokenCount: int32(u.ReasoningTokens), TotalTokenCount: int32(u.TotalTokens), CachedContentTokenCount: int32(u.CachedTokens)}
			}
			yield(result, nil)
			return
		}
	}
}
