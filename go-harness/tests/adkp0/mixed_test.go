package adkp0

import (
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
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
	extra        bool
	taskStatus   string
	taskApproval bool
	accepted     atomic.Int32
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
				if name == "wait" && p.taskStatus != "" {
					name = "task_wait"
				}
				return &genai.Part{FunctionCall: &genai.FunctionCall{
					Name: name, ID: id, Args: map[string]any{"target": id},
				}}
			}
			parts := []*genai.Part{
				call("read", "ok"), call("write", "a"), call("write", "b"), call("wait", "job"),
			}
			if p.extra {
				parts = append(parts, call("write", "c"), call("wait", "job2"))
			}
			yield(&model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: parts}}, nil)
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
		if name == "wait" && p.taskStatus != "" {
			name = "task_wait"
		}
		fn, err := functiontool.New(functiontool.Config{
			Name: name, RequireConfirmation: name == "write" || name == "task_wait" && p.taskApproval, IsLongRunning: name == "wait" || name == "task_wait",
		}, func(ctx agent.Context, in mixedArgs) (map[string]string, error) {
			if in.Target != ctx.FunctionCallID() || p.effects[in.Target] == nil {
				return nil, errors.New("wrong original call binding")
			}
			p.effects[in.Target].Add(1)
			if name == "task_wait" {
				switch p.taskStatus {
				case "pending":
					ctx.Actions().SkipSummarization = true
					return map[string]string{"status": "pending"}, nil
				case "error":
					return map[string]string{"error": "failed"}, nil
				default:
					return map[string]string{"status": "ready", "result": "complete"}, nil
				}
			}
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

func (p *mixedProbe) run(t *testing.T, parts ...*genai.Part) ([]*session.Event, error) {
	t.Helper()
	s := openSessionDB(t, p.path)
	a, err := llmagent.New(llmagent.Config{Name: "mixed", Model: p, Tools: p.tools(t)})
	if err != nil {
		t.Fatal(err)
	}
	rc := runner.Config{AppName: "deerflow", SessionService: s, Agent: a}
	msg := &genai.Content{Role: genai.RoleUser, Parts: parts}
	var stream iter.Seq2[*session.Event, error]
	if os.Getenv("ADK_P0_NATIVE_ONLY") == "1" {
		r, err := runner.New(rc)
		if err != nil {
			t.Fatal(err)
		}
		stream = r.Run(t.Context(), "user", "session", msg, agent.RunConfig{})
	} else {
		// An existing host plugin must see accepted inputs only.
		observer, err := plugin.New(plugin.Config{Name: "host_observer", OnUserMessageCallback: func(agent.InvocationContext, *genai.Content) (*genai.Content, error) {
			p.accepted.Add(1)
			return nil, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		rc.PluginConfig.Plugins = []*plugin.Plugin{observer}
		r, err := continuation.New(rc)
		if err != nil {
			t.Fatal(err)
		}
		if p.invocation == "" {
			stream = r.Run(t.Context(), "user", "session", msg, agent.RunConfig{})
		} else {
			stream = r.Resume(t.Context(), "user", "session", p.invocation, msg, agent.RunConfig{})
		}
	}
	var events []*session.Event
	for ev, err := range stream {
		if err != nil {
			return events, err
		}
		if ev != nil {
			events = append(events, ev)
		}
	}
	return events, nil
}

func mixedStart(t *testing.T, noResult, extra bool) *mixedProbe {
	t.Helper()
	p := &mixedProbe{
		extra:        extra,
		path:         filepath.Join(t.TempDir(), "mixed.sqlite"),
		noResult:     noResult,
		confirmation: make(map[string]string),
		effects:      map[string]*atomic.Int32{"ok": {}, "a": {}, "b": {}, "job": {}},
	}
	if extra {
		p.effects["c"], p.effects["job2"] = &atomic.Int32{}, &atomic.Int32{}
	}
	createSession(t, openSessionDB(t, p.path))
	events, err := p.run(t, &genai.Part{Text: "start"})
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
	wantCounts := map[string]int32{"ok": 1, "a": a, "b": b, "job": 1}
	if p.extra {
		wantCounts["c"], wantCounts["job2"] = a, 1
	}
	for k, want := range wantCounts {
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

func (p *mixedProbe) checkFinal(t *testing.T, events []*session.Event) {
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
	wantResults := map[string]string{"ok": "executed", "a": "executed", "b": "error", "job": "status"}
	if p.extra {
		wantResults["c"], wantResults["job2"] = "executed", "status"
	}
	for id, key := range wantResults {
		rows := p.results[id]
		if len(rows) != 1 || rows[0][key] == nil || (key == "status" && rows[0][key] != "ready") ||
			(key == "executed" && rows[0][key] != id) {
			t.Errorf("GAP: expected one definitive result for %s in model context, got %v", id, rows)
		} else if key == "error" {
			reason, _ := rows[0][key].(string)
			if !strings.Contains(reason, tool.ErrConfirmationRejected.Error()) {
				t.Errorf("GAP: rejection of %s did not replace its confirmation placeholder: %v", id, rows)
			}
		}
	}
}

func TestMixed(t *testing.T) {
	native := os.Getenv("ADK_P0_NATIVE_ONLY") == "1"
	probe := func(label string, run func(*testing.T, *mixedProbe)) {
		for _, name := range []string{"pending", "no_result"} {
			t.Run(label+"/"+name, func(t *testing.T) {
				run(t, mixedStart(t, name == "no_result", false))
			})
		}
	}
	// The same input and side-effect contract applies to both implementations.
	probe("combined", func(t *testing.T, p *mixedProbe) {
		events, err := p.run(t, p.reply("b", false), p.reply("a", true), mixedJob())
		if err != nil {
			t.Errorf("GAP: combined reply: %v", err)
		}
		p.checkFinal(t, events)
	})
	probe("partial", func(t *testing.T, p *mixedProbe) {
		p.reject(t, "one of two approvals", p.reply("a", true))
		p.checkCounts(t, 1, 0, 0)
	})
	probe("repeat", func(t *testing.T, p *mixedProbe) {
		if _, err := p.run(t, p.reply("b", false), p.reply("a", true)); err != nil {
			t.Errorf("GAP: approvals before job: %v", err)
		}
		p.checkCounts(t, 1, 1, 0)
		p.reject(t, "repeated approvals", p.reply("a", true), p.reply("b", false))
		p.checkCounts(t, 1, 1, 0)
	})
	if !native {
		t.Run("task_wait", mixedHostWait)
		probe("staged_receipts", mixedStagedReceipts)
		t.Run("multiple_tasks", func(t *testing.T) {
			p := mixedStart(t, true, true)
			second := mixedJob()
			second.FunctionResponse.ID = "job2"
			// No writes if a combined submission fails validation in its task portion.
			p.reject(t, "incomplete combined", p.reply("c", true), p.reply("a", true), p.reply("b", false), second)
			p.checkCounts(t, 1, 0, 0)
			if _, err := p.run(t, p.reply("c", true), p.reply("b", false), p.reply("a", true)); err != nil {
				t.Fatal(err)
			}
			p.checkCounts(t, 1, 1, 0)
			p.reject(t, "partial jobs", second)
			p.reject(t, "duplicate job", second, second, mixedJob())
			events, err := p.run(t, second, mixedJob())
			if err != nil {
				t.Fatal(err)
			}
			p.checkFinal(t, events)
		})
	}
}

func mixedHostWait(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		approval     bool
	}{
		{"ready", "ready", false}, {"error", "error", false}, {"approved_ready", "ready", true}, {"approved_pending", "pending", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &mixedProbe{path: filepath.Join(t.TempDir(), "host.sqlite"), taskStatus: tc.status, taskApproval: tc.approval,
				confirmation: make(map[string]string), effects: map[string]*atomic.Int32{"ok": {}, "a": {}, "b": {}, "job": {}}}
			createSession(t, openSessionDB(t, p.path))
			events, err := p.run(t, &genai.Part{Text: "start"})
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range events {
				for call := range ev.FunctionCalls() {
					if call.Name != toolconfirmation.FunctionCallName {
						continue
					}
					orig, err := toolconfirmation.OriginalCallFrom(call)
					if err != nil {
						t.Fatal(err)
					}
					p.invocation = ev.InvocationID
					p.confirmation[orig.ID] = call.ID
				}
			}
			decisions := []*genai.Part{p.reply("a", true), p.reply("b", false)}
			if tc.approval {
				decisions = append(decisions, p.reply("job", true))
			}
			job := mixedJob()
			job.FunctionResponse.Name = "task_wait"
			p.reject(t, "task not actually waiting", append(decisions, job)...)
			if _, err = p.run(t, decisions...); err != nil {
				t.Fatal(err)
			}
			if tc.status == "pending" {
				p.checkCounts(t, 1, 1, 0)
				if _, err = p.run(t, job); err != nil {
					t.Fatal(err)
				}
			}
			p.checkCounts(t, 2, 1, 0)
			p.reject(t, "replayed task", job)
		})
	}
}

func (p *mixedProbe) reject(t *testing.T, label string, parts ...*genai.Part) {
	t.Helper()
	before := p.accepted.Load()
	if events, err := p.run(t, parts...); !errors.Is(err, continuation.ErrInvalidReply) || len(events) != 0 || before != p.accepted.Load() {
		t.Errorf("GAP: %s should stop before user append and host callbacks, events=%d, err=%v", label, len(events), err)
	}
}

func mixedStagedReceipts(t *testing.T, p *mixedProbe) {
	reject := func(label string, parts ...*genai.Part) {
		t.Helper()
		p.reject(t, label, parts...)
	}
	invocation := p.invocation
	p.invocation = "wrong-invocation"
	reject("wrong invocation", p.reply("b", true), p.reply("a", true))
	p.invocation = ""
	reject("unscoped Run", p.reply("b", true), p.reply("a", true))
	p.invocation = invocation
	reject("mixed text", p.reply("b", true), &genai.Part{Text: "extra"}, p.reply("a", true))
	reject("partial", p.reply("a", true))
	reject("conflicting", p.reply("a", true), p.reply("a", false), p.reply("b", true))
	reject("malformed", p.reply("b", "yes"), p.reply("a", true))
	unknown := p.reply("b", true)
	unknown.FunctionResponse.ID = "unbound"
	reject("unbound", unknown, p.reply("a", true))
	reject("early job", mixedJob())
	p.checkCounts(t, 1, 0, 0)
	if _, err := p.run(t, p.reply("b", false), p.reply("a", true)); err != nil {
		t.Errorf("GAP: reversed approvals: %v", err)
	}
	p.checkCounts(t, 1, 1, 0)
	reject("replayed decisions", p.reply("a", true), p.reply("b", true))
	pending := mixedJob()
	pending.FunctionResponse.Response["status"] = "pending"
	reject("task still pending", pending)
	events, err := p.run(t, mixedJob())
	if err != nil {
		t.Errorf("GAP: late task response: %v", err)
	}
	p.checkFinal(t, events)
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
	if inputs != 3 || replies != 3 || p.accepted.Load() != 3 {
		t.Errorf("GAP: persisted %d user events with %d replies and %d host callbacks, want 3/3/3", inputs, replies, p.accepted.Load())
	}
}
