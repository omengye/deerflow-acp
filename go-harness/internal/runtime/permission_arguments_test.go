package runtime

import (
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

func TestPendingPermissionArgumentsStayBoundToCurrentGrant(t *testing.T) {
	const raw = `{ "path": "out", "content": "ok" }`
	p := harness.PermissionRequest{ID: "intent", SessionID: "session", RunID: "run", ConfigVersion: 3, ToolName: "write_file", ToolCallID: "call", Arguments: []byte(raw)}
	grant := PermissionGrant{ID: "grant", IntentID: "intent", IntentVersion: 4, Decision: harness.AllowOnce}
	target := interaction.PermissionResume{GrantID: grant.ID, IntentID: grant.IntentID, IntentVersion: grant.IntentVersion, Decision: grant.Decision}
	a := &executionAttempt{requests: map[string]harness.PermissionRequest{"call": p}, grants: map[string]PermissionGrant{"call": grant}}
	call := p
	call.Arguments = nil
	data, err := a.PendingPermissionArguments(t.Context(), target, call)
	if err != nil || string(data) != raw {
		t.Fatal("bound bytes not restored", err)
	}
	clear(data)
	if string(p.Arguments) != raw {
		t.Fatal("mutable permission bytes escaped")
	}
	for _, change := range []func(*interaction.PermissionResume, *harness.PermissionRequest){
		func(target *interaction.PermissionResume, _ *harness.PermissionRequest) { target.GrantID = "" },
		func(target *interaction.PermissionResume, _ *harness.PermissionRequest) { target.IntentID = "other" },
		func(target *interaction.PermissionResume, _ *harness.PermissionRequest) { target.IntentVersion++ },
		func(_ *interaction.PermissionResume, p *harness.PermissionRequest) { p.SessionID = "other" },
		func(_ *interaction.PermissionResume, p *harness.PermissionRequest) { p.RunID = "other" },
		func(_ *interaction.PermissionResume, p *harness.PermissionRequest) { p.ConfigVersion++ },
		func(_ *interaction.PermissionResume, p *harness.PermissionRequest) { p.ToolName = "other" },
		func(_ *interaction.PermissionResume, p *harness.PermissionRequest) { p.ToolCallID = "other" },
	} {
		changed, mismatched := target, call
		change(&changed, &mismatched)
		if data, err := a.PendingPermissionArguments(t.Context(), changed, mismatched); !errors.Is(err, harness.ErrExecutionConflict) || len(data) != 0 {
			t.Fatal("unmatched intent data exposed", err)
		}
	}
}
