package eino

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const replayKey = "deerflow_reasoning_prefix_v1"

type protocolHistory struct {
	adk.BaseChatModelAgentMiddleware
	scope      string
	responses  bool
	signatures bool
}

func newProtocolHistory(s ModelCatalog, name, session string) *protocolHistory {
	api := s.API
	if route, ok := s.ModelRoutes[name]; ok {
		api = route.API
	}
	// An injected SDK adapter must explicitly declare the requirement.
	// Neither native OpenAI protocol uses model-supplied thinking signatures.
	signed, ok := s.DefaultModel.(interface{ RequiresThinkingSignature() bool })
	needsSignature := s.ChatModelInjected && ok && signed.RequiresThinkingSignature()
	return &protocolHistory{signatures: needsSignature, scope: strings.Join([]string{session, name, string(api), providerCircuitKey(s, name)}, "\x00"), responses: api == harness.ModelAPIResponses}
}
func privateHistory(m *schema.Message) bool {
	if m == nil {
		return false
	}
	if m.ReasoningContent != "" || m.Extra[responsesOutputKey] != nil {
		return true
	}
	for _, p := range m.AssistantGenMultiContent {
		if p.Type == schema.ChatMessagePartTypeReasoning || p.Reasoning != nil {
			return true
		}
	}
	return false
}
func dropPrivate(m *schema.Message) *schema.Message {
	clone := copyExtra(m)
	clone.ReasoningContent = ""
	if len(m.AssistantGenMultiContent) > 0 {
		clone.AssistantGenMultiContent = nil
		for _, p := range m.AssistantGenMultiContent {
			if p.Type == schema.ChatMessagePartTypeReasoning {
				continue
			}
			p.Reasoning = nil
			clone.AssistantGenMultiContent = append(clone.AssistantGenMultiContent, p)
		}
	}
	for _, key := range []string{responsesOutputKey, responsesOriginKey, responsesTextKey, replayKey} {
		delete(clone.Extra, key)
	}
	return clone
}

// Signatures stay on their original parts, never in a second store. Retain
// at most 32 signed turns and 64 KiB of signatures per prefix. Eviction
// invalidates dependent signatures. Older bytes are never pasted into a
// different reasoning block, even if its text happens to match.
func signatureStart(messages []*schema.Message) int {
	turns, size := 0, 0
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i] == nil {
			continue
		}
		signed := false
		for _, p := range messages[i].AssistantGenMultiContent {
			if p.Reasoning != nil && p.Reasoning.Signature != "" {
				signed = true
				size += len(p.Reasoning.Signature)
			}
		}
		if signed {
			turns++
		}
		if turns > 32 || size > 64<<10 {
			return i + 1
		}
	}
	return 0
}

// Exclude transport-only counters and mutable framework IDs. Include tool
// identity, arguments, media references and the complete ordered prefix.
func (h *protocolHistory) project(messages []*schema.Message, bind bool) []*schema.Message {
	found := false
	for _, msg := range messages {
		if privateHistory(msg) {
			found = true
			break
		}
	}
	if !found {
		return messages
	}
	out := append([]*schema.Message(nil), messages...)
	digest := sha256.New()
	digest.Write([]byte(h.scope))
	encoder := json.NewEncoder(digest)
	valid := true
	first := 0
	if h.signatures {
		first = signatureStart(messages)
	}
	for i, msg := range messages {
		if msg == nil {
			valid = false
			continue
		}
		if err := encoder.Encode([]any{msg.Role, msg.Content, msg.MultiContent, msg.UserInputMultiContent, msg.AssistantGenMultiContent, msg.ToolCalls, msg.ToolCallID, msg.ToolName, msg.ReasoningContent, msg.Extra[responsesOutputKey]}); err != nil {
			valid = false
		}
		if !privateHistory(msg) {
			continue
		}
		key := fmt.Sprintf("%x", digest.Sum(nil))
		for _, part := range msg.AssistantGenMultiContent {
			if part.Reasoning != nil && part.Reasoning.Signature != "" && (!h.signatures || i < first) {
				valid = false
			}
		}
		if valid && msg.Role == schema.Assistant && h.responses == (msg.Extra[responsesOutputKey] != nil) {
			if bind && i == len(messages)-1 {
				out[i] = copyExtra(msg)
				out[i].Extra[replayKey] = key
				continue
			}
			if stored, _ := msg.Extra[replayKey].(string); stored == key {
				continue
			}
		}
		out[i] = dropPrivate(msg)
		valid = false
	}
	return out
}
func (h *protocolHistory) BeforeModelRewriteState(ctx context.Context, s *adk.ChatModelAgentState, _ *adk.ModelContext) (context.Context, *adk.ChatModelAgentState, error) {
	copy := *s
	copy.Messages = h.project(s.Messages, false)
	return ctx, &copy, nil
}
func (h *protocolHistory) AfterModelRewriteState(ctx context.Context, s *adk.ChatModelAgentState, _ *adk.ModelContext) (context.Context, *adk.ChatModelAgentState, error) {
	last := len(s.Messages) - 1
	if last < 0 {
		return ctx, s, nil
	}
	original := s.Messages[last]
	msg := repairedGroup(original, s.ToolInfos)
	if msg == nil {
		return ctx, s, nil
	}
	ids := map[string]bool{}
	for _, c := range msg.ToolCalls {
		if ids[c.ID] || !uniqueJSON(c.Function.Arguments) {
			return ctx, s, fmt.Errorf("%w: ambiguous tool arguments or identity", harness.ErrModelResponseInvalid)
		}
		ids[c.ID] = true
	}
	copy := *s
	copy.Messages = append([]*schema.Message(nil), s.Messages...)
	copy.Messages[last] = msg
	copy.Messages = h.project(copy.Messages, true)
	if msg != original {
		if err := adk.SendEvent(ctx, outputContextReplacement(copy.Messages, "tool_arguments_normalized")); err != nil {
			return ctx, s, err
		}
	} else if bound := copy.Messages[last]; bound != original && bound.Extra[replayKey] != nil {
		// The ADK sends the assistant event before AfterModelRewriteState.
		// Publish the binding against the message ID so a reopened native
		// session can validate its prefix without trusting an unbound block.
		if id := adk.GetMessageID(bound); id != "" {
			event := &adk.SessionEvent[*schema.Message]{
				Kind:           adk.SessionEventMessageUpdated,
				MessageUpdated: &adk.MessageUpdatedEvent[*schema.Message]{MessageID: id, Message: bound},
			}
			if err := adk.SendEvent(ctx, &adk.AgentEvent{SessionEventVariant: &adk.SessionEventVariant[*schema.Message]{Event: event}}); err != nil {
				return ctx, s, err
			}
		}
	}
	return ctx, &copy, nil
}

func auxiliaryInput(messages []*schema.Message) []*schema.Message {
	var out []*schema.Message
	for i, m := range messages {
		if privateHistory(m) {
			if out == nil {
				out = append([]*schema.Message(nil), messages...)
			}
			out[i] = dropPrivate(m)
		}
	}
	if out == nil {
		return messages
	}
	return out
}
