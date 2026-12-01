package deerflow

import (
	"context"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
	"github.com/omengye/deerflow-acp/go-harness/internal/tools"
)

type memoryClarification struct {
	Status    string                  `json:"status"`
	Question  string                  `json:"question,omitempty"`
	Proposals []memoryProposalPreview `json:"proposals,omitempty"`
}

// The foreground model can request a decision and suggest retrieval IDs. It
// cannot supply the user message, authorize a mutation, or choose its contents.
func runSemanticMemory(ctx context.Context, store *memory.Store, req harness.RunRequest, cfg Config, name string, hints tools.SemanticMemoryInput, judge memorySemanticJudge) (result any, err error) {
	defer func() {
		if errors.Is(err, harness.ErrInvalidInput) || errors.Is(err, harness.ErrPermissionDenied) ||
			errors.Is(err, memory.ErrSourceSnapshotMissing) || errors.Is(err, memory.ErrSourceSuperseded) ||
			errors.Is(err, memory.ErrVersionConflict) || errors.Is(err, memory.ErrSourcePolicyMissing) {
			err = harness.MarkToolNotExecuted(err)
		}
	}()
	auth, err := store.InputSnapshot(ctx, req.RunID, req.InputID)
	if err != nil {
		return nil, err
	}
	if !auth.Writable || auth.SessionID != req.Session.ID || auth.ProfileID != cfg.memoryGlobalID {
		return nil, harness.ErrPermissionDenied
	}
	if auth.WritePolicy != memory.WritePolicy {
		return nil, memory.ErrSourcePolicyMissing
	}
	scopes := make(map[memory.ScopeKind]memory.Scope, len(auth.Scopes))
	for kind := range auth.Scopes {
		if kind != memory.GlobalScope && kind != memory.WorkspaceScope {
			continue
		}
		scope, err := memoryRunScope(cfg, req, harness.MemoryScope(kind))
		if err != nil {
			return nil, err
		}
		scopes[kind] = scope
	}
	preview := func(candidates []memory.SemanticCandidate) ([]memoryProposalPreview, error) {
		var rows []memoryProposalPreview
		for _, candidate := range candidates {
			row, err := reviewMemoryProposal(ctx, store, scopes, candidate)
			if err != nil {
				return nil, err
			}
			rows = append(rows, row)
		}
		return rows, nil
	}
	receipt, err := store.SemanticInputReceipt(ctx, auth)
	if err == nil {
		return semanticMemoryReceipt(ctx, store, req, cfg, receipt)
	}
	if !errors.Is(err, harness.ErrNotFound) {
		return nil, err
	}
	existing, err := store.SemanticInputCandidates(ctx, auth)
	if err != nil {
		return nil, err
	}
	if len(existing) != 0 {
		rows, err := preview(existing)
		status := "no_change"
		for _, p := range rows {
			if p.Status == "pending" {
				status = "needs_clarification"
				break
			}
		}
		return memoryClarification{Status: status, Proposals: rows}, err
	}
	disposition, err := store.SemanticInputDisposition(ctx, auth)
	if err != nil {
		return nil, err
	}
	if disposition == "no_change" || disposition == "resolved" {
		return map[string]string{"status": "no_change"}, nil
	}
	pending, err := store.PendingSemanticCandidates(ctx, auth)
	if err != nil {
		return nil, err
	}
	in := memorySemanticInput{CurrentUser: strings.TrimSuffix(auth.Text, "\n")}
	reviewed, err := preview(pending)
	if err != nil {
		return nil, err
	}
	for _, p := range reviewed {
		in.Candidates = append(in.Candidates, memorySemanticCandidate{ID: p.ID, Action: p.Decision.Action, Scope: string(p.Decision.Scope), FactID: p.Decision.FactID, TargetContent: p.TargetContent, Content: p.Decision.Content})
	}
	if hints.IncludePrevious || len(pending) > 0 {
		in.Sources, err = semanticPreviousSources(ctx, store, auth)
		if err != nil {
			return nil, err
		}
	}
	if hints.IncludeDocument || hints.SourceToolCallID != "" {
		doc, err := store.SemanticToolSource(ctx, auth, hints.SourceToolCallID)
		if errors.Is(err, harness.ErrNotFound) {
			return map[string]string{"status": "needs_document_source"}, nil
		}
		if err != nil {
			return nil, err
		}
		in.Sources = append(in.Sources, memorySemanticSource{ID: doc.Ref, Kind: "external", Text: doc.Text})
	}
	in.Facts, err = semanticContextFacts(ctx, store, req, cfg, hints.FactIDs)
	if err != nil {
		return nil, err
	}
	d, err := judge(ctx, in)
	if err != nil {
		return nil, err
	}
	if d.SourceKind == "external" && (d.Action == "remember" || d.Action == "update") {
		d = memorySemanticResult{Action: "clarify", Options: []memorySemanticResult{d}}
	}
	// Each foreground tool keeps its own permission and receipt boundary,
	// including when a chat reply confirms a previously proposed deletion.
	effect := d.Action
	if effect == "confirm" {
		for _, candidate := range pending {
			if candidate.ID == d.CandidateID {
				effect = candidate.Decision.Action
				break
			}
		}
	}
	required := ""
	switch effect {
	case "forget":
		required = "forget_memory"
	case "create", "remember", "update":
		required = "remember_memory"
	}
	if required != "" && name != required {
		return map[string]string{"status": "needs_tool", "tool": required}, nil
	}
	var expand []string
	for _, choice := range append([]memorySemanticResult{d}, d.Options...) {
		for _, fact := range in.Facts {
			if choice.Action == "update" && choice.FactID == fact.ID && fact.Truncated {
				expand = append(expand, fact.ID)
			}
		}
	}
	if len(expand) > 0 {
		return struct {
			Status  string   `json:"status"`
			FactIDs []string `json:"fact_ids"`
		}{"needs_target_context", expand}, nil
	}
	switch d.Action {
	case "noop":
		return map[string]string{"status": "no_change"}, store.RecordSemanticNoChange(ctx, auth)
	case "clarify":
		request := memoryClarification{Status: "needs_clarification", Question: d.Question}
		if len(d.Options) == 0 {
			return request, store.RecordSemanticNoChange(ctx, auth)
		}
		var options []memory.SemanticDecision
		for _, option := range d.Options {
			options = append(options, semanticDecision(option, in.Facts))
		}
		proposals, err := store.ProposeSemanticChoices(ctx, auth, options)
		if err != nil {
			return nil, err
		}
		request.Proposals, err = preview(proposals)
		return request, err
	case "confirm", "cancel":
		for _, p := range pending {
			if p.ID == d.CandidateID {
				scope, err := memoryRunScope(cfg, req, harness.MemoryScope(p.Decision.Scope))
				if err != nil {
					return nil, err
				}
				return store.ResolveSemanticCandidate(ctx, auth, scope, p.ID, d.Action == "confirm")
			}
		}
		return nil, harness.ErrNotFound
	case "remember", "update", "forget":
		decision := semanticDecision(d, in.Facts)
		scope, err := memoryRunScope(cfg, req, harness.MemoryScope(decision.Scope))
		if err != nil {
			return nil, err
		}
		receipt, err := store.ApplySemantic(ctx, auth, scope, decision)
		if err != nil {
			return nil, err
		}
		return semanticMemoryReceipt(ctx, store, req, cfg, receipt)
	default:
		return nil, harness.ErrInvalidInput
	}
}

