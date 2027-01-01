package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool/toolauth"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

func adkHistoryTx(ctx context.Context, tx *sql.Tx, b EngineBinding, recent int) (session.Service, session.Session, error) {
	svc, err := sessiondb.InTx(tx)
	if err != nil {
		return nil, nil, err
	}
	resp, err := svc.Get(ctx, &session.GetRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID, NumRecentEvents: recent})
	if err != nil {
		return nil, nil, err
	}
	return svc, resp.Session, nil
}

// The same event ID can be the last event in multiple generations. Bind
// optimistic edits to both, including rewinds all the way to empty history.
func adkHeadTx(ctx context.Context, tx *sql.Tx, b EngineBinding) (string, error) {
	_, s, err := adkHistoryTx(ctx, tx, b, 1)
	if err != nil {
		return "", err
	}
	var id string
	if s.Events().Len() > 0 {
		id = s.Events().At(0).ID
	}
	return fmt.Sprintf("adk/%d/%s", b.Generation, id), nil
}

// ADK records a content-free completion for each node that returns no
// output. Only the two matching nodes at the end of a goal turn may be
// skipped. A pause, error or a different invocation is never a boundary.
func goalNodeCompletion(e *session.Event, node string) bool {
	if e == nil || e.Author != "lead" || e.InvocationID == "" || e.NodeInfo == nil || e.Content != nil || e.Output != nil || e.RequestedInput != nil ||
		e.Partial || e.Interrupted || e.ErrorCode != "" || e.ErrorMessage != "" || e.Branch != "" || e.IsolationScope != "" ||
		len(e.LongRunningToolIDs) != 0 || len(e.Routes) != 0 || e.Actions.Compaction != nil || e.CustomMetadata["adk.workflow.node_completed"] != true {
		return false
	}
	base, _ := e.CustomMetadata["adk.workflow.base_path.lead"].(string)
	id, ok := strings.CutPrefix(e.NodeInfo.Path, base+"/"+node+"@")
	return strings.HasPrefix(base, "lead@") && ok && id != "" && !strings.ContainsAny(id, "/@")
}

func captureADKTurnTx(ctx context.Context, tx *sql.Tx, b EngineBinding, sessionID, runID string) error {
	if err := checkRunEngineTx(ctx, tx, sessionID, runID); err != nil {
		return err
	}
	// Final answer, two optional workflow markers and optional compaction.
	_, s, err := adkHistoryTx(ctx, tx, b, 4)
	if err != nil {
		return err
	}
	if s.Events().Len() == 0 {
		return nil
	}
	i := s.Events().Len() - 1
	boundary := s.Events().At(i)
	if boundary.Actions.Compaction != nil && i > 0 {
		// An automatic post-turn compaction belongs to that prefix.
		i--
	}
	last := s.Events().At(i)
	var skipped int64
	if i >= 2 && goalNodeCompletion(last, "goal_judge") {
		turn, answer := s.Events().At(i-1), s.Events().At(i-2)
		if !goalNodeCompletion(turn, "goal_turn") || turn.InvocationID != last.InvocationID || answer.InvocationID != last.InvocationID ||
			turn.CustomMetadata["adk.workflow.base_path.lead"] != last.CustomMetadata["adk.workflow.base_path.lead"] ||
			answer.Author != "lead" || answer.Branch != "" || answer.IsolationScope != "" {
			return nil
		}
		last = answer
		if boundary.Actions.Compaction == nil {
			// historyEvent drops workflow controls on fork and rewind. Use
			// the answer's real ID and sequence, leaving adkHeadTx unchanged.
			boundary, skipped = answer, 2
		}
	}
	if boundary.ID == "" || last.InvocationID == "" || last.ErrorCode != "" || last.Interrupted || last.RequestedInput != nil || len(last.LongRunningToolIDs) > 0 || !last.IsFinalResponse() || last.Author == "user" || last.Content == nil || last.Content.Role != genai.RoleModel {
		return nil
	}
	// ADK has no sequence column. Store the prefix length in ADK's own
	// (timestamp, id) order, and verify its event ID before copying a prefix.
	var count int64
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE app_name=? AND user_id=? AND session_id=?`, b.AppName, b.UserID, b.NativeSessionID).Scan(&count); err != nil {
		return err
	}
	return recordConversationTurnTx(ctx, tx, sessionID, runID, boundary.ID, last.InvocationID, count-skipped)
}

func adkControl(name string) bool {
	return name == toolconfirmation.FunctionCallName || name == toolauth.RequestCredentialFunctionCallName
}

// Copy conversation content, branch visibility and summary ranges only.
// Never replay tool authorization, grants, state deltas, cache references,
// workflow routing, credential exchanges or pending confirmations.
func historyEvent(e *session.Event) *session.Event {
	out := &session.Event{ID: e.ID, InvocationID: e.InvocationID, Timestamp: e.Timestamp, Author: e.Author, Branch: e.Branch, IsolationScope: e.IsolationScope}
	out.Actions.Compaction = e.Actions.Compaction
	if e.Content != nil {
		content := &genai.Content{Role: e.Content.Role}
		for _, p := range e.Content.Parts {
			if p == nil || p.Thought || p.FunctionCall != nil && adkControl(p.FunctionCall.Name) || p.FunctionResponse != nil && adkControl(p.FunctionResponse.Name) {
				continue
			}
			part := *p
			part.ThoughtSignature = nil
			content.Parts = append(content.Parts, &part)
		}
		if len(content.Parts) > 0 {
			out.Content = content
		}
	}
	if out.Content == nil && out.Actions.Compaction == nil {
		return nil
	}
	return out
}

// Validate both sides of asset remapping. In particular a malicious source
// must not use a mismatched reference to acquire ownership in the target.
func checkADKMediaTx(ctx context.Context, tx *sql.Tx, id string, e *session.Event) error {
	contents := []*genai.Content{e.Content}
	if summary := e.Actions.Compaction; summary != nil {
		contents = append(contents, summary.CompactedContent)
	}
	for _, content := range contents {
		if content == nil {
			continue
		}
		for _, part := range content.Parts {
			if part == nil || part.InlineData != nil || part.Thought || len(part.ThoughtSignature) > 0 {
				return harness.ErrPermissionDenied
			}
			file := part.FileData
			if file == nil {
				continue
			}
			var ref, stored harness.AssetRef
			if content.Role != genai.RoleUser || json.Unmarshal([]byte(file.DisplayName), &ref) != nil || provider.ValidateAsset(ref, id) != nil ||
				(ref.Kind != harness.AssetImage && ref.Kind != harness.AssetAudio) || file.FileURI != harness.AssetURI(ref) || file.MIMEType != ref.MimeType {
				return harness.ErrPermissionDenied
			}
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT metadata FROM harness_assets WHERE session_id=? AND id=?`, id, ref.ID).Scan(&raw); err != nil {
				return err
			}
			if json.Unmarshal(raw, &stored) != nil || stored != ref {
				return harness.ErrPermissionDenied
			}
			normalized, err := json.Marshal(ref)
			if err != nil {
				return err
			}
			file.DisplayName = string(normalized)
		}
	}
	return nil
}

