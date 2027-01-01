package adkp0

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/adk/v2/tool/toolutils"
	"google.golang.org/genai"
)

// TestLongRunningDelegationSQLite combines public ADK APIs. Each role has its
// own ModeChat runner and session. Native cases deliver trusted results once
// in order. The continuation case also tests the existing host reply checks.
// This fixture has no host transaction, approval routing or authorization.
func TestLongRunningDelegationSQLite(t *testing.T) {
	for _, tc := range []struct {
		name      string
		confirmed bool
		effects   int32
		guarded   bool
	}{
		{name: "approve", confirmed: true, effects: 1},
		{name: "reject"},
		{name: "continuation", confirmed: true, effects: 1, guarded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &longRunningProbe{path: filepath.Join(t.TempDir(), "delegation.sqlite"), guarded: tc.guarded, confirmed: tc.confirmed}
			middleRequest := p.deliver(t, "root", "job", nil)
			leafRequest := p.deliver(t, "middle", middleRequest, nil)
			p.deliver(t, "leaf", leafRequest, nil)
			leafResult := p.deliver(t, "leaf", "", map[string]any{"confirmed": tc.confirmed})
			middleResult := p.deliver(t, "middle", "", map[string]any{"status": "ready", "result": leafResult})
			p.deliver(t, "root", "", map[string]any{"status": "ready", "result": middleResult})
			if p.effects.Load() != tc.effects {
				t.Fatalf("effects=%d want %d", p.effects.Load(), tc.effects)
			}
		})
	}
}

type longRunningProbe struct {
	path               string
	confirmed, guarded bool
	effects            atomic.Int32
}

