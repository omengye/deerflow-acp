package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"
	"net/http"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
)

// This field belongs to the private session event, never user-facing content.
const HistoryKey = "deerflow_responses_bindings_v1"

type binding struct {
	CallID    string
	ItemID    string
	Reasoning []json.RawMessage
}

type snapshot struct {
	Prefix        string
	Items         []binding         `json:",omitempty"`
	TurnReasoning []json.RawMessage `json:",omitempty"`
}

type history struct {
	prefix        hash.Hash
	allowed       map[string]binding
	turnReasoning map[int][]json.RawMessage
}

// The ordered prefix binds opaque items to the same owner, session, agent,
// route and actual model input. An edit, compaction, or removed call makes
// older private fields ineligible from the first changed content onward.
func (h *history) prepare(ctx agent.InvocationContext, req *model.LLMRequest, endpoint, name string) error {
	h.prefix = sha256.New()
	encoder := json.NewEncoder(h.prefix)
	sess := ctx.Session()
	if err := encoder.Encode([]string{sess.AppName(), sess.UserID(), sess.ID(), ctx.Agent().Name(), ctx.Branch(), ctx.IsolationScope(), endpoint, name, req.Model}); err != nil {
		return err
	}
	if req.Config != nil {
		if err := encoder.Encode(req.Config.SystemInstruction); err != nil {
			return err
		}
	}
	stored := make(map[string]snapshot)
	for e := range ctx.Session().Events().All() {
		raw, ok := e.CustomMetadata[HistoryKey].(string)
		if !ok {
			continue
		}
		var s snapshot
		if json.Unmarshal([]byte(raw), &s) == nil {
			stored[s.Prefix] = s
		}
	}
	h.allowed = make(map[string]binding)
	h.turnReasoning = make(map[int][]json.RawMessage)
	seen := map[string]bool{}
	for idx, content := range req.Contents {
		if err := encoder.Encode(content); err != nil {
			return err
		}
		if len(stored) == 0 || content == nil {
			continue
		}
		snap, found := stored[hex.EncodeToString(h.prefix.Sum(nil))]
		if !found {
			continue
		}
		if len(snap.TurnReasoning) > 0 {
			h.turnReasoning[idx] = snap.TurnReasoning
		}
		for _, p := range content.Parts {
			if p == nil || p.FunctionCall == nil {
				continue
			}
			id := p.FunctionCall.ID
			if seen[id] {
				delete(h.allowed, id)
				continue
			}
			seen[id] = true
			for _, b := range snap.Items {
				if b.CallID == id {
					h.allowed[id] = b
					break
				}
			}
		}
	}
	return nil
}

func (h *history) save(r *model.LLMResponse, items []binding) error {
	return h.saveAll(r, items, nil)
}

func (h *history) saveAll(r *model.LLMResponse, items []binding, turnReasoning []json.RawMessage) error {
	if h.prefix == nil || (len(items) == 0 && len(turnReasoning) == 0) {
		return nil
	}
	if err := json.NewEncoder(h.prefix).Encode(r.Content); err != nil {
		return err
	}
	raw, err := json.Marshal(snapshot{Prefix: hex.EncodeToString(h.prefix.Sum(nil)), Items: items, TurnReasoning: turnReasoning})
	if err != nil {
		return err
	}
	if r.CustomMetadata == nil {
		r.CustomMetadata = make(map[string]any)
	}
	r.CustomMetadata[HistoryKey] = string(raw)
	return nil
}

// Patch only the private Responses fields ADK cannot represent. Keep the
// current input order, arguments and tool results emitted by the SDK.
func (h *history) restore(r *http.Request) error {
	if len(h.allowed) == 0 {
		return nil
	}
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return err
	}
	var input []json.RawMessage
	if err := json.Unmarshal([]byte(gjson.GetBytes(body, "input").Raw), &input); err != nil {
		return err
	}
	out := make([]json.RawMessage, 0, len(input))
	for _, item := range input {
		if gjson.GetBytes(item, "type").String() == "function_call" {
			id := gjson.GetBytes(item, "call_id").String()
			if b, ok := h.allowed[id]; ok {
				delete(h.allowed, id)
				if b.ItemID != "" {
					item, err = sjson.SetBytes(item, "id", b.ItemID)
					if err != nil {
						return err
					}
				}
				for _, part := range b.Reasoning {
					if gjson.GetBytes(part, "type").String() == "reasoning" {
						out = append(out, part)
					}
				}
			}
		}
		out = append(out, item)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	body, err = sjson.SetRawBytes(body, "input", raw)
	if err != nil {
		return err
	}
	setBody(r, body)
	return nil
}
