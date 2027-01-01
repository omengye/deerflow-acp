package guard

import (
	"encoding/json"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

// Only after the host commits a certified failure may ADK return a bounded
// diagnostic to the model. The command output cannot establish the outcome.
func (g *Guard) openCLIFailure(c call) map[string]any {
	p := c.request
	if p.ToolName != "host_opencli" || !p.TrustedBuiltin || c.source != (Source{}) || p.MCPTool != "" || p.MCPServer != "" ||
		c.receipt == nil || !c.receipt.AgentRecoverable {
		return nil
	}
	var message string
	switch c.receipt.State {
	case harness.ReceiptNotExecuted:
		return map[string]any{"error": "Tool failed: OpenCLI is unavailable for this request. No command was executed."}
	case harness.ReceiptFailed:
		message = "Tool failed: OpenCLI execution ended. Partial effects may have occurred. Inspect the output and affected state before retrying."
	case harness.ReceiptNoEffect:
		message = "Tool failed: OpenCLI diagnostic failed."
	default:
		return nil
	}
	response := map[string]any{"error": message}
	// A host text result precedes the receipt's error text. Never pass the
	// raw error, launcher configuration or arbitrary JSON fields to ADK.
	if len(c.content) != 2 || c.content[0].Type != "text" || len(c.content[0].Text) > 8<<10 {
		return response
	}
	var info struct {
		Confirmed bool   `json:"termination_confirmed"`
		ExitCode  *int   `json:"exit_code"`
		Stderr    string `json:"stderr"`
		Stdout    string `json:"stdout"`
	}
	if json.Unmarshal([]byte(c.content[0].Text), &info) != nil || !info.Confirmed || !g.ReserveInline(len(c.content[0].Text)) {
		return response
	}
	response["termination_confirmed"] = true
	if info.ExitCode != nil {
		response["exit_code"] = *info.ExitCode
	}
	response["stderr"], response["stdout"] = secrets.MaskOutput(info.Stderr), secrets.MaskOutput(info.Stdout)
	return response
}
