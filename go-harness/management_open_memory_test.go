package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
)

func TestOpenMemoryChatControlsAndPreviousReply(t *testing.T) {
	ctx := t.Context()
	var requests []harness.RunRequest
	c, err := Open(ctx, Config{DataDir: t.TempDir(), MemorySingleUser: true, MemoryExtraction: true,
		Engine: engineFunc(func(ctx context.Context, req harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
			requests = append(requests, req)
			for _, chunk := range []string{"发布前检查", "回滚清单。"} {
				if err := emit(ctx, harness.RunEvent{Kind: "text_delta", Text: chunk}); err != nil {
					return harness.RunResult{}, err
				}
			}
			return harness.RunResult{StopReason: "end_turn"}, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	session, err := c.NewSession(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	toggle := localManagementFields("memory.session.learning", map[string]string{"session_id": session.ID})
	toggle.Fields["enabled"] = json.RawMessage("false")
	snapshot, err := c.ManageLocal(ctx, toggle)
	if err != nil || snapshot.(map[string]any)["auto_learning"] != false {
		t.Fatalf("pause learning: %v, %v", snapshot, err)
	}
	send := func(text string) {
		t.Helper()
		if _, err := c.Run(ctx, session.ID, []harness.Content{{Type: "text", Text: text}}, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	send("总结发布流程")
	first, err := c.service.Memory.InputSnapshot(ctx, requests[0].RunID, requests[0].InputID)
	if err != nil || !first.Writable || first.AutomaticEligible {
		t.Fatalf("explicit-only input: %+v, %v", first, err)
	}
	toggle.Fields["enabled"] = json.RawMessage("true")
	if _, err := c.ManageLocal(ctx, toggle); err != nil {
		t.Fatal(err)
	}
	send("把上一条回复保存为项目记忆")
	second, err := c.service.Memory.InputSnapshot(ctx, requests[1].RunID, requests[1].InputID)
	if err != nil || !second.AutomaticEligible {
		t.Fatalf("learning resumed: %+v, %v", second, err)
	}
	text, err := c.service.Memory.PreviousAssistantMemoryText(ctx, second)
	if err != nil || text != "发布前检查回滚清单。" {
		t.Fatalf("last visible complete reply: %q, %v", text, err)
	}
	if _, err := c.service.Memory.PreviousAssistantMemoryText(ctx, first); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("first turn has no source: %v", err)
	}
}

func TestOpenMemoryRecallPreviewAndReadByID(t *testing.T) {
	ctx := t.Context()
	cfg := Config{DataDir: t.TempDir(), MemorySingleUser: true, Engine: engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		return harness.RunResult{StopReason: "end_turn"}, nil
	})}
	c, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	session, err := c.NewSession(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.memoryGlobalID = c.service.MemoryGlobalID
	req := harness.RunRequest{Session: session, Input: []harness.Content{{Type: "text", Text: "回滚步骤是什么"}}}
	global, err := memoryRunScope(cfg, req, harness.MemoryGlobal)
	if err != nil {
		t.Fatal(err)
	}
	full := strings.Repeat("回滚步骤要核对清单。", 250)
	f, err := c.service.Memory.Create(ctx, global, memory.Candidate{Category: "profile", Content: full, Confidence: 1,
		Source: memory.Source{ID: "test-open-full", Kind: "operator", PolicyVersion: memory.ExplicitNotePolicy}})
	if err != nil {
		t.Fatal(err)
	}
	selected, err := selectMemory(ctx, c.service.Memory, req, cfg)
	if err != nil || len(selected) == 0 || len(selected[0].Facts) != 1 {
		t.Fatalf("missing note: %+v, %v", selected, err)
	}
	preview := selected[0].Facts[0]
	if !preview.Truncated || !utf8.ValidString(preview.Content) || preview.Content == full || !strings.HasPrefix(full, preview.Content) {
		t.Fatalf("invalid preview for %v, bytes=%d", f.ID, len(preview.Content))
	}
	hits, err := searchMemory(ctx, c.service.Memory, req, cfg, f.ID, 1)
	if err != nil || len(hits) != 1 || hits[0].Truncated || hits[0].Content != full {
		t.Fatalf("full text by ID: hits=%d, %v", len(hits), err)
	}
	req.Input[0].Text = "weather tomorrow"
	selected, err = selectMemory(ctx, c.service.Memory, req, cfg)
	if err != nil || len(selected[0].Facts) != 0 {
		t.Fatalf("unrelated task received the note: %+v, %v", selected, err)
	}
	if err := c.service.Memory.Delete(ctx, global, f.ID, f.Revision, memory.Source{ID: "forget-open", Kind: "operator"}); err != nil {
		t.Fatal(err)
	}
	hits, err = searchMemory(ctx, c.service.Memory, req, cfg, f.ID, 1)
	if err != nil || len(hits) != 0 {
		t.Fatalf("deleted note was readable by ID: hits=%d, %v", len(hits), err)
	}
}

func TestOpenMemoryProjectManagementEdit(t *testing.T) {
	ctx := t.Context()
	c, err := Open(ctx, Config{DataDir: t.TempDir(), Engine: engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		return harness.RunResult{StopReason: "end_turn"}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	session, err := c.NewSession(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fact, err := c.CreateMemoryFact(ctx, session.ID, harness.MemoryWorkspace, harness.MemoryCandidate{Content: "旧约定", Category: "project", Confidence: 1})
	if err != nil {
		t.Fatal(err)
	}
	edit := localManagementFields("memory.edit", map[string]string{"scope": "workspace", "session_id": session.ID, "fact_id": fact.ID, "content": "新约定"})
	edit.Fields["expected_revision"] = json.RawMessage("1")
	for range 2 {
		result, err := c.ManageLocal(ctx, edit)
		if err != nil {
			t.Fatal(err)
		}
		got := managementFacts(t, result)
		if len(got) != 1 || got[0]["content"] != "新约定" || got[0]["revision"] != int64(2) || got[0]["source"] == nil || got[0]["updated_at"] == nil {
			t.Fatalf("edit or replay: %+v", got)
		}
	}
	edit.Fields["content"] = json.RawMessage(`"stale edit"`)
	_, err = c.ManageLocal(ctx, edit)
	var conflict *localhost.ManagementError
	if !errors.As(err, &conflict) || conflict.Code != "memory_conflict" {
		t.Fatalf("expected edit conflict, got %v", err)
	}
	review := localManagementFields("memory.get", map[string]string{"scope": "workspace", "session_id": session.ID})
	review.Fields["targets"], err = json.Marshal([]map[string]string{{"scope": "workspace", "fact_id": fact.ID}, {"scope": "workspace", "fact_id": "missing-fact"}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := c.ManageLocal(ctx, review)
	if err != nil {
		t.Fatal(err)
	}
	if got := managementFacts(t, result); len(got) != 1 || got[0]["content"] != "新约定" {
		t.Fatalf("review targets returned unexpected facts: %+v", got)
	}
	review.Fields["targets"] = json.RawMessage(`[{"scope":"global","fact_id":"missing-fact"}]`)
	if _, err := c.ManageLocal(ctx, review); err == nil {
		t.Fatal("workspace review accepted an out-of-scope target")
	}
}