// Each delivery closes its pool before the next one. Only SQLite carries
// the pending call, original invocation and private arguments across runs.
func (p *longRunningProbe) deliver(t *testing.T, role, input string, response map[string]any) string {
	t.Helper()
	pool := openPool(t, p.path)
	defer func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	}()
	svc, err := sessiondb.New(pool)
	if err != nil {
		t.Fatal(err)
	}

	var msg *genai.Content
	var original string
	if response == nil {
		if input != "job" {
			t.Fatalf("%s missing task request", role)
		}
		_, err = svc.Create(t.Context(), &session.CreateRequest{AppName: "probe", UserID: "u", SessionID: role})
		if err != nil {
			t.Fatal(err)
		}
		msg = genai.NewContentFromText(input, genai.RoleUser)
	} else {
		pending, inv := longRunningPending(t, svc, role)
		want := "task"
		if role == "leaf" {
			want = toolconfirmation.FunctionCallName
		}
		if pending == nil || pending.Name != want || pending.ID == "" || inv == "" {
			t.Fatalf("%s: missing persisted %s", role, want)
		}
		original = inv
		msg = genai.NewContentFromFunctionResponse(pending.Name, response, genai.RoleUser)
		msg.Parts[0].FunctionResponse.ID = pending.ID
	}

	handoff := &longRunningHandoff{}
	var fn tool.Tool = handoff
	if role == "leaf" {
		type input struct {
			Value string `json:"value"`
		}
		fn, err = functiontool.New(functiontool.Config{Name: "effect", RequireConfirmation: true}, func(_ agent.Context, arg input) (map[string]any, error) {
			if arg.Value != "LEAF_PRIVATE_INPUT" {
				return nil, fmt.Errorf("lost private argument")
			}
			p.effects.Add(1)
			return map[string]any{"result": "LEAF_PRIVATE_RESULT"}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	script := &longRunningModel{role: role, confirmed: p.confirmed}
	a, err := llmagent.New(llmagent.Config{Name: role, Mode: llmagent.ModeChat, Model: script, Tools: []tool.Tool{fn}})
	if err != nil {
		t.Fatal(err)
	}
	rc := runner.Config{AppName: "probe", Agent: a, SessionService: svc}
	cfg := agent.RunConfig{MaxLLMCalls: 2}
	var r *runner.Runner
	var checked *continuation.Runner
	if p.guarded {
		checked, err = continuation.New(rc)
		if err != nil {
			t.Fatal(err)
		}
		r = checked.Runner
	} else {
		r, err = runner.New(rc)
		if err != nil {
			t.Fatal(err)
		}
	}
	var reject func(label, name, id string)
	var events iter.Seq2[*session.Event, error]
	if checked != nil && response != nil {
		fr := msg.Parts[0].FunctionResponse
		reject = func(label, name, id string) {
			t.Helper()
			stats := func() [4]int {
				s, err := svc.Get(t.Context(), &session.GetRequest{AppName: "probe", UserID: "u", SessionID: role})
				if err != nil {
					t.Fatal(err)
				}
				return [4]int{s.Session.Events().Len(), int(script.calls.Load()), int(handoff.calls.Load()), int(p.effects.Load())}
			}
			before := stats()
			bad := genai.NewContentFromFunctionResponse(name, response, genai.RoleUser)
			bad.Parts[0].FunctionResponse.ID = id
			var rejected bool
			for ev, err := range checked.Resume(t.Context(), "u", role, original, bad, cfg) {
				if ev != nil || !errors.Is(err, continuation.ErrInvalidReply) {
					t.Fatalf("%s/%s: expected rejection before events, got %v", role, label, err)
				}
				rejected = true
			}
			if after := stats(); !rejected || after != before {
				t.Fatalf("%s/%s: rejected=%t events/models/handoffs/effects %v -> %v", role, label, rejected, before, after)
			}
			t.Logf("%s/%s: rejected before append or execution", role, label)
		}
		reject("wrong_id", fr.Name, "unknown")
		if role != "leaf" {
			reject("wrong_name", "unknown", fr.ID)
		}
		events = checked.Resume(t.Context(), "u", role, original, msg, cfg)

	} else {
		events = r.Run(t.Context(), "u", role, msg, cfg)
	}

	var final string
	for ev, err := range events {
		if err != nil {
			t.Fatalf("%s: %v", role, err)
		}
		if ev.ErrorCode != "" {
			t.Fatalf("%s: %s", role, ev.ErrorMessage)
		}
		if ev.Author == role && ev.IsFinalResponse() && ev.Content != nil {
			for _, part := range ev.Content.Parts {
				final += part.Text
			}
		}
	}
	if script.calls.Load() != 1 {
		t.Fatalf("%s: model calls=%d, want one per delivery", role, script.calls.Load())
	}
	pending, inv := longRunningPending(t, svc, role)
	if response == nil {
		if pending == nil || final != "" || p.effects.Load() != 0 {
			t.Fatalf("%s did not pause cleanly", role)
		}
		if role != "leaf" && (handoff.calls.Load() != 1 || handoff.request != pending.Args["request"]) {
			t.Fatalf("%s missing or repeated handoff", role)
		}
		return handoff.request
	}
	if pending != nil || inv != original || handoff.calls.Load() != 0 || final != script.summary(role) {
		t.Fatalf("%s unexpected resume: invocation=%s pending=%v handoffs=%d final=%q", role, inv, pending != nil, handoff.calls.Load(), final)
	}
	if reject != nil {
		fr := msg.Parts[0].FunctionResponse
		reject("duplicate", fr.Name, fr.ID)
	}
	return final
}

func longRunningPending(t *testing.T, svc session.Service, role string) (*genai.FunctionCall, string) {
	t.Helper()
	s, err := svc.Get(t.Context(), &session.GetRequest{AppName: "probe", UserID: "u", SessionID: role})
	if err != nil {
		t.Fatal(err)
	}
	var pending *genai.FunctionCall
	var invocation string
	for ev := range s.Session.Events().All() {
		if invocation == "" {
			invocation = ev.InvocationID
		}
		if invocation == "" || invocation != ev.InvocationID {
			t.Fatalf("%s invocation changed: %q -> %q", role, invocation, ev.InvocationID)
		}
		for fc := range ev.FunctionCalls() {
			if slices.Contains(ev.LongRunningToolIDs, fc.ID) {
				if pending != nil {
					t.Fatalf("%s duplicate pending call", role)
				}
				pending = fc
			}
		}
		for fr := range ev.FunctionResponses() {
			if pending != nil && fr.ID == pending.ID && fr.Name == pending.Name {
				pending = nil
			}
		}
	}
	return pending, invocation
}

type longRunningHandoff struct {
	calls   atomic.Int32
	request string
}

func (*longRunningHandoff) Name() string        { return "task" }
func (*longRunningHandoff) Description() string { return "Delegate a task." }
func (*longRunningHandoff) IsLongRunning() bool { return true }
func (h *longRunningHandoff) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{
		Name: h.Name(), Description: h.Description(),
		Parameters: &genai.Schema{
			Type:       genai.TypeObject,
			Properties: map[string]*genai.Schema{"request": {Type: genai.TypeString}},
			Required:   []string{"request"},
		},
	}
}
func (h *longRunningHandoff) ProcessRequest(_ agent.Context, req *model.LLMRequest) error {
	return toolutils.PackTool(req, h)
}
func (h *longRunningHandoff) Run(_ agent.Context, args any) (map[string]any, error) {
	h.calls.Add(1)
	values, ok := args.(map[string]any)
	if !ok || values["request"] != "job" {
		return nil, fmt.Errorf("invalid task request")
	}
	h.request = values["request"].(string)
	// A nonempty pending result would feed a second model call before pause.
	return nil, nil
}

type longRunningModel struct {
	role      string
	confirmed bool
	calls     atomic.Int32
}

func (*longRunningModel) Name() string                     { return "local" }
func (*longRunningModel) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m *longRunningModel) summary(role string) string {
	if !m.confirmed {
		return role + "-rejected"
	}
	return role + "-completed"
}

