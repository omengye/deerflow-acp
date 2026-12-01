package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
)

func TestPendingMemoryManagementReopensAndResolvesExactProposal(t *testing.T) {
	ctx := t.Context()
	var c *Client
	var candidate memory.SemanticCandidate
	var err error
	config := Config{DataDir: t.TempDir(), MemorySingleUser: true}
	decision := memory.SemanticDecision{Action: "create", Scope: memory.WorkspaceScope, Category: "project", SourceKind: "current_user", Content: "发布日为周三"}
	config.Engine = engineFunc(func(ctx context.Context, req harness.RunRequest, _ harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		source, err := c.service.Memory.InputSnapshot(ctx, req.RunID, req.InputID)
		if err != nil {
			return harness.RunResult{}, err
		}
		scope, err := memory.NewScope(memory.WorkspaceScope, req.Session.CWD, "", "", "")
		if err != nil {
			return harness.RunResult{}, err
		}
		decision.SourceInputID = req.InputID
		candidate, err = c.service.Memory.ProposeSemantic(ctx, source, scope, decision)
		return harness.RunResult{StopReason: "end_turn"}, err
	})
	open := func() {
		t.Helper()
		c, err = Open(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
	}
	open()
	defer func() {
		if c != nil {
			c.Close()
		}
	}()
	workspace := t.TempDir()
	s, err := c.NewSession(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	other, err := c.NewSession(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	propose := func(text string) {
		t.Helper()
		if _, err := c.Run(ctx, s.ID, []harness.Content{{Type: "text", Text: text}}, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	propose("把发布日为周三列为待确认的项目记忆。")
	id := candidate.ID
	if id == "" {
		t.Fatal("empty proposal ID")
	}
	c.Close()
	c = nil
	open()
	type preview struct {
		memory.SemanticCandidate
		TargetContent string `json:"target_content"`
	}
	list := func(session string, ids ...string) []preview {
		t.Helper()
		req := localManagementFields("memory.pending.list", map[string]string{"session_id": session})
		if len(ids) > 0 {
			req.Fields["proposal_ids"], _ = json.Marshal(ids)
		}
		res, err := c.ManageLocal(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			Proposals []preview `json:"proposals"`
		}
		if err = json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded.Proposals
	}
	if rows := list(s.ID); len(rows) != 1 || rows[0].ID != id || rows[0].Decision.Content != decision.Content || rows[0].Version != 1 {
		t.Fatal("proposal not restored after restart")
	}
	if len(list(other.ID)) != 0 {
		t.Fatal("proposal leaked to a different session in the same workspace")
	}
	decide := func(session, id string, version int64, op string) (memory.SemanticCandidate, error) {
		t.Helper()
		req := localManagementFields("memory.pending."+op, map[string]string{"session_id": session, "proposal_id": id})
		req.Fields["expected_version"], _ = json.Marshal(version)
		out, err := c.ManageLocal(ctx, req)
		if err != nil {
			return memory.SemanticCandidate{}, err
		}
		return out.(map[string]any)["proposal"].(memory.SemanticCandidate), nil
	}
	requireCode := func(err error, want string) {
		t.Helper()
		var me *localhost.ManagementError
		if !errors.As(err, &me) || me.Code != want {
			t.Fatalf("expected %s, got %v", want, err)
		}
	}
	_, err = decide(other.ID, id, 1, "confirm")
	requireCode(err, "proposal_not_found")
	_, err = c.ManageLocal(ctx, localManagementFields("memory.pending.get", map[string]string{"session_id": other.ID, "proposal_id": id}))
	requireCode(err, "proposal_not_found")
	_, err = decide(s.ID, id, 3, "confirm")
	requireCode(err, "proposal_conflict")
	// The same authenticated API is forwarded by Waku to other clients.
	// ManagementCall opens a fresh connection for every request.
	runtimeDir := t.TempDir()
	host, err := localhost.New(localhost.Config{RuntimeDir: runtimeDir, Manage: c.ManageLocal, ServeACP: func(context.Context, io.ReadCloser, io.WriteCloser) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	wire := func(operation string, confirm bool) memory.SemanticCandidate {
		t.Helper()
		input := map[string]any{"operation": operation, "session_id": s.ID, "proposal_id": id}
		if confirm {
			input["expected_version"] = 1
		}
		req, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		data, err := localhost.ManagementCall(ctx, runtimeDir, req)
		if err != nil {
			t.Fatal(err)
		}
		var response struct {
			OK   bool `json:"ok"`
			Data struct {
				Proposal memory.SemanticCandidate `json:"proposal"`
			} `json:"data"`
		}
		if err = json.Unmarshal(data, &response); err != nil || !response.OK {
			t.Fatalf("authenticated management call %s: %v", operation, err)
		}
		return response.Data.Proposal
	}
	confirmed := wire("memory.pending.confirm", true)
	if confirmed.Status != "confirmed" || confirmed.Receipt == nil || confirmed.Receipt.FactID == "" {
		t.Fatalf("confirm: %+v", confirmed)
	}
	replayed, err := decide(s.ID, id, 1, "confirm")
	if err != nil || replayed.Receipt == nil || replayed.Receipt.OperationID != confirmed.Receipt.OperationID || replayed.Receipt.Revision != confirmed.Receipt.Revision {
		t.Fatalf("replay: %+v, %v", replayed, err)
	}
	_, err = decide(s.ID, id, 1, "cancel")
	requireCode(err, "proposal_conflict")
	if len(list(s.ID)) != 0 {
		t.Fatal("confirmed proposal remains pending")
	}
	if rows := list(s.ID, id, "missing-id"); len(rows) != 1 || rows[0].Status != "confirmed" || rows[0].Receipt == nil || rows[0].Receipt.OperationID != confirmed.Receipt.OperationID || rows[0].Decision.Content != "" {
		t.Fatal("a read-only reconnect did not return the original redacted confirmation and receipt")
	}
	if rows := list(other.ID, id); len(rows) != 0 {
		t.Fatal("targeted lookup crossed sessions")
	}
	if recovered := wire("memory.pending.get", false); recovered.Status != "confirmed" || recovered.Receipt == nil || recovered.Receipt.OperationID != confirmed.Receipt.OperationID {
		t.Fatal("authenticated read on a new connection lost the decision receipt")
	}
	if _, err := c.LoadSession(ctx, s.ID, workspace, false, nil); err != nil {
		t.Fatal(err)
	}
	decision.Action, decision.FactID, decision.ExpectedRevision = "update", confirmed.Receipt.FactID, confirmed.Receipt.Revision
	decision.Content = "发布日改为周四"
	propose("请把发布日改为周四，先列为待确认。")
	if rows := list(s.ID); len(rows) != 1 || rows[0].TargetContent != "发布日为周三" || rows[0].Decision.Content != decision.Content {
		t.Fatalf("reviewed target missing: %+v", rows)
	}
	cancelled, err := decide(s.ID, candidate.ID, 1, "cancel")
	if err != nil || cancelled.Status != "cancelled" || cancelled.Receipt != nil || cancelled.Decision.Content != "" {
		t.Fatalf("cancel: %+v, %v", cancelled, err)
	}
	if len(list(s.ID)) != 0 {
		t.Fatal("cancelled proposal remains pending")
	}
	if rows := list(s.ID, candidate.ID); len(rows) != 1 || rows[0].Status != "cancelled" || rows[0].TargetContent != "" || rows[0].Decision.Content != "" {
		t.Fatal("a cancelled proposal disclosed text or lost its terminal state")
	}
	decision.Action, decision.Category, decision.Content = "forget", "", ""
	propose("要不要删除这条发布日记忆？请先让我确认。")
	deletion := candidate.ID
	if rows := list(s.ID, deletion); len(rows) != 1 || rows[0].Decision.Content != "" || rows[0].TargetContent != "发布日为周三" {
		t.Fatal("a pending deletion did not show the reviewed target")
	}
	edit := localManagementFields("memory.edit", map[string]string{"session_id": s.ID, "scope": "workspace", "fact_id": decision.FactID, "content": "发布日为周五"})
	edit.Fields["expected_revision"], _ = json.Marshal(decision.ExpectedRevision)
	if _, err = c.ManageLocal(ctx, edit); err != nil {
		t.Fatal(err)
	}
	if rows := list(s.ID, deletion); len(rows) != 1 || rows[0].TargetContent != "" {
		t.Fatal("a stale deletion preview substituted the newer text")
	}
	conflict, err := decide(s.ID, deletion, 1, "confirm")
	if err != nil || conflict.Status != "conflict" || conflict.Receipt != nil {
		t.Fatalf("stale deletion reported an effect: %+v %v", conflict, err)
	}
	scope, err := memory.NewScope(memory.WorkspaceScope, workspace, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	head, err := c.service.Memory.Get(ctx, scope, decision.FactID)
	if err != nil || head.Content != "发布日为周五" {
		t.Fatal("stale deletion modified its target")
	}
	decision.ExpectedRevision = head.Revision
	propose("请把现在的发布日记忆列为待删除，由我确认。")
	removed, err := decide(s.ID, candidate.ID, 1, "confirm")
	if err != nil || removed.Status != "confirmed" || removed.Receipt == nil || removed.Receipt.Status != "forgotten" || removed.Receipt.FactID != head.ID {
		t.Fatalf("confirmed deletion receipt: %+v %v", removed, err)
	}
	forged := localManagementFields("memory.pending.confirm", map[string]string{"session_id": s.ID, "proposal_id": id, "scope": "global", "content": "substituted"})
	_, err = c.ManageLocal(ctx, forged)
	requireCode(err, "invalid_request")
}
