package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// Reuse the SDK's decoder. The connector has already converted each
// FunctionCall.Args into a map and cannot report duplicate JSON keys.
func replay[T any](a *attempt) *ssestream.Stream[T] {
	d := ssestream.NewDecoder(&http.Response{Body: io.NopCloser(bytes.NewReader(a.raw.Bytes()))})
	return ssestream.NewStream[T](d, nil)
}

// Some compatible services use end_turn or uppercase STOP. The connector
// maps these to OTHER. Recover only host-recognized aliases from the SDK's
// parsed finish_reason, never from user text or an error string.
func (a *attempt) chatFinish() genai.FinishReason {
	stream := replay[openai.ChatCompletionChunk](a)
	defer stream.Close()
	finish := ""
	for stream.Next() {
		for _, choice := range stream.Current().Choices {
			if choice.Index != 0 || choice.FinishReason == "" {
				continue
			}
			if finish != "" {
				return genai.FinishReasonOther
			}
			finish = strings.ToLower(choice.FinishReason)
		}
	}
	if stream.Err() != nil {
		return genai.FinishReasonOther
	}
	switch finish {
	case "end_turn", "stop":
		return genai.FinishReasonStop
	case "max_tokens", "length":
		return genai.FinishReasonMaxTokens
	case "refusal", "content_filter":
		return genai.FinishReasonSafety
	}
	return genai.FinishReasonOther
}

func (a *attempt) checkChat(calls []*genai.FunctionCall) error {
	var result openai.ChatCompletion
	if a.stream {
		stream := replay[openai.ChatCompletionChunk](a)
		defer stream.Close()
		var acc openai.ChatCompletionAccumulator
		for stream.Next() {
			chunk := stream.Current()
			if acc.ID != "" {
				chunk.ID = acc.ID
			} // match ADK's per-stream ID handling
			if !acc.AddChunk(chunk) {
				return ErrInvalidToolCall
			}
		}
		if stream.Err() != nil {
			return ErrInvalidToolCall
		}
		result = acc.ChatCompletion
	} else if json.Unmarshal(a.raw.Bytes(), &result) != nil {
		return ErrInvalidToolCall
	}
	if len(result.Choices) != 1 || len(result.Choices[0].Message.ToolCalls) != len(calls) {
		return ErrInvalidToolCall
	}
	seen := make(map[string]bool)
	for i, call := range result.Choices[0].Message.ToolCalls {
		if seen[call.ID] || !a.matches(calls[i], call.ID, call.Function.Name, call.Function.Arguments) {
			return ErrInvalidToolCall
		}
		seen[call.ID] = true
		a.arguments = append(a.arguments, call.Function.Arguments)
	}
	return nil
}

func (a *attempt) checkResponses(calls []*genai.FunctionCall, r *model.LLMResponse) error {
	var result responses.Response
	if a.stream {
		stream := replay[responses.ResponseStreamEventUnion](a)
		defer stream.Close()
		terminal := false
		for stream.Next() {
			e := stream.Current()
			switch e.Type {
			case "response.function_call_arguments.done":
				// Validate the intermediate argument snapshot too: ADK can
				// fall back to it if the final output omits arguments.
				if args := e.AsResponseFunctionCallArgumentsDone().Arguments; args != "" && !validObject(args, true) {
					return ErrInvalidToolCall
				}
			case "response.completed":
				if terminal {
					return ErrInvalidToolCall
				}
				result = e.AsResponseCompleted().Response
				terminal = true
			}
		}
		if !terminal || stream.Err() != nil {
			return ErrMissingTerminal
		}
	} else if json.Unmarshal(a.raw.Bytes(), &result) != nil {
		return ErrInvalidToolCall
	}
	// Only admit a complete, unambiguous batch. Never dispatch an earlier
	// sibling when a later call was malformed or dropped by the connector.
	seen := make(map[string]bool)
	var items []binding
	var reasoning []json.RawMessage
	for _, item := range result.Output {
		switch item.Type {
		case "reasoning":
			if item.AsReasoning().EncryptedContent != "" {
				reasoning = append(reasoning, json.RawMessage(item.RawJSON()))
			}
		case "function_call":
			i := len(items)
			if i >= len(calls) || seen[item.CallID] || (item.Status != "" && item.Status != "completed") || !a.matches(calls[i], item.CallID, item.Name, item.Arguments.OfString) {
				return ErrInvalidToolCall
			}
			seen[item.CallID] = true
			a.arguments = append(a.arguments, item.Arguments.OfString)
			items = append(items, binding{CallID: item.CallID, ItemID: item.ID, Reasoning: reasoning})
			reasoning = nil
		}
	}
	if len(items) != len(calls) {
		return ErrInvalidToolCall
	}
	return a.history.save(r, items)
}

func (a *attempt) matches(fc *genai.FunctionCall, id, name, raw string) bool {
	if id == "" || name == "" || id != fc.ID || name != fc.Name || !validObject(raw, strings.HasPrefix(name, "mcp_")) {
		return false
	}
	var args map[string]any
	if json.Unmarshal([]byte(raw), &args) != nil {
		return false
	}
	if reflect.DeepEqual(args, fc.Args) {
		return true
	}
	if name != "secret_manage" || a.sealed == nil {
		return false
	}
	before, err := json.Marshal(args)
	if err != nil {
		return false
	}
	defer clear(before)
	after, err := json.Marshal(fc.Args)
	return err == nil && a.sealed(id, sha256.Sum256(before), sha256.Sum256(after))
}

func validObject(raw string, mcp bool) bool {
	return toolargs.ADKObject([]byte(raw), mcp)
}
