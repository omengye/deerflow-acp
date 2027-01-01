// Package goalflow binds one foreground attempt to the ADK scheduler.
// The host owns durable verdicts. Only ADK schedules model and tool steps.
package goalflow

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/agent/workflowagent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/workflow"
	"google.golang.org/genai"
)

// Plan belongs to a single admitted run. Evaluate returns a non-empty
// suggestion only after atomically committing a bounded continuation.
type Plan struct {
	Continuations, Limit int
	Evaluate             func(context.Context, string) (string, error)
}

// New keeps the same lead identity for model events, confirmation ingress
// and task delivery. The dynamically scheduled chat implementation is not
// a transferable subagent. Its input comes from ADK session history.
func New(cfg llmagent.Config, p *Plan) (agent.Agent, error) {
	if p == nil {
		return llmagent.New(cfg)
	}
	if p.Evaluate == nil || p.Continuations < 0 || p.Continuations > p.Limit {
		return nil, harness.ErrExecutionConflict
	}
	cfg.Mode = llmagent.ModeChat
	cfg.DisallowTransferToParent, cfg.DisallowTransferToPeers = true, true
	chat, err := llmagent.New(cfg)
	if err != nil {
		return nil, err
	}
	child, err := workflow.NewAgentNode(chat, workflow.NodeConfig{})
	if err != nil {
		return nil, err
	}
	var step atomic.Int64
	step.Store(int64(p.Continuations))
	var answer atomic.Pointer[string]
	lead := workflow.NewDynamicNode("goal_turn", func(c agent.Context, _ any, _ func(*session.Event) error) (any, error) {
		answer.Store(nil)
		// Reusing a dynamic run ID would return the previous child's cached
		// answer. A resumed approval stays on the same durable step.
		result, err := workflow.RunNode[any](c, child, nil, workflow.WithRunID(fmt.Sprintf("turn-%d", step.Load())), workflow.WithRaiseOnWait())
		if err != nil {
			return nil, err
		}
		if text, ok := result.(string); ok && strings.TrimSpace(text) != "" {
			answer.Store(&text)
		}
		// The child already emitted the answer. Avoid a second, content-free
		// event after it: the host captures conversation turns at that boundary.
		return nil, nil
	}, workflow.NodeConfig{})
	judge := workflow.NewEmittingFunctionNode("goal_judge", func(c agent.Context, _ any, emit func(*session.Event) error) (any, error) {
		final := answer.Swap(nil)
		if final == nil {
			return nil, nil
		}
		if err := c.Err(); err != nil {
			return nil, err
		}
		next, err := p.Evaluate(c, *final)
		if err != nil || next == "" {
			return nil, err
		}
		if strings.TrimSpace(next) == "" || step.Add(1) > int64(p.Limit) {
			return nil, harness.ErrExecutionConflict
		}
		if err := c.Err(); err != nil {
			return nil, err
		}
		// The judge owns this event. ADK projects its suggestion as untrusted
		// context before budget estimation and keeps it through an interruption.
		ev := session.NewEvent(c, c.InvocationID())
		ev.Author = "goal_judge"
		ev.Content = genai.NewContentFromText(next, genai.RoleUser)
		ev.Routes = []string{"continue"}
		return nil, emit(ev)
	}, workflow.NodeConfig{})
	edges := []workflow.Edge{
		{From: workflow.Start, To: lead},
		{From: lead, To: judge},
		{From: judge, To: lead, Route: workflow.StringRoute("continue")},
	}
	return workflowagent.New(workflowagent.Config{Name: chat.Name(), Edges: edges})
}
