package deerflow

import (
	"context"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
)

type memoryProposalPreview struct {
	memory.SemanticCandidate
	TargetContent *string `json:"target_content,omitempty"`
}

func reviewMemoryProposal(ctx context.Context, store *memory.Store, scopes map[memory.ScopeKind]memory.Scope, candidate memory.SemanticCandidate) (memoryProposalPreview, error) {
	row := memoryProposalPreview{SemanticCandidate: candidate}
	scope, ok := scopes[candidate.Decision.Scope]
	if !ok {
		return memoryProposalPreview{}, harness.ErrNotFound
	}
	if candidate.Status != "pending" || candidate.Decision.FactID == "" {
		return row, nil
	}
	fact, err := store.Get(ctx, scope, candidate.Decision.FactID)
	if err != nil && !errors.Is(err, harness.ErrNotFound) {
		return memoryProposalPreview{}, err
	}
	if err == nil && fact.Revision == candidate.Decision.ExpectedRevision {
		row.TargetContent = &fact.Content
	}
	return row, nil
}

// The authenticated management channel reviews a stored proposal. Its caller
// supplies neither the authorizing profile nor replacement text or scope.
func (c *Client) managementPendingMemory(ctx context.Context, r localhost.ManagementRequest) (any, error) {
	if c.service.Memory == nil || c.service.MemoryGlobalID == "" {
		return nil, managementInvalid("personal memory is unavailable")
	}
	var in struct {
		SessionID       string   `json:"session_id"`
		ProposalID      string   `json:"proposal_id"`
		ProposalIDs     []string `json:"proposal_ids"`
		ExpectedVersion int64    `json:"expected_version"`
	}
	fields := []string{"session_id"}
	switch r.Operation {
	case "memory.pending.list":
		fields = append(fields, "proposal_ids")
	case "memory.pending.get":
		fields = append(fields, "proposal_id")
	default:
		fields = append(fields, "proposal_id", "expected_version")
	}
	if err := decodeManagement(r, &in, fields...); err != nil {
		return nil, err
	}
	id, err := managementID(r.Fields, "session_id")
	if err != nil {
		return nil, err
	}
	session, err := c.service.Store.ManagementSession(ctx, id)
	if err != nil {
		return nil, err
	}
	bound, err := c.managementMemoryScopes(session)
	if err != nil {
		return nil, err
	}
	var scopes []memory.Scope
	byKind := map[memory.ScopeKind]memory.Scope{}
	for _, item := range bound {
		if item.kind == harness.MemoryGlobal || item.kind == harness.MemoryWorkspace {
			scopes = append(scopes, item.scope)
			byKind[memory.ScopeKind(item.kind)] = item.scope
		}
	}
	store, profile := c.service.Memory, c.service.MemoryGlobalID
	if r.Operation == "memory.pending.list" {
		var proposals []memory.SemanticCandidate
		if _, targeted := r.Fields["proposal_ids"]; targeted {
			if len(in.ProposalIDs) == 0 || len(in.ProposalIDs) > 32 {
				return nil, managementInvalid("review requires one to thirty-two proposal IDs")
			}
			seen := make(map[string]bool, len(in.ProposalIDs))
			for _, id := range in.ProposalIDs {
				if id == "" || len(id) > 256 || strings.TrimSpace(id) != id || seen[id] {
					return nil, managementInvalid("invalid or duplicate proposal ID")
				}
				seen[id] = true
				row, getErr := store.GetManagedSemanticCandidate(ctx, session.ID, profile, scopes, id)
				if errors.Is(getErr, harness.ErrNotFound) {
					continue
				}
				if getErr != nil {
					return nil, getErr
				}
				proposals = append(proposals, row)
			}
		} else {
			proposals, err = store.ListManagedSemanticCandidates(ctx, session.ID, profile, scopes)
			if err != nil {
				return nil, err
			}
		}
		rows := make([]memoryProposalPreview, 0, len(proposals))
		for _, candidate := range proposals {
			row, err := reviewMemoryProposal(ctx, store, byKind, candidate)
			if err != nil {
				return nil, err
			}
			rows = append(rows, row)
		}
		return map[string]any{"proposals": rows}, nil
	}
	proposal, err := managementID(r.Fields, "proposal_id")
	if err != nil {
		return nil, err
	}
	var candidate memory.SemanticCandidate
	if r.Operation == "memory.pending.get" {
		candidate, err = store.GetManagedSemanticCandidate(ctx, session.ID, profile, scopes, proposal)
	} else if in.ExpectedVersion < 1 {
		return nil, managementInvalid("a decision requires the reviewed proposal version")
	} else {
		candidate, err = store.ResolveManagedSemanticCandidate(ctx, session.ID, profile, scopes, proposal, in.ExpectedVersion, r.Operation == "memory.pending.confirm")
	}
	if errors.Is(err, harness.ErrNotFound) {
		return nil, &localhost.ManagementError{Code: "proposal_not_found", Message: "proposal is unavailable in this session"}
	}
	if errors.Is(err, memory.ErrVersionConflict) {
		return nil, &localhost.ManagementError{Code: "proposal_conflict", Message: "proposal changed; reload before deciding"}
	}
	if err != nil {
		return nil, err
	}
	if r.Operation == "memory.pending.get" {
		row, err := reviewMemoryProposal(ctx, store, byKind, candidate)
		if err != nil {
			return nil, err
		}
		return map[string]any{"proposal": row}, nil
	}
	return map[string]any{"proposal": candidate}, nil
}
