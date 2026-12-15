package deerflow

import (
	"context"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	"github.com/omengye/deerflow-acp/go-harness/internal/skills/evolution"
)

func TestManagementActivityExcludesManualDraftsAndRetiredOperations(t *testing.T) {
	c, _ := skillEvolutionClient(t)
	p := submitSkillEdit(t, c, "manual-draft", "Historical candidate instructions")
	for _, operation := range []string{
		"proposal.list", "proposal.history", "proposal.get", "proposal.reject", "proposal.approve", "proposal.submit",
		"proposal.review_retry", "proposal.source_review", "proposal.publish_retry", "proposal.rollback",
		"proposal.behavior", "proposal.behavior.receipts", "skill.auto_patch.status", "skill.auto_patch.list",
	} {
		_, err := skillManagementCall(t, c, map[string]any{"operation": operation, "proposal_id": p.ID})
		var known *localhost.ManagementError
		if !errors.As(err, &known) || known.Code != "unsupported_operation" {
			t.Fatal("retired operation reachable", operation, err)
		}
	}
	for _, status := range []string{"", "active", "published", "unpublished"} {
		value, err := skillManagementCall(t, c, map[string]any{"operation": "skill.activity.list", "limit": 1, "status": status})
		if err != nil {
			t.Fatal(err)
		}
		page := value.(evolution.ActivityPage)
		if page.Items == nil || len(page.Items) > 0 || page.Next != "" {
			t.Fatal("manual draft entered automatic activity", page)
		}
	}
	saved, err := c.GetSkillProposal(context.Background(), p.ID)
	if err != nil || saved.Diff == "" || p.Diff != saved.Diff || saved.Status != p.Status || saved.StateVersion != p.StateVersion || saved.Approval != nil {
		t.Fatal("changed a draft stored by another client", err)
	}
}
