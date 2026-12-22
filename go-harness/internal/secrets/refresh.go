package secrets

import (
	"context"
	"encoding/json"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
)

// RefreshBindings identifies the entire authority of a repeatable command
// write-back. A command without named inputs could create arbitrary secrets.
// New command fields require review before they can share this grant.
func RefreshBindings(p harness.PermissionRequest) map[string]string {
	if !p.TrustedBuiltin || (p.ToolName != "execute" && p.ToolName != "bash") ||
		p.MCPServer != "" || p.MCPTool != "" || p.ExternalACPParentID != "" ||
		p.CredentialScope != nil || p.CredentialTarget != "" || p.RequiresHuman || p.OnceOnly {
		return nil
	}
	fields, ok := toolargs.Object(p.Arguments)
	if !ok || string(fields["secret_out"]) != "true" {
		return nil
	}
	for key := range fields {
		switch key {
		case "secrets", "secret_out":
		case "script", "executable", "args", "timeout_seconds":
			if p.ToolName != "execute" {
				return nil
			}
		case "command", "description", "timeout":
			if p.ToolName != "bash" {
				return nil
			}
		default:
			return nil
		}
	}
	var bindings map[string]string
	if _, ok := toolargs.Object(fields["secrets"]); !ok || json.Unmarshal(fields["secrets"], &bindings) != nil ||
		len(bindings) == 0 || ValidateBindings(bindings) != nil {
		return nil
	}
	return bindings
}

type refreshKey struct{}

// RestrictWriteBack binds the output filter to this dispatch, including
// the first call for which the user chose the narrower session grant.
func RestrictWriteBack(ctx context.Context, bindings map[string]string) context.Context {
	return context.WithValue(ctx, refreshKey{}, func(name string) bool {
		for _, bound := range bindings {
			if bound == name {
				return true
			}
		}
		return false
	})
}

func WriteBackFilter(ctx context.Context) func(string) bool {
	filter, _ := ctx.Value(refreshKey{}).(func(string) bool)
	return filter
}
