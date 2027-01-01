package hosttools

import (
	"encoding/json"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
)

// Only the listed local tools own their JSON envelope. Never promote an
// extension's text, a truncated preview or private ADK/host metadata to
// response fields. Keep the string form if JSON conversion would lose a
// number, so history replay cannot round a version or record ID.
func structuredResult(p harness.PermissionRequest, preview string) map[string]any {
	if !p.TrustedBuiltin || p.MCPTool != "" || p.MCPServer != "" {
		return nil
	}
	switch p.ToolName {
	case "secret_read", "secret_manage", "execute", "bash", "read_file", "write_file", "edit_file", "str_replace",
		"skill_run", "skill_inspect", "skill_edit", "skill_manage", "schedule_manage", "schedule_read":
	default:
		return nil
	}
	data := []byte(preview)
	if !toolargs.ADKObject(data, false) {
		return nil
	}
	var fields map[string]any
	if json.Unmarshal(data, &fields) != nil || len(fields) == 0 {
		return nil
	}
	for key := range fields {
		k := strings.ToLower(key)
		if strings.HasPrefix(k, "deerflow_") || strings.HasPrefix(k, "adk_") {
			return nil
		}
	}
	return fields
}
