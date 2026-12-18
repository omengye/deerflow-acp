package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sort"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// The connection's exact decisions are the sole source for both reuse and
// revocation. Never turn an interactive choice into a configured matcher.
type permissionKey struct {
	owner, session, workspace string
	version                   int64
	digest                    [sha256.Size]byte
}

func approvalKey(owner string, x harness.Session, p harness.PermissionRequest) (permissionKey, error) {
	// Call identifiers change across runs. Retain all authority-bearing fields,
	// including the tool origin, constructor identity and credential scope.
	p.ID, p.RunID, p.ToolCallID, p.SessionID = "", "", "", ""
	raw, err := json.Marshal(p)
	if err != nil {
		return permissionKey{}, err
	}
	return permissionKey{owner, x.ID, x.CWD, x.ConfigVersion, sha256.Sum256(raw)}, nil
}

type permissionChoice struct {
	id, tool string
	decision harness.PermissionDecision
}

// RememberedPermission is safe to show in the local settings UI. Neither the
// original arguments nor an argument digest are exposed.
type RememberedPermission struct {
	ID        string                   `json:"id"`
	SessionID string                   `json:"session_id"`
	Tool      string                   `json:"tool"`
	Action    harness.PermissionAction `json:"action"`
}

func (s *Service) RememberedPermissions() []RememberedPermission {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]RememberedPermission, 0)
	for key, choice := range s.decisions {
		if choice.decision == harness.AllowAlways {
			list = append(list, RememberedPermission{choice.id, key.session, choice.tool, harness.PermissionActionAllow})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list
}

// RevokePermissions removes one allowance or all allowances if id is empty.
// User rejections remain in force until the connection or configuration changes.
func (s *Service) RevokePermissions(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := false
	for key, choice := range s.decisions {
		if choice.decision == harness.AllowAlways && (id == "" || choice.id == id) {
			delete(s.decisions, key)
			removed = true
		}
	}
	return removed
}

func (s *Service) clearDecisions(owner, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.decisions {
		if key.owner == owner && (id == "" || key.session == id) {
			delete(s.decisions, key)
		}
	}
}

// Only a fresh, interactive answer may populate the cache. In particular a
// concurrent revocation cannot be undone when a cache hit finishes.
func (s *Service) choosePermission(ctx context.Context, owner string, x harness.Session, p harness.PermissionRequest, approve harness.PermissionHandler) (harness.PermissionDecision, *permissionKey, error) {
	policy := evaluatePermissionPolicy(s.PermissionMode, s.PermissionRules, x, p)
	var remember *permissionKey
	decision := policy.decision
	if policy.cacheable {
		key, err := approvalKey(owner, x, p)
		if err != nil {
			return "", nil, err
		}
		s.mu.Lock()
		choice, found := s.decisions[key]
		s.mu.Unlock()
		if found {
			decision = choice.decision
		} else {
			remember = &key
		}
	} else {
		p.OnceOnly = true
	}
	decision, err := resolveToolPermission(ctx, p, decision, decision != "", approve)
	if err != nil {
		return "", nil, err
	}
	if ctx.Err() != nil {
		return harness.PermissionCancelled, nil, ctx.Err()
	}
	switch decision {
	case harness.AllowAlways:
		if x.TeamControlled() {
			decision = harness.RejectOnce
		} else if p.OnceOnly {
			decision = harness.AllowOnce
		}
	case harness.RejectAlways:
		if p.OnceOnly {
			decision = harness.RejectOnce
		}
	case harness.AllowOnce, harness.RejectOnce, harness.PermissionCancelled:
	default:
		return harness.RejectOnce, nil, executionInvalid("invalid permission decision")
	}
	return decision, remember, nil
}

func (s *Service) rememberPermission(ctx context.Context, key *permissionKey, p harness.PermissionRequest, decision harness.PermissionDecision) {
	if key == nil || decision != harness.AllowAlways && decision != harness.RejectAlways {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if s.decisions == nil {
		s.decisions = make(map[permissionKey]permissionChoice)
	}
	name := p.ToolName
	if p.MCPServer != "" && p.MCPTool != "" {
		name = "mcp:" + p.MCPServer + "/" + p.MCPTool
	}
	s.decisions[*key] = permissionChoice{NewID(), name, decision}
}
