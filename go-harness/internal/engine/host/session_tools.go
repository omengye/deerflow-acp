package host

import (
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

func allowSessionTool(x harness.Session, host, role harness.ToolPolicy, name string, builtin bool, server, original string) bool {
	return interaction.AllowSessionTool(x, host, role, name, builtin, server, original)
}