func readADKHistoryTx(ctx context.Context, tx *sql.Tx, id string, b EngineBinding, through int64) ([]conversationPayload, error) {
	if through == 0 {
		return nil, nil
	}
	_, s, err := adkHistoryTx(ctx, tx, b, 0)
	if err != nil {
		return nil, err
	}
	if through < 0 || through > int64(s.Events().Len()) {
		return nil, harness.ErrExecutionConflict
	}
	var out []conversationPayload
	for i := int64(0); i < through; i++ {
		event := historyEvent(s.Events().At(int(i)))
		if event == nil {
			continue
		}
		if err = checkADKMediaTx(ctx, tx, id, event); err != nil {
			return nil, err
		}
		data, err := json.Marshal(event)
		if err != nil {
			return nil, err
		}
		out = append(out, conversationPayload{sequence: i + 1, eventID: event.ID, data: data})
	}
	return out, nil
}

func writeADKHistoryTx(ctx context.Context, tx *sql.Tx, b EngineBinding, payloads []conversationPayload, source, target string, mapping map[string]harness.AssetRef) (map[string]int64, error) {
	svc, s, err := adkHistoryTx(ctx, tx, b, 0)
	if err != nil {
		return nil, err
	}
	if s.Events().Len() != 0 {
		return nil, harness.ErrExecutionConflict
	}
	positions := make(map[string]int64, len(payloads))
	for i, p := range payloads {
		data := p.data
		// Validate before asset remapping or event decoding can coerce a
		// raw JSON number into a different tool argument.
		if !toolargs.RoundTrips(data) {
			return nil, harness.ErrExecutionConflict
		}
		if len(mapping) > 0 {
			data, err = remapConversationAssets(data, source, target, mapping)
			if err != nil {
				return nil, err
			}
		}
		var event session.Event
		if err = json.Unmarshal(data, &event); err != nil {
			return nil, err
		}
		if event.ID == "" || event.ID != p.eventID || event.Timestamp.IsZero() || event.Partial {
			return nil, harness.ErrExecutionConflict
		}
		if err = checkADKMediaTx(ctx, tx, target, &event); err != nil {
			return nil, err
		}
		if err = svc.AppendEvent(ctx, s, &event); err != nil {
			return nil, err
		}
		positions[p.eventID] = int64(i + 1)
	}
	return positions, nil
}

func (s *Store) rewindADKTx(ctx context.Context, tx *sql.Tx, owner EngineBinding, id string, turns []ConversationTurn) error {
	var through int64
	if len(turns) > 0 {
		through = turns[len(turns)-1].nativeSequence
	}
	payloads, err := readADKHistoryTx(ctx, tx, id, owner, through)
	if err != nil {
		return err
	}
	next, err := s.createEngineTx(ctx, tx, id, EngineADK, owner.Generation)
	if err != nil {
		return err
	}
	positions, err := writeADKHistoryTx(ctx, tx, next, payloads, id, id, nil)
	if err != nil {
		return err
	}
	for _, t := range turns {
		pos := positions[t.EventID]
		if pos == 0 || payloads[pos-1].sequence != t.nativeSequence {
			return harness.ErrExecutionConflict
		}
		if _, err = tx.ExecContext(ctx, `UPDATE harness_conversation_turns SET native_sequence=? WHERE session_id=? AND event_id=? AND active=1`, pos, id, t.EventID); err != nil {
			return err
		}
	}
	return nil
}
