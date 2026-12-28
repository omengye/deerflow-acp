package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

const syncSessionMethod = "_deerflow/sync_session"

type updateSequenceKey struct{}

func (a *Agent) updateParams(ctx context.Context, id string, update any) map[string]any {
	p := map[string]any{"sessionId": id, "update": update}
	if a.v2Bridge.Load() {
		seq, _ := ctx.Value(updateSequenceKey{}).(int64)
		if seq > 0 {
			position := map[string]any{"sequence": seq}
			if replay, _ := ctx.Value(replayUpdateKey{}).(bool); replay {
				position["replay"] = true
			}
			p["_meta"] = map[string]any{"deerflow": position}
		}
	}
	return p
}

// Replay needs its own message-ID and subagent projection state, since a
// concurrent live chunk can arrive at any point while walking the old events.
func (a *Agent) replayEmitter() harness.EventHandler {
	if !a.v2Bridge.Load() {
		return a.emitReplay
	}
	replay := &Agent{peer: a.peer, service: a.service, owner: a.owner,
		subagents: make(map[subagentKey]bool), contentIDs: make(map[contentKey]contentState)}
	replay.v2Bridge.Store(true)
	return replay.emitReplay
}

func resourceHash(servers []harness.MCPServer) [32]byte {
	sorted := slices.Clone(servers)
	slices.SortFunc(sorted, func(a, b harness.MCPServer) int { return strings.Compare(a.Name, b.Name) })
	// This fixed type only contains JSON-compatible MCP configuration fields.
	encoded, _ := json.Marshal(sorted)
	return sha256.Sum256(encoded)
}

func (a *Agent) rememberResources(id string, servers []harness.MCPServer) {
	if !a.v2Bridge.Load() {
		return
	}
	digest := resourceHash(servers)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.resourceHashes == nil {
		a.resourceHashes = make(map[string][32]byte)
	}
	a.resourceHashes[id] = digest
}

func (a *Agent) syncSession(ctx context.Context, raw json.RawMessage) (any, error) {
	if !a.v2Bridge.Load() {
		return nil, rpcError(protocol.MethodNotFound, "Method not found")
	}
	var req struct {
		AdditionalDirectories []string `json:"additionalDirectories"`
		SessionID             string   `json:"sessionId"`
		CWD                   string   `json:"cwd"`
		Replay                bool     `json:"replay"`
		TailTurns             int      `json:"tailTurns"`
	}
	if err := decode(raw, &req); err != nil {
		return nil, err
	}
	dirs, err := session.AdditionalDirectories(req.CWD, req.AdditionalDirectories)
	if err != nil {
		return nil, err
	}
	servers, err := a.mcpServers(raw, true)
	if err != nil {
		return nil, err
	}
	if err = a.service.Coordinator.Authorize(req.SessionID, a.owner); err != nil {
		return nil, err
	}
	a.mu.Lock()
	bound, ok := a.resourceHashes[req.SessionID]
	a.mu.Unlock()
	if !ok || bound != resourceHash(servers) {
		return nil, rpcError(protocol.InvalidParams, "active synchronization requires the same MCP servers")
	}
	tailTurns := 0
	if req.TailTurns > 0 {
		tailTurns = min(req.TailTurns, 5000)
	}
	x, through, err := a.service.SyncSessionTail(ctx, a.owner, req.SessionID, req.CWD, req.Replay, tailTurns, a.replayEmitter())
	if err != nil {
		return nil, err
	}
	a.workspaceRoots.Replace(req.SessionID, dirs)
	if req.Replay {
		return a.sessionResponse(x, false, &through), nil
	}
	return a.sessionResponse(x, false, nil), nil
}
