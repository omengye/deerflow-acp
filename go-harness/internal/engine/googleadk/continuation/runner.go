// Package continuation binds host-approved replies to ADK's durable events.
// The host owns execution leases, permissions, and external task readiness.
// ADK owns confirmation, dispatch, history and model execution.
package continuation

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

// ErrInvalidReply identifies an unbound, incomplete, or replayed response.
var ErrInvalidReply = errors.New("invalid ADK continuation reply")

// Runner uses the official Run method for prompts. Only Resume accepts
// function responses. As with Run, serialize attempts for the same session.
type Runner struct{ *runner.Runner }

// New installs receipt checks ahead of the caller's existing plugins, before
// ADK appends input to the session or runs any host accounting callbacks.
func New(cfg runner.Config) (*Runner, error) {
	gate, err := plugin.New(plugin.Config{
		Name:                  "deerflow_continuation",
		OnUserMessageCallback: checkInput,
		AfterToolCallback:     afterTool,
	})
	if err != nil {
		return nil, err
	}
	cfg.PluginConfig.Plugins = append([]*plugin.Plugin{gate}, cfg.PluginConfig.Plugins...)
	if cfg.SessionService != nil {
		cfg.SessionService = orderedService{cfg.SessionService}
	}
	r, err := runner.New(cfg)
	if err != nil {
		return nil, err
	}
	return &Runner{r}, nil
}

// ADK's database service truncates timestamps to microseconds, then reads
// equal timestamps in ID order. IDs are random. Keep a rapid tool response
// after its call and an approval after its placeholder on session reload.
// User replies bypass OnEvent, so enforce this at the shared storage seam.
// The caller already serializes invocations on a given native session.
type orderedService struct{ session.Service }

func (s orderedService) AppendEvent(ctx context.Context, current session.Session, ev *session.Event) error {
	if current != nil && ev != nil && !ev.Partial && !ev.Timestamp.IsZero() {
		events := current.Events()
		if n := events.Len(); n > 0 {
			last := events.At(n - 1)
			if ev.Timestamp.UnixMicro() <= last.Timestamp.UnixMicro() {
				ev.Timestamp = last.Timestamp.Truncate(time.Microsecond).Add(time.Microsecond)
			}
		}
	}
	return s.Service.AppendEvent(ctx, current, ev)
}

type deliveryKey struct{}

// A single Run carries one phase. On the first phase validate *both* sets
// before any approved tool runs, then recheck task bindings on the next Run.
type delivery struct {
	invocation string
	tasks      []*genai.Part
	waiting    bool
}

// Resume accepts a complete set of decisions, a complete set of task results,
// or both. The trusted invocation ID comes from the execution checkpoint.
// Decisions have a boolean "confirmed" field. Tasks use "status":"ready"
// to signal delivery readiness, independent of the task's own outcome.
func (r *Runner) Resume(ctx context.Context, userID, sessionID, invocationID string, msg *genai.Content, cfg agent.RunConfig) iter.Seq2[*session.Event, error] {
	return func(yield func(*session.Event, error) bool) {
		if invocationID == "" || userID == "" || sessionID == "" || msg == nil || len(msg.Parts) == 0 {
			yield(nil, ErrInvalidReply)
			return
		}
		var decisions, tasks []*genai.Part
		for _, part := range msg.Parts {
			if part == nil || part.FunctionResponse == nil || part.FunctionCall != nil || part.Text != "" {
				yield(nil, ErrInvalidReply)
				return
			}
			fr := part.FunctionResponse
			if fr.Name == toolconfirmation.FunctionCallName {
				decisions = append(decisions, &genai.Part{FunctionResponse: fr})
			} else {
				tasks = append(tasks, &genai.Part{FunctionResponse: fr})
			}
		}

		// ADK excludes the entire confirmation message from the next model
		// request, so never place a task result in that same message.
		run := func(parts, subsequent []*genai.Part) bool {
			if len(parts) == 0 {
				return true
			}
			if err := ctx.Err(); err != nil {
				yield(nil, err)
				return false
			}
			supplied := make(map[string]bool, len(parts)+len(subsequent))
			for _, p := range parts {
				if p != nil && p.FunctionResponse != nil && p.FunctionResponse.ID != "" {
					supplied[p.FunctionResponse.ID] = true
				}
			}
			for _, p := range subsequent {
				if p != nil && p.FunctionResponse != nil && p.FunctionResponse.ID != "" {
					supplied[p.FunctionResponse.ID] = true
				}
			}
			opened := make(map[string]bool)
			d := &delivery{invocation: invocationID, tasks: subsequent}
			c := context.WithValue(ctx, deliveryKey{}, d)
			input := &genai.Content{Role: genai.RoleUser, Parts: parts}
			for event, err := range r.Run(c, userID, sessionID, input, cfg) {
				if len(subsequent) > 0 && err == nil && event != nil && !event.Partial && event.Author != "user" {
					for call := range event.FunctionCalls() {
						if call.Name == toolconfirmation.FunctionCallName && call.ID != "" {
							opened[call.ID] = true
						}
					}
					for _, id := range event.LongRunningToolIDs {
						if id != "" && !supplied[id] {
							opened[id] = true
						}
					}
					for fr := range event.FunctionResponses() {
						if fr.ID == "" {
							continue
						}
						if (fr.Name == "task_wait" || fr.Name == "task") && fr.Response["status"] == "pending" {
							opened[fr.ID] = true
						} else {
							delete(opened, fr.ID)
						}
					}
				}
				if !yield(event, err) || err != nil || (event != nil && event.ErrorCode != "") {
					return false
				}
			}
			// If Phase 1 (decisions) suspended on new pending calls (new
			// confirmations, task_wait, or delegations), stop cleanly before
			// attempting Phase 2 so ADK does not reject Phase 2 with ErrInvalidReply.
			return len(opened) == 0
		}
		if run(decisions, tasks) {
			run(tasks, nil)
		}
	}
}

