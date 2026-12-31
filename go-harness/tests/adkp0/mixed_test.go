package adkp0

import (
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

// The model and side-effect counters are the external test fixtures. Each
// turn constructs a fresh ADK agent, runner and SQLite session service.
type mixedProbe struct {
	path         string
	noResult     bool
	invocation   string
	confirmation map[string]string // original call ID -> ADK confirmation ID
	effects      map[string]*atomic.Int32
	modelCalls   int
	results      map[string][]map[string]any
}

func (*mixedProbe) Name() string                     { return "mixed-probe" }
func (*mixedProbe) Capabilities() model.Capabilities { return model.Capabilities{} }

func (p *mixedProbe) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		p.modelCalls++
		if p.modelCalls == 1 {
			call := func(name, id string) *genai.Part {
				return &genai.Part{FunctionCall: &genai.FunctionCall{
					Name: name, ID: id, Args: map[string]any{"target": id},
				}}
			}
			yield(&model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
				call("read", "ok"), call("write", "a"), call("write", "b"), call("wait", "job"),
			}}}, nil)
			return
		}
		// Check what a real provider would receive, not only the session log.
		p.results = make(map[string][]map[string]any)
		for _, content := range req.Contents {
			for _, part := range content.Parts {
				if fr := part.FunctionResponse; fr != nil {
					p.results[fr.ID] = append(p.results[fr.ID], fr.Response)
				}
			}
		}
		yield(&model.LLMResponse{Content: genai.NewContentFromText("done", genai.RoleModel)}, nil)
	}
}

type mixedArgs struct {
	Target string `json:"target"`
}

