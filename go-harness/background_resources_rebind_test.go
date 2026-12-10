package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
)

// A team coordinator that reconnects reattaches the same client MCP server.
// Its checkpoint continues on that replacement connection only while the
// configuration and schema are identical; other sessions keep the exact
// generation they were pinned to.
func TestTeamSessionCheckpointAdoptsAnIdenticalReconnectedClientMCP(t *testing.T) {
	ctx := context.Background()
	f := newResourceFixture(t)
	manager, err := mcp.New(harness.MCPPolicy{AllowHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	cwd := t.TempDir()
	bind := func(owner string, server harness.MCPServer) {
		t.Helper()
		if err := manager.Bind(ctx, owner, "s", cwd, []harness.MCPServer{server}); err != nil {
			t.Fatal(err)
		}
	}
	bind("first", f.server)
	team := harness.RunRequest{Session: harness.Session{ID: "s", CWD: cwd, ApprovalMode: harness.ApprovalTeam}}
	ref, lease, err := executionMCPResources(ctx, manager, team, nil)
	if err != nil || ref == nil || lease == nil {
		t.Fatalf("first turn: %+v %v", ref, err)
	}
	_ = lease.Close()
	pinned, _ := json.Marshal(extensionState{Version: 1, MCPResources: ref})
	if err = manager.Release(ctx, "first", "s"); err != nil {
		t.Fatal(err)
	}
	bind("second", f.server)

	other := team
	other.Session.ApprovalMode = harness.ApprovalAsk
	if _, _, err = executionMCPResources(ctx, manager, other, pinned); !errors.Is(err, harness.ErrResourcesWaiting) {
		t.Fatalf("an ordinary session adopted a new connection: %v", err)
	}
	got, lease, err := executionMCPResources(ctx, manager, team, pinned)
	if err != nil || !sameMCPRef(got, ref) {
		t.Fatalf("team session resume: %+v %v", got, err)
	}
	_ = lease.Close()

	if err = manager.Release(ctx, "second", "s"); err != nil {
		t.Fatal(err)
	}
	changed := f.server
	changed.Headers = map[string]string{"X-Test-Secret": "another-connection-intent"}
	bind("third", changed)
	if _, _, err = executionMCPResources(ctx, manager, team, pinned); err == nil {
		t.Fatal("a changed MCP server was adopted")
	}
}