func checkInput(ctx agent.InvocationContext, msg *genai.Content) (*genai.Content, error) {
	// Nested agents can inherit the parent context. Leave ordinary prompts
	// alone even when the parent is processing an approval.
	hasResponse := false
	for _, p := range msg.Parts {
		if p != nil && p.FunctionResponse != nil {
			hasResponse = true
			break
		}
	}
	if !hasResponse {
		return nil, nil
	}
	d, _ := ctx.Value(deliveryKey{}).(*delivery)
	if d == nil {
		return nil, fmt.Errorf("%w: function replies require Resume", ErrInvalidReply)
	}
	if ctx.InvocationID() != d.invocation {
		return nil, fmt.Errorf("%w: different invocation", ErrInvalidReply)
	}
	// Native long-running calls can return no result at all. Host task_wait
	// can also finish synchronously, or ask for permission before it starts.
	pending := make(map[string]string)
	hostWait := make(map[string]bool)
	for ev := range ctx.Session().Events().All() {
		if ev.InvocationID != d.invocation {
			continue
		}
		if ev.Author == "user" {
			for fr := range ev.FunctionResponses() {
				delete(pending, fr.ID)
				delete(hostWait, fr.ID)
			}
			continue
		}
		for fr := range ev.FunctionResponses() {
			if fr.Name == "task" && hostWait[fr.ID] {
				// A delegation may end synchronously or require approval
				// before its child starts. Only a subsequent suspension
				// reopens that native call for the child's final answer.
				if fr.Response["status"] == "pending" && ev.Actions.SkipSummarization {
					pending[fr.ID] = fr.Name
				} else {
					delete(pending, fr.ID)
				}
				continue
			}
			if fr.Name != "task_wait" || !hostWait[fr.ID] {
				continue
			}
			_, failed := fr.Response["error"]
			switch {
			case failed || ready(fr) || fr.Response["status"] == "error":
				delete(pending, fr.ID)
			case fr.Response["status"] == "pending":
				pending[fr.ID] = fr.Name
			}
		}
		if len(ev.LongRunningToolIDs) == 0 {
			continue
		}
		names := make(map[string]string)
		for call := range ev.FunctionCalls() {
			if names[call.ID] != "" {
				return nil, fmt.Errorf("%w: duplicate call ID", ErrInvalidReply)
			}
			names[call.ID] = call.Name
		}
		for _, id := range ev.LongRunningToolIDs {
			if id == "" || names[id] == "" || pending[id] != "" || hostWait[id] {
				return nil, fmt.Errorf("%w: ambiguous wait", ErrInvalidReply)
			}
			// ADK marks the original call long-running before checking
			// confirmation. Only the host's pending result proves that
			// task_wait actually registered a wait. Its confirmation
			// placeholder can appear before or after the control call.
			if names[id] == "task_wait" {
				hostWait[id] = true
				continue
			}
			if names[id] == "task" {
				// A native LRO may produce no response at all.
				hostWait[id] = true
			}
			pending[id] = names[id]
		}
	}
	suppliedTasks := false
	for _, group := range [][]*genai.Part{msg.Parts, d.tasks} {
		for _, part := range group {
			if part == nil || part.FunctionResponse == nil {
				return nil, ErrInvalidReply
			}
			fr := part.FunctionResponse
			if fr.ID == "" || fr.Name == "" || pending[fr.ID] != fr.Name {
				return nil, fmt.Errorf("%w: unknown or repeated call", ErrInvalidReply)
			}
			delete(pending, fr.ID)
			if fr.Name == toolconfirmation.FunctionCallName {
				if _, ok := fr.Response["confirmed"].(bool); !ok {
					return nil, fmt.Errorf("%w: missing decision", ErrInvalidReply)
				}
			} else {
				if !ready(fr) {
					return nil, fmt.Errorf("%w: task not ready", ErrInvalidReply)
				}
				suppliedTasks = true
			}
		}
	}
	for _, name := range pending {
		if name == toolconfirmation.FunctionCallName || suppliedTasks {
			return nil, fmt.Errorf("%w: incomplete replies", ErrInvalidReply)
		}
	}
	d.waiting = len(pending) != 0 || len(d.tasks) != 0
	return nil, nil
}

func ready(fr *genai.FunctionResponse) bool {
	if fr.Response["status"] == "ready" {
		return true
	}
	// Only the trusted task_wait adapter can deliver a host task snapshot.
	// Other long-running functions must supply the native completion marker.
	id, _ := fr.Response["id"].(string)
	if fr.Name != "task_wait" || id == "" {
		return false
	}
	switch fr.Response["status"] {
	case "completed", "failed", "canceled":
		return true
	}
	return false
}

func afterTool(ctx agent.Context, _ tool.Tool, _, _ map[string]any, _ error) (map[string]any, error) {
	d, _ := ctx.Value(deliveryKey{}).(*delivery)
	if d != nil && d.waiting && ctx.InvocationID() == d.invocation && ctx.ToolConfirmation() != nil {
		ctx.Actions().SkipSummarization = true
	}
	return nil, nil
}
