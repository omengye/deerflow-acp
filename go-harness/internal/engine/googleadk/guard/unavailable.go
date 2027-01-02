package guard

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// ADK calls BeforeTool for a missing name with an inert placeholder. Only
// answer a fresh call when the host and the model's tool inventory agree it
// was unavailable. A changed declaration, lost grant or revoked MCP binding
// must still fail the attempt.
func (g *Guard) unavailable(ctx agent.Context, item tool.Tool, c call, err error) bool {
	p := c.request
	if err != harness.ErrPermissionDenied || ctx.Err() != nil || ctx.ToolConfirmation() != nil || p.ToolCallID == "" ||
		p.ToolName != item.Name() || p.TrustedBuiltin || p.MCPServer != "" || p.MCPTool != "" || item.IsLongRunning() {
		return false
	}
	_, declared := item.(interface {
		Declaration() *genai.FunctionDeclaration
	})
	_, offered := g.definitions.Load(p.ToolName)
	return !declared && !offered
}

func (g *Guard) rejectUnavailable(ctx agent.Context, c call) (map[string]any, error) {
	const message = "Tool failed: this tool is not available to this agent. No operation was performed. Use only tools in the current tool list."
	id, err := g.callIdentity(ctx.AgentName(), ctx.InvocationID(), c.request)
	if err != nil {
		return nil, g.fail(err)
	}
	c.identity = id
	// There is no schema to validate or safely display this input.
	c.request.Arguments = json.RawMessage("{}")
	c.receipt = &harness.ToolReceipt{State: harness.ReceiptNotExecuted, FailureCode: "unavailable", Error: message, AgentRecoverable: true}
	c.content = []harness.Content{{Type: "text", Text: message}}
	if err = g.emit(ctx, c, "tool_start", "pending"); err != nil {
		return nil, g.fail(err)
	}
	// A failed selection counts toward the run's limit, without dispatch or
	// permission consumption. Keep the negative receipt even at the limit.
	if err = g.reserveTool(ctx, &c, ""); err != nil {
		return nil, g.failBeforeDispatch(ctx, c, err)
	}
	cleanup := context.WithoutCancel(ctx)
	if err = errors.Join(g.settleTool(cleanup, c), g.emit(cleanup, c, "tool_end", "failed")); err != nil {
		return nil, g.fail(err)
	}
	return map[string]any{"error": message}, nil
}

// Local extensions return their typed terminal errors as tool feedback. Only
// add the host failure marker to an already masked and committed diagnostic.
// Builtins and remote endpoints have their own result and redaction policies.
func (g *Guard) localFailure(c call) map[string]any {
	p, r := c.request, c.receipt
	if p.TrustedBuiltin || p.ToolName == "host_opencli" || c.source != (Source{}) || p.MCPServer != "" || p.MCPTool != "" ||
		r == nil || !r.AgentRecoverable || r.State != harness.ReceiptFailed {
		return nil
	}
	if len(r.Error) > 2048 || !g.ReserveInline(len(r.Error)) {
		return map[string]any{"error": "Tool failed: terminal failure reported. Inspect affected state before retrying."}
	}
	return map[string]any{"error": "Tool failed: " + r.Error}
}

// toolFailureResponse returns bounded, masked diagnostic output to the model
// after a certified or uncertain tool failure (such as non-zero execute/bash/
// skill_run exit or MCP IsError), preserving the exact tool_end receipt state.
func (g *Guard) toolFailureResponse(c call) map[string]any {
	p, r := c.request, c.receipt
	if r == nil || p.MCPServer == "agent-team" || p.ToolName == "host_opencli" || p.ToolName == "skill_manage" {
		return nil
	}
	var outputs []string
	// c.content has pre-recorded tool output parts followed by the appended
	// receipt error text at the last element.
	if len(c.content) > 1 {
		for _, part := range c.content[:len(c.content)-1] {
			if part.Type == "text" && part.Text != "" {
				outputs = append(outputs, part.Text)
			}
		}
	}
	joined := strings.Join(outputs, "\n\n")
	if joined == "" && r.State != "" && r.State != harness.ReceiptUncertain {
		return nil
	}
	msg := secrets.MaskOutput(r.Error)
	if len(msg) > 2048 {
		end := 2048
		for end > 0 && !utf8.RuneStart(msg[end]) {
			end--
		}
		msg = msg[:end] + "..."
	}
	var header string
	switch r.State {
	case harness.ReceiptFailed:
		header = "Tool failed: " + msg + "\nThe tool execution has ended. Partial effects may have occurred; inspect the output and any affected state before retrying. Do not assume a rollback."
	case "", harness.ReceiptUncertain:
		header = "Tool failed: " + msg + "\nExecution outcome and effects are unconfirmed. Partial effects may have occurred, and this result is not proof of success, failure without effects, or rollback. Inspect available evidence and affected state before deciding whether another attempt is appropriate."
	default:
		header = "Tool failed: " + msg
	}
	if joined == "" {
		return map[string]any{"error": header}
	}
	preview := boundFailureOutput(g, joined)
	return map[string]any{"error": header + "\nTool output: " + preview}
}

func boundFailureOutput(g *Guard, text string) string {
	if len(text) <= 8<<10 && g.ReserveInline(len(text)) {
		return text
	}
	head, tail := 3<<10, 1<<10
	if !g.ReserveInline(head + tail) {
		head, tail = 1<<10, 512
		g.ReserveInline(head + tail)
	}
	if head+tail >= len(text) {
		return text
	}
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail > 0 && !utf8.RuneStart(text[len(text)-tail]) {
		tail--
	}
	return text[:head] + "\n[... omitted ...]\n" + text[len(text)-tail:]
}