func semanticDecision(d memorySemanticResult, facts []memorySemanticFact) memory.SemanticDecision {
	action := d.Action
	if action == "remember" {
		action = "create"
	}
	decision := memory.SemanticDecision{Action: action, Scope: memory.ScopeKind(d.Scope), Category: d.Category,
		Content: d.Content, FactID: d.FactID, SourceKind: d.SourceKind, SourceInputID: d.SourceID, Verbatim: d.Mode == "verbatim"}
	if d.SourceKind == "external" {
		decision.SourceRef = d.SourceID
		decision.SourceInputID = ""
	}
	if decision.SourceKind == "" {
		decision.SourceKind = "current_user"
	}
	for _, f := range facts {
		if f.ID == d.FactID && f.Scope == d.Scope {
			decision.ExpectedRevision = f.Revision
			break
		}
	}
	return decision
}

func semanticMemoryReceipt(ctx context.Context, store *memory.Store, req harness.RunRequest, cfg Config, receipt memory.Receipt) (any, error) {
	if receipt.FactID == "" || receipt.Status == "forgotten" {
		return receipt, nil
	}
	scope, err := memoryRunScope(cfg, req, harness.MemoryScope(receipt.Scope))
	if err != nil {
		return nil, err
	}
	head, err := store.Get(ctx, scope, receipt.FactID)
	if errors.Is(err, harness.ErrNotFound) || err == nil && head.Revision != receipt.Revision {
		return receipt, nil
	}
	if err != nil {
		return nil, err
	}
	return struct {
		memory.Receipt
		Content string `json:"content"`
	}{receipt, head.Content}, nil
}

func semanticPreviousSources(ctx context.Context, store *memory.Store, auth memory.InputSnapshot) ([]memorySemanticSource, error) {
	previous, err := store.PreviousUserMemoryInput(ctx, auth)
	if errors.Is(err, harness.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sources := []memorySemanticSource{{ID: previous.InputID, Kind: "previous_user", Text: strings.TrimSuffix(previous.Text, "\n")}}
	answer, err := store.PreviousAssistantMemoryText(ctx, auth)
	if errors.Is(err, harness.ErrNotFound) {
		return sources, nil
	}
	if err != nil {
		return nil, err
	}
	return append(sources, memorySemanticSource{ID: previous.InputID, Kind: "previous_assistant", Text: answer}), nil
}

func semanticContextFacts(ctx context.Context, store *memory.Store, req harness.RunRequest, cfg Config, hints []string) ([]memorySemanticFact, error) {
	if len(hints) > 12 {
		return nil, harness.ErrInvalidInput
	}
	for _, id := range hints {
		if len(id) == 0 || len(id) > 256 {
			return nil, harness.ErrInvalidInput
		}
	}
	query := strings.TrimSpace(memoryQuery(req.Input))
	var result []memorySemanticFact
	for _, kind := range []harness.MemoryScope{harness.MemoryGlobal, harness.MemoryWorkspace} {
		scope, err := memoryRunScope(cfg, req, kind)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]bool)
		add := func(f memory.Fact, full bool) {
			if !seen[f.ID] {
				seen[f.ID] = true
				content, truncated := f.Content, false
				if !full {
					content, truncated = memoryPreview(f.Content, 1024)
				}
				result = append(result, memorySemanticFact{ID: f.ID, Scope: string(kind), Revision: f.Revision, Category: f.Category, Content: content, Truncated: truncated})
			}
		}
		for _, id := range hints {
			fact, err := store.Get(ctx, scope, id)
			if errors.Is(err, harness.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			add(fact, true)
		}
		facts, err := store.Search(ctx, scope, query, 8)
		if err != nil {
			return nil, err
		}
		for _, f := range facts {
			add(f, false)
		}
		// A small personal profile fits as a whole, including facts expressed
		// in different terminology from the user's correction or forget request.
		page, err := store.List(ctx, scope, "", 8)
		if err != nil {
			return nil, err
		}
		if page.Next == "" {
			for _, f := range page.Facts {
				add(f, false)
			}
		}
	}
	return result, nil
}