func (p *mixedProbe) tools(t *testing.T) []tool.Tool {
	t.Helper()
	var tools []tool.Tool
	for _, name := range []string{"read", "write", "wait"} {
		fn, err := functiontool.New(functiontool.Config{
			Name: name, RequireConfirmation: name == "write", IsLongRunning: name == "wait",
		}, func(ctx agent.Context, in mixedArgs) (map[string]string, error) {
			if in.Target != ctx.FunctionCallID() || p.effects[in.Target] == nil {
				return nil, errors.New("wrong original call binding")
			}
			p.effects[in.Target].Add(1)
			if name == "wait" {
				if p.noResult {
					return nil, nil
				}
				return map[string]string{"status": "pending"}, nil
			}
			return map[string]string{"executed": in.Target}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		tools = append(tools, fn)
	}
	return tools
}

var mixedInvalidReply = errors.New("invalid or incomplete mixed reply")

// This fixture has exactly two approval targets and one task. Validate the
// host's receipt set before ADK persists the message. ADK still handles all
// confirmation lookup, tool dispatch, rejection and result merging.
func (p *mixedProbe) checkReply(ctx agent.InvocationContext, msg *genai.Content) (*genai.Content, error) {
	if ctx.InvocationID() != p.invocation {
		return nil, mixedInvalidReply
	}
	seen := make(map[string]bool)
	for ev := range ctx.Session().Events().All() {
		if ev.Author == "user" {
			for fr := range ev.FunctionResponses() {
				seen[fr.ID] = true
			}
		}
	}
	a, b := p.confirmation["a"], p.confirmation["b"]
	// Permissions may resume before the task, but never one at a time.
	permissionsDone := seen[a] && seen[b]
	for _, part := range msg.Parts {
		fr := part.FunctionResponse
		if fr == nil || seen[fr.ID] {
			return nil, mixedInvalidReply
		}
		if permissionsDone {
			if fr.ID != "job" || fr.Name != "wait" || fr.Response["status"] != "ready" {
				return nil, mixedInvalidReply
			}
		} else {
			_, ok := fr.Response["confirmed"].(bool)
			if !ok || (fr.ID != a && fr.ID != b) || fr.Name != toolconfirmation.FunctionCallName {
				return nil, mixedInvalidReply
			}
		}
		seen[fr.ID] = true
	}
	if !seen[a] || !seen[b] || (permissionsDone && !seen["job"]) {
		return nil, mixedInvalidReply
	}
	return nil, nil
}

func (p *mixedProbe) run(t *testing.T, guarded bool, parts ...*genai.Part) ([]*session.Event, error) {
	t.Helper()
	s := openSessionDB(t, p.path)
	cfg := llmagent.Config{Name: "mixed", Model: p, Tools: p.tools(t)}
	rc := runner.Config{AppName: "deerflow", SessionService: s}
	if guarded {
		gate, err := plugin.New(plugin.Config{Name: "mixed_receipts", OnUserMessageCallback: p.checkReply})
		if err != nil {
			t.Fatal(err)
		}
		rc.PluginConfig.Plugins = []*plugin.Plugin{gate}
		// The approved/rejected tools can complete while the task is still
		// running. Tell ADK not to request a model summary on this step.
		cfg.AfterToolCallbacks = []llmagent.AfterToolCallback{
			func(ctx agent.Context, _ tool.Tool, _, _ map[string]any, _ error) (map[string]any, error) {
				if ctx.ToolConfirmation() != nil {
					ctx.Actions().SkipSummarization = true
				}
				return nil, nil
			},
		}
	}
	a, err := llmagent.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rc.Agent = a
	r, err := runner.New(rc)
	if err != nil {
		t.Fatal(err)
	}
	var events []*session.Event
	msg := &genai.Content{Role: genai.RoleUser, Parts: parts}
	for ev, err := range r.Run(t.Context(), "user", "session", msg, agent.RunConfig{}) {
		if err != nil {
			return events, err
		}
		if ev != nil {
			events = append(events, ev)
		}
	}
	return events, nil
}

func mixedStart(t *testing.T, noResult bool) *mixedProbe {
	t.Helper()
	p := &mixedProbe{
		path: filepath.Join(t.TempDir(), "mixed.sqlite"), noResult: noResult, confirmation: make(map[string]string),
		effects: map[string]*atomic.Int32{"ok": {}, "a": {}, "b": {}, "job": {}},
	}
	createSession(t, openSessionDB(t, p.path))
	events, err := p.run(t, false, &genai.Part{Text: "start"})
	if err != nil {
		t.Fatalf("GAP: start mixed run: %v", err)
	}
	var read, job, pending bool
	for _, ev := range events {
		for fr := range ev.FunctionResponses() {
			if fr.ID == "ok" && fr.Response["executed"] == "ok" {
				read = true
			}
			if fr.ID == "job" {
				if noResult || fr.Response["status"] != "pending" {
					t.Errorf("GAP: unexpected immediate task response %v", fr.Response)
				}
				pending = true
			}
		}
		job = job || slices.Contains(ev.LongRunningToolIDs, "job")
		for fc := range ev.FunctionCalls() {
			if fc.Name != toolconfirmation.FunctionCallName {
				continue
			}
			orig, err := toolconfirmation.OriginalCallFrom(fc)
			if err != nil || !read || !slices.Contains(ev.LongRunningToolIDs, fc.ID) {
				t.Fatalf("GAP: confirmation before read result or missing binding: %v", err)
			}
			p.invocation = ev.InvocationID
			p.confirmation[orig.ID] = fc.ID
		}
	}
	a, b := p.confirmation["a"], p.confirmation["b"]
	if !job || pending == noResult || a == "" || b == "" || a == b || p.invocation == "" {
		t.Fatalf("GAP: mixed run missing task or distinct approval IDs (job=%v approvals=%d)", job, len(p.confirmation))
	}
	p.checkCounts(t, 1, 0, 0)
	return p
}

func (p *mixedProbe) checkCounts(t *testing.T, modelCalls int, a, b int32) {
	t.Helper()
	if p.modelCalls != modelCalls {
		t.Errorf("GAP: model calls=%d want=%d", p.modelCalls, modelCalls)
	}
	for k, want := range map[string]int32{"ok": 1, "a": a, "b": b, "job": 1} {
		if got := p.effects[k].Load(); got != want {
			t.Errorf("GAP: effects for %s=%d want=%d", k, got, want)
		}
	}
}

func (p *mixedProbe) reply(id string, decision any) *genai.Part {
	return &genai.Part{FunctionResponse: &genai.FunctionResponse{
		Name: toolconfirmation.FunctionCallName, ID: p.confirmation[id], Response: map[string]any{"confirmed": decision},
	}}
}

func mixedJob() *genai.Part {
	return &genai.Part{FunctionResponse: &genai.FunctionResponse{
		Name: "wait", ID: "job", Response: map[string]any{"status": "ready"},
	}}
}

func (p *mixedProbe) checkFinal(t *testing.T, events []*session.Event, combined bool) {
	t.Helper()
	p.checkCounts(t, 2, 1, 0)
	var done int
	for _, ev := range events {
		if ev.Content == nil {
			continue
		}
		for _, part := range ev.Content.Parts {
			if part.Text == "done" && ev.InvocationID == p.invocation {
				done++
			}
		}
	}
	if done != 1 {
		t.Errorf("GAP: final answers in original invocation=%d want=1", done)
	}
	for id, key := range map[string]string{"ok": "executed", "a": "executed", "b": "error", "job": "status"} {
		rows := p.results[id]
		// ADK 2.11 excludes a whole user message containing a confirmation
		// from model history, including an unrelated task result in that message.
		if combined && id == "job" && ((p.noResult && len(rows) == 0) ||
			(!p.noResult && len(rows) == 1 && rows[0][key] == "pending")) {
			mixedNativeGap(t, "combined reply lost final job status in model context: got %v want ready", rows)
			continue
		}
		if len(rows) != 1 || rows[0][key] == nil || (id == "job" && rows[0][key] != "ready") ||
			(key == "executed" && rows[0][key] != id) {
			t.Errorf("GAP: expected one definitive result for %s in model context, got %v", id, rows)
		}
	}
}

// Only the measured limitations of the unconfigured v2.11 runner have
// a diagnostic mode. All other deviations, and every failure with
// public extension points enabled, fail the suite unconditionally.
func mixedNativeGap(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("ADK_P0_NATIVE_ONLY") == "1" {
		t.Errorf("GAP: "+format, args...)
	} else {
		t.Logf("NATIVE GAP: "+format, args...)
	}
}

func TestMixed(t *testing.T) {
	probe := func(label string, run func(*testing.T, *mixedProbe)) {
		for _, name := range []string{"pending", "no_result"} {
			t.Run(label+"/"+name, func(t *testing.T) {
				run(t, mixedStart(t, name == "no_result"))
			})
		}
	}

	probe("native_combined", func(t *testing.T, p *mixedProbe) {
		events, err := p.run(t, false, p.reply("b", false), p.reply("a", true), mixedJob())
		if err != nil {
			t.Errorf("GAP: native mixed resume: %v", err)
		}
		p.checkFinal(t, events, true)
	})

	probe("native_partial", func(t *testing.T, p *mixedProbe) {
		_, err := p.run(t, false, p.reply("a", true))
		if err == nil && p.modelCalls == 2 && p.effects["a"].Load() == 1 {
			mixedNativeGap(t, "one of two approvals allowed one write and one additional model call")
			p.checkCounts(t, 2, 1, 0)
		} else {
			p.checkCounts(t, 1, 0, 0)
		}
	})

	probe("native_repeat", func(t *testing.T, p *mixedProbe) {
		if _, err := p.run(t, false, p.reply("b", false), p.reply("a", true)); err != nil {
			t.Errorf("GAP: approvals before job: %v", err)
		}
		want := 1
		if p.modelCalls == 2 {
			mixedNativeGap(t, "one extra model call before the task was ready")
			want++
		}
		p.checkCounts(t, want, 1, 0)
		_, err := p.run(t, false, p.reply("a", true), p.reply("b", false))
		if err == nil && p.modelCalls == want+1 {
			mixedNativeGap(t, "repeated approvals triggered one more model call, total writes=%d", p.effects["a"].Load())
			want++
		}
		p.checkCounts(t, want, 1, 0)
	})

	if os.Getenv("ADK_P0_NATIVE_ONLY") != "1" {
		probe("staged_receipts", mixedStagedReceipts)
	}
}

func mixedStagedReceipts(t *testing.T, p *mixedProbe) {
	reject := func(label string, parts ...*genai.Part) {
		t.Helper()
		if _, err := p.run(t, true, parts...); !errors.Is(err, mixedInvalidReply) {
			t.Errorf("GAP: %s reply did not fail at the input hook: %v", label, err)
		}
	}
	reject("partial", p.reply("a", true))
	reject("conflicting", p.reply("a", true), p.reply("a", false), p.reply("b", true))
	reject("malformed", p.reply("b", "yes"), p.reply("a", true))
	unknown := p.reply("b", true)
	unknown.FunctionResponse.ID = "unbound"
	reject("unbound", unknown, p.reply("a", true))
	reject("early job", mixedJob())
	p.checkCounts(t, 1, 0, 0)
	if _, err := p.run(t, true, p.reply("b", false), p.reply("a", true)); err != nil {
		t.Errorf("GAP: reversed approvals: %v", err)
	}
	p.checkCounts(t, 1, 1, 0)
	reject("replayed decisions", p.reply("a", true), p.reply("b", true))
	pending := mixedJob()
	pending.FunctionResponse.Response["status"] = "pending"
	reject("task still pending", pending)
	events, err := p.run(t, true, mixedJob())
	if err != nil {
		t.Errorf("GAP: late task response: %v", err)
	}
	p.checkFinal(t, events, false)
	reject("replayed task", mixedJob())
	p.checkCounts(t, 2, 1, 0)
	saved, err := openSessionDB(t, p.path).Get(t.Context(), &session.GetRequest{AppName: "deerflow", UserID: "user", SessionID: "session"})
	if err != nil {
		t.Fatal(err)
	}
	var inputs, replies int
	for ev := range saved.Session.Events().All() {
		if ev.Author == "user" {
			inputs++
			for range ev.FunctionResponses() {
				replies++
			}
		}
	}
	// Prompt, two decisions in one event, then the final task response.
	if inputs != 3 || replies != 3 {
		t.Errorf("GAP: persisted %d user events with %d replies, want 3/3", inputs, replies)
	}
}
