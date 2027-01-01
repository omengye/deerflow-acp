package eino

import (
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

type sessionToolPolicy struct {
	session    harness.Session
	host, role harness.ToolPolicy
}

func sessionTools(x harness.Session, host, role harness.ToolPolicy) *sessionToolPolicy {
	if x.Team == nil && x.Role == "" {
		return nil
	}
	return &sessionToolPolicy{x, host, role}
}
func (p *sessionToolPolicy) allows(name string, builtin bool, server, original string) bool {
	return p == nil || allowSessionTool(p.session, p.host, p.role, name, builtin, server, original)
}

func allowSessionTool(x harness.Session, host, role harness.ToolPolicy, name string, builtin bool, server, original string) bool {
	return interaction.AllowSessionTool(x, host, role, name, builtin, server, original)
}
