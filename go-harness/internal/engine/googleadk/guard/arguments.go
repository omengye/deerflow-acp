package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/genai"
)

type argumentKey struct{ invocation, author, id, name string }

// Only typed, host-authored validation errors are safe for the model. Never
// include rejected arguments in the receipt, audit trail or tool result.
func rejectedArguments(p harness.PermissionRequest, err error) (call, bool) {
	var stopped *harness.ToolNotExecutedError
	if !errors.As(err, &stopped) || !p.TrustedBuiltin || p.MCPServer != "" || p.MCPTool != "" {
		return call{}, false
	}
	var code, message string
	switch p.ToolName {
	case "skill_manage":
		if !errors.Is(err, harness.ErrInvalidInput) {
			return call{}, false
		}
		code, message = "invalid_request", "Invalid skill candidate request."
	case "execute", "bash":
		var invalid *harness.ToolArgumentError
		if !errors.As(err, &invalid) || (invalid.Code != "invalid_command_request" && invalid.Code != "invalid_command_arguments") {
			return call{}, false
		}
		code, message = invalid.Code, invalid.Message
	case "skill_edit", "skill_inspect", "skill_run":
		var unavailable *harness.SkillAvailabilityError
		var invalid *harness.SkillEditArgumentError
		switch {
		case errors.As(err, &unavailable):
			switch unavailable.Reason {
			case "installation_missing", "disabled", "source_unavailable":
				code = unavailable.Reason
			default:
				code = "not_in_snapshot"
			}
			message = unavailable.Error()
		case p.ToolName == "skill_edit" && errors.As(err, &invalid):
			code, message = "invalid_skill_edit_arguments", invalid.Error()
		case errors.Is(err, harness.ErrPermissionDenied):
			code, message = "permission", "Target or operation is not authorized."
		case errors.Is(err, harness.ErrInvalidInput):
			code, message = "invalid_skill_arguments", "Invalid skill arguments, file format, match count or credential-bearing content."
		case errors.Is(err, harness.ErrNotFound):
			code, message = "not_found", "Installed skill or edit ID not found."
		case errors.Is(err, harness.ErrSkillConflict):
			code, message = "skill_conflict", "The installed baseline changed. Start a new ordinary turn."
		default:
			return call{}, false
		}
	default:
		return call{}, false
	}
	p.Arguments = json.RawMessage("{}")
	return call{request: p, receipt: &harness.ToolReceipt{State: harness.ReceiptNotExecuted, FailureCode: code, Error: message, AgentRecoverable: true}, content: []harness.Content{{Type: "text", Text: message}}}, true
}

type argumentBytes struct {
	wire string
	// The host may have transformed the model input before persisting
	// an intent. Never send that representation back through the model.
	approvedSkill []byte
}

// Capture only the active provider batch. Delegation uses the ADK-native
// argument map as its durable identity. Secret management is always sealed.
func (g *Guard) captureArguments(invocation, author, id, name, raw string) {
	if name != "secret_manage" && name != "task" && raw != "" {
		g.arguments.Store(argumentKey{invocation, author, id, name}, argumentBytes{wire: raw})
	}
}

// Wire formatting is usable only when the exact object survived conversion
// into ADK's map, including the original strict key and number checks.
func sameArguments(raw, canonical []byte, name string) bool {
	if !toolargs.ADKObject(raw, strings.HasPrefix(name, "mcp_")) {
		return false
	}
	var args map[string]any
	if json.Unmarshal(raw, &args) != nil {
		return false
	}
	encoded, err := json.Marshal(args)
	return err == nil && bytes.Equal(encoded, canonical)
}

type pendingArgumentReader interface {
	PendingPermissionArguments(context.Context, interaction.PermissionResume, harness.PermissionRequest) ([]byte, error)
}

func (g *Guard) recoverArguments(ctx agent.InvocationContext, address string, fc *genai.FunctionCall) error {
	hooks := interaction.FromContext(ctx)
	if hooks == nil {
		return nil
	}
	reader, ok := hooks.Broker.(pendingArgumentReader)
	if !ok {
		return nil
	}
	target, ok := hooks.Targets[address]
	if !ok || target.GrantID == "" || target.IntentID == "" || target.IntentVersion < 1 {
		return harness.ErrPermissionDenied
	}
	p := harness.PermissionRequest{SessionID: g.cfg.SessionID, RunID: g.cfg.RunID, ConfigVersion: g.cfg.ConfigVersion, ToolCallID: fc.ID, ToolName: fc.Name}
	saved, err := reader.PendingPermissionArguments(ctx, target, p)
	if err != nil {
		return err
	}
	canonical, err := json.Marshal(fc.Args)
	if err != nil {
		return err
	}
	key := argumentKey{ctx.InvocationID(), ctx.Agent().Name(), fc.ID, fc.Name}
	if fc.Name == "skill_run" {
		g.arguments.Store(key, argumentBytes{approvedSkill: saved})
	} else if sameArguments(saved, canonical, fc.Name) {
		g.captureArguments(key.invocation, key.author, key.id, key.name, string(saved))
	}
	return nil
}

// A secret that appeared while the UI was open cannot widen the original
// grant. Recompute the live skill plan first. Require every approved read to
// remain available with the same binding and every other field (including
// skill version, missing required secrets, credential scope and write-back)
// to remain unchanged. Only additional optional reads may be discarded.
func sameSkillScope(saved, current []byte) bool {
	type scope struct {
		fields map[string]json.RawMessage
		read   map[string]string
	}
	decode := func(data []byte) (scope, bool) {
		var s scope
		var version string
		var ok bool
		s.fields, ok = toolargs.Object(data)
		if !ok || json.Unmarshal(s.fields["pinned_version"], &version) != nil || version == "" {
			return s, false
		}
		plan, ok := toolargs.Object(s.fields["secret_plan"])
		if !ok {
			return s, false
		}
		if raw, exists := plan["read"]; exists {
			if !toolargs.RoundTrips(raw) || json.Unmarshal(raw, &s.read) != nil || s.read == nil {
				return s, false
			}
			delete(plan, "read")
		}
		var err error
		s.fields["secret_plan"], err = json.Marshal(plan)
		return s, err == nil
	}
	old, ok := decode(saved)
	if !ok {
		return false
	}
	live, ok := decode(current)
	if !ok || !maps.EqualFunc(old.fields, live.fields, func(x, y json.RawMessage) bool { return bytes.Equal(x, y) }) {
		return false
	}
	for name, v := range old.read {
		if v == "" || live.read[name] != v {
			return false
		}
	}
	return true
}