func (m *longRunningModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		m.calls.Add(1)
		out, err := m.reply(req)
		if err != nil {
			yield(nil, err)
			return
		}
		yield(&model.LLMResponse{Content: out}, nil)
	}
}

func (m *longRunningModel) reply(req *model.LLMRequest) (*genai.Content, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if m.role != "leaf" && bytes.Contains(raw, []byte("LEAF_PRIVATE_")) {
		return nil, fmt.Errorf("leaf data leaked to %s", m.role)
	}
	name, key, value := "task", "request", "job"
	want := m.summary("middle")
	switch m.role {
	case "middle":
		want = m.summary("leaf")
	case "leaf":
		name, key, value = "effect", "value", "LEAF_PRIVATE_INPUT"
		want = "LEAF_PRIVATE_RESULT"
	}
	var id string
	var received bool
	for _, c := range req.Contents {
		for _, p := range c.Parts {
			if fc := p.FunctionCall; fc != nil && fc.Name == name {
				if id != "" || fc.ID == "" {
					return nil, fmt.Errorf("unexpected %s call", name)
				}
				id = fc.ID
			}
			if fr := p.FunctionResponse; fr != nil && fr.Name == name {
				if received || id == "" || id != fr.ID {
					return nil, fmt.Errorf("unmatched %s response", name)
				}
				if m.role == "leaf" && !m.confirmed {
					denied, _ := fr.Response["error"].(string)
					if !strings.Contains(denied, tool.ErrConfirmationRejected.Error()) {
						return nil, fmt.Errorf("missing rejection: %v", fr.Response)
					}
				} else if fr.Response["result"] != want {
					return nil, fmt.Errorf("unexpected %s result %v", name, fr.Response)
				}
				received = true
			}
		}
	}
	if received {
		return genai.NewContentFromText(m.summary(m.role), genai.RoleModel), nil
	}
	if id != "" || req.Tools[name] == nil {
		return nil, fmt.Errorf("missing %s result or tool", name)
	}
	out := genai.NewContentFromFunctionCall(name, map[string]any{key: value}, genai.RoleModel)
	out.Parts[0].FunctionCall.ID = rand.Text()
	return out, nil
}
