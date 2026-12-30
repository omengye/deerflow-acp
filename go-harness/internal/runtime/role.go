package runtime

import (
	"errors"
	"fmt"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

var errRoleChanged = errors.New("session role binding changed")

func (s *Service) validateSessionRole(x harness.Session) error {
	if x.Team != nil && x.Team.BindingID == "" {
		return fmt.Errorf("%w: pending team binding", harness.ErrPermissionDenied)
	}
	if x.Role == "" && x.Team == nil {
		return nil
	}
	resolver, ok := s.Engine.(harness.SessionResolver)
	if !ok {
		return fmt.Errorf("%w: missing session resolver", harness.ErrInvalidInput)
	}
	actual, err := resolver.ResolveSession(x)
	if err != nil {
		return errors.Join(errRoleChanged, err)
	}
	// The same role revision on a restarted host can see a different
	// deployment policy. Do not let that enlarge an existing binding.
	changedPolicy := x.Team != nil && (actual.Team == nil || actual.Team.ToolPolicyDigest != x.Team.ToolPolicyDigest || actual.Team.SkillPolicyDigest != x.Team.SkillPolicyDigest || x.Team.ReadFile && !actual.Team.ReadFile)
	if changedPolicy || actual.RoleRevision != x.RoleRevision || actual.RouteRevision != x.RouteRevision || actual.Model != x.Model || actual.ReasoningEffort != x.ReasoningEffort {
		return fmt.Errorf("%w: %w: role_changed", harness.ErrExecutionUnresumable, errRoleChanged)
	}
	return nil
}
