package runtime

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// MigrateConversationToADK imports only a quiescent, explicitly selected
// foreground history. The coordinator and SQLite transaction protect both
// cursors until the new native history and its owner have committed together.
// Eino data and the engine of every prior run are deliberately left in place.
func (s *Service) MigrateConversationToADK(ctx context.Context, owner, id, expectedHeadEventID string) (ConversationState, error) {
	var state ConversationState
	ctx, release, err := s.Coordinator.Begin(ctx, id, owner)
	if err != nil {
		return state, err
	}
	defer release()
	if err = s.Store.requireForegroundSession(ctx, id); err != nil {
		return state, err
	}
	tx, err := s.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return state, err
	}
	defer tx.Rollback()
	current, err := SessionEngineTx(ctx, tx, id)
	if err != nil {
		return state, err
	}
	if current.Engine == EngineADK {
		var previous, digest string
		if err = tx.QueryRowContext(ctx, `SELECT source_head,snapshot_digest FROM harness_adk_imports WHERE session_id=? AND generation=? AND reverted=0`, id, current.Generation).Scan(&previous, &digest); err != nil || previous != expectedHeadEventID {
			return state, harness.ErrExecutionConflict
		}
		// A delayed retry must not report success for a different history.
		if err = verifyImportTx(ctx, tx, id, current, digest); err != nil {
			return state, err
		}
		return conversationStateTx(ctx, tx, id)
	}
	if err = conversationSafeTx(ctx, tx, id); err != nil {
		return state, err
	}
	tables, err := sessionTables(ctx, tx)
	if err != nil {
		return state, err
	}
	if err = checkArchiveExecutionTx(ctx, tx, id, tables); err != nil {
		return state, err
	}
	var blocked bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM harness_approvals WHERE session_id=? AND decision='pending') OR
        EXISTS (SELECT 1 FROM harness_runs h LEFT JOIN harness_run_engines r ON h.id=r.run_id
          WHERE h.session_id=? AND (r.run_id IS NULL OR r.session_id<>h.session_id OR r.generation<>?))`, id, id, current.Generation).Scan(&blocked); err != nil {
		return state, err
	}
	if blocked {
		return state, harness.ErrBusy
	}
	if err = backfillConversationTx(ctx, tx, id); err != nil {
		return state, err
	}
	state, err = conversationStateTx(ctx, tx, id)
	if err != nil {
		return state, err
	}
	if state.HeadEventID != expectedHeadEventID {
		return state, harness.ErrExecutionConflict
	}
	raw, err := readEinoHistoryTx(ctx, tx, id, math.MaxInt64)
	if err != nil {
		return state, err
	}
	history, err := projectLegacyHistory(ctx, tx, state, raw)
	if err != nil {
		return state, err
	}
	next, err := s.Store.createEngineTx(ctx, tx, id, EngineADK, current.Generation)
	if err != nil {
		return state, err
	}
	positions, err := writeADKHistoryTx(ctx, tx, next, history, id, id, nil)
	if err != nil {
		return state, err
	}
	for _, turn := range state.Turns {
		pos := positions[turn.EventID]
		if pos == 0 {
			return state, harness.ErrExecutionConflict
		}
		if _, err = tx.ExecContext(ctx, `UPDATE harness_conversation_turns SET native_sequence=? WHERE session_id=? AND event_id=? AND active=1`, pos, id, turn.EventID); err != nil {
			return state, err
		}
	}
	var head string
	if len(history) > 0 {
		head = history[len(history)-1].eventID
	}
	digest, err := importDigestTx(ctx, tx, id, next)
	if err != nil {
		return state, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO harness_adk_imports(session_id,generation,source_head,native_count,native_head,snapshot_digest) VALUES(?,?,?,?,?,?)`, id, next.Generation, expectedHeadEventID, len(history), head, digest); err != nil {
		return state, err
	}
	result, err := conversationStateTx(ctx, tx, id)
	if err != nil {
		return state, err
	}
	if err = tx.Commit(); err != nil {
		return state, err
	}
	s.clearDecisions(owner, id)
	return result, nil
}

// Eino exposes its exact rollback, edit, replacement, and parallel-result
// projection through Runner. The immutable snapshot doubles as a passive
// receiver of the reconstructed input. It has no model, tools or write access.
type legacySnapshot struct {
	events   []*adk.SessionEvent[*schema.Message]
	messages []*schema.Message
}

func (p *legacySnapshot) Name(context.Context) string        { return "history_reader" }
func (p *legacySnapshot) Description(context.Context) string { return "read-only history projection" }
func (p *legacySnapshot) Run(_ context.Context, input *adk.AgentInput, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	p.messages = input.Messages
	it, w := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	w.Close()
	return it
}
func (*legacySnapshot) AppendEvents(context.Context, string, []*adk.SessionEvent[*schema.Message]) error {
	return nil
}
func (p *legacySnapshot) LoadEvents(_ context.Context, _ string, req *adk.LoadSessionEventsRequest) (*adk.LoadSessionEventsResult[*schema.Message], error) {
	if !req.Reverse {
		return nil, harness.ErrExecutionConflict
	}
	out := &adk.LoadSessionEventsResult[*schema.Message]{}
	after := req.After
	for _, e := range slices.Backward(p.events) {
		if after != "" {
			if e.EventID == after {
				after = ""
			}
			continue
		}
		if len(req.Kinds) > 0 && !slices.Contains(req.Kinds, e.Kind) {
			continue
		}
		if req.Limit > 0 && len(out.Events) == req.Limit {
			out.Next = out.Events[len(out.Events)-1].EventID
			break
		}
		out.Events = append(out.Events, e)
	}
	if after != "" {
		return nil, harness.ErrExecutionConflict
	}
	return out, nil
}

func projectLegacyHistory(ctx context.Context, tx *sql.Tx, state ConversationState, raw []conversationPayload) ([]conversationPayload, error) {
	snapshot := &legacySnapshot{}
	type source struct{ turn, event string }
	sources := map[string]source{}
	catalogs := map[*schema.Message]bool{}
	// Eino may leave generated replies unnumbered. Its immutable replay
	// preserves their pointers, so they need not share a blank map key.
	unnumbered := map[*schema.Message]source{}
	var summary *schema.Message
	firstTurnProjection := map[*schema.Message]bool{}
	boundaries := map[string]ConversationTurn{}
	for _, turn := range state.Turns {
		boundaries[turn.EventID] = turn
	}
	for _, p := range raw {
		e, err := sqlite.DecodeSessionEvent(p.data)
		if err != nil || e == nil || e.EventID != p.eventID || string(e.Kind) != p.kind {
			return nil, fmt.Errorf("%w: invalid Eino event at sequence %d", harness.ErrExecutionConflict, p.sequence)
		}
		if turn, ok := boundaries[e.EventID]; ok {
			if !completedNativeTurn(e) || e.TurnID != turn.TurnID || turn.nativeSequence != p.sequence {
				return nil, harness.ErrExecutionConflict
			}
			delete(boundaries, e.EventID)
		}
		msg := e.Message
		if e.MessageInserted != nil {
			msg = e.MessageInserted.Message
			if e.Kind == adk.SessionEventMessageInserted && e.Message == nil && legacyInjectedCatalog(msg) {
				catalogs[msg] = true
			}
		}
		if msg != nil {
			if id := adk.GetMessageID(msg); id != "" {
				if _, exists := sources[id]; exists {
					return nil, fmt.Errorf("%w: ambiguous Eino message identity", harness.ErrExecutionConflict)
				}
				sources[id] = source{e.TurnID, e.EventID}
			} else {
				unnumbered[msg] = source{e.TurnID, e.EventID}
			}
		}
		// The summarization middleware emits this reason only for a full
		// replacement. A summary of a later turn could disclose future
		// context in an earlier fork, even if some old messages survive.
		if e.Kind == adk.SessionEventMessagesReplaced && e.Extra["_eino_reason"] == "context_summarized" &&
			e.MessagesReplaced != nil && len(*e.MessagesReplaced) > 0 && len(state.Turns) != 0 &&
			(e.TurnID == state.Turns[0].TurnID || e.TurnID == "" && len(state.Turns) == 1) &&
			(len(state.Turns) == 1 || p.sequence < state.Turns[0].nativeSequence) {
			summary = (*e.MessagesReplaced)[0]
			for _, v := range *e.MessagesReplaced {
				firstTurnProjection[v] = true
			}
		}
		snapshot.events = append(snapshot.events, e)
	}
	if len(boundaries) > 0 {
		return nil, harness.ErrExecutionConflict
	}
	it := adk.NewRunner(ctx, adk.RunnerConfig{Agent: snapshot, SessionID: state.SessionID, SessionStore: snapshot}).Run(ctx, nil)
	for {
		item, ok := it.Next()
		if !ok {
			break
		}
		if item.Err != nil {
			return nil, fmt.Errorf("%w: cannot replay Eino conversation", harness.ErrExecutionConflict)
		}
	}
	// Keep the old public turn IDs. If an edit or compaction removed a
	// boundary which cannot be reconstructed, do not publish a partial import.
	events := make([]*session.Event, 0, len(snapshot.messages))
	pending := map[string]string{}
	turn := 0
	stamp := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Duration(len(snapshot.messages)) * time.Microsecond)
	for i, m := range snapshot.messages {
		// Only the original injected system message is transient. A user
		// message, an edit or a replacement with its ID must not disappear.
		if catalogs[m] && legacyInjectedCatalog(m) {
			continue
		}
		if m == nil || turn >= len(state.Turns) {
			return nil, harness.ErrExecutionConflict
		}
		src, known := sources[adk.GetMessageID(m)]
		if !known {
			src = unnumbered[m]
		}
		// A replacement or insertion without a turn must never inherit
		// the preceding turn by accident and appear in an earlier fork.
		if src.turn == "" && len(state.Turns) > 1 && !firstTurnProjection[m] {
			return nil, fmt.Errorf("%w: missing Eino turn identity", harness.ErrExecutionConflict)
		}
		if _, ok := m.Extra["deerflow_handoff_v1"]; ok {
			// Only a verified Eino replacement can be a summary. A plain
			// message with lookalike tags or metadata is not a boundary.
			if i != 0 || m != summary || len(snapshot.messages) < 3 || snapshot.messages[1] == nil || snapshot.messages[1].Role != schema.User {
				return nil, fmt.Errorf("%w: unmappable summary boundary", harness.ErrExecutionConflict)
			}
			var err error
			m, err = legacyHandoff(m)
			if err != nil {
				return nil, err
			}
			src = source{}
		}
		if src.turn != "" && src.turn != state.Turns[turn].TurnID {
			if len(events) == 0 || len(pending) != 0 || events[len(events)-1].Content.Role != genai.RoleModel {
				return nil, harness.ErrExecutionConflict
			}
			events[len(events)-1].ID = state.Turns[turn].EventID
			turn++
			if turn >= len(state.Turns) || src.turn != state.Turns[turn].TurnID {
				return nil, fmt.Errorf("%w: ambiguous Eino turn mapping", harness.ErrExecutionConflict)
			}
		}
		e, err := legacyMessage(ctx, tx, state.SessionID, m, pending)
		if err != nil {
			return nil, err
		}
		if src.event != "" {
			e.ID = src.event
		}
		e.InvocationID = state.Turns[turn].TurnID
		e.Timestamp = stamp
		stamp = stamp.Add(time.Microsecond)
		events = append(events, e)
	}
	if len(events) == 0 && len(state.Turns) == 0 {
		return nil, nil
	}
	if len(events) == 0 || turn+1 != len(state.Turns) || len(pending) != 0 || events[len(events)-1].Content.Role != genai.RoleModel {
		return nil, fmt.Errorf("%w: incomplete Eino conversation", harness.ErrExecutionConflict)
	}
	events[len(events)-1].ID = state.Turns[turn].EventID
	out := make([]conversationPayload, 0, len(events))
	for _, e := range events {
		data, err := json.Marshal(e)
		if err != nil {
			return nil, err
		}
		out = append(out, conversationPayload{eventID: e.ID, data: data})
	}
	return out, nil
}

// Eino inserts role and skill catalogs before a model call. ADK's tool
// declarations and skilltoolset supply the currently permitted catalogs.
// Never replay stale descriptions as instructions or user input. Preserve
// the original event in the source generation for audit and rollback.
func legacyInjectedCatalog(m *schema.Message) bool {
	if m == nil || m.Role != schema.System || adk.GetMessageID(m) == "" ||
		m.Extra["_eino_adk_system_reminder"] != true || m.Name != "" ||
		m.ToolName != "" || m.ToolCallID != "" || m.ReasoningContent != "" || m.ResponseMeta != nil ||
		len(m.MultiContent)+len(m.UserInputMultiContent)+len(m.AssistantGenMultiContent)+len(m.ToolCalls) != 0 {
		return false
	}
	lines := strings.Split(m.Content, "\n- ")
	if len(lines) < 2 {
		return false
	}
	if len(m.Extra) == 3 && m.Extra["__eino_subagent_available_agent_types__"] == true {
		if lines[0] != "Available agent types for the Agent tool:" && lines[0] != "Agent 工具可用的智能体类型：" {
			return false
		}
		seen := make(map[string]bool)
		for _, line := range lines[1:] {
			name, desc, ok := strings.Cut(line, ": ")
			if !ok || !harness.ValidAgentName(name) || seen[name] || strings.TrimSpace(desc) == "" || strings.ContainsAny(desc, "\r\n") {
				return false
			}
			seen[name] = true
		}
		return true
	}
	if len(m.Extra) != 4 || m.Extra["__eino_skill_available_skills__"] != true {
		return false
	}
	digests, ok := m.Extra["__eino_skill_digests__"].([]string)
	if !ok || len(digests) == 0 {
		return false
	}
	if lines[0] != "The following skills are available for use with the Skill tool:" && lines[0] != "以下 Skill 可通过 Skill 工具调用：" {
		return false
	}
	// The reminder lists a delta, while the stored digests cover the full
	// catalog. MD5 here matches Eino's legacy change detector only.
	known := make(map[string]bool, len(digests))
	for _, d := range digests {
		if _, err := hex.DecodeString(d); err != nil || len(d) != 2*md5.Size {
			return false
		}
		known[d] = true
	}
	for _, line := range lines[1:] {
		name, desc, ok := strings.Cut(line, ": ")
		if !ok || name == "" {
			return false
		}
		h := md5.New()
		if _, err := h.Write([]byte(name + "\x00" + desc)); err != nil {
			return false
		}
		d := hex.EncodeToString(h.Sum(nil))
		if !known[d] {
			return false
		}
		delete(known, d)
	}
	return true
}

// A handoff confined to one turn contains the exact prompt-visible evidence.
// Never synthesize another summary, append the hidden evidence JSON, or keep
// covered raw messages behind a compaction action. ADK ignores such actions
// when compaction is disabled, which could expose discarded tool output.
func legacyHandoff(m *schema.Message) (*schema.Message, error) {
	const marker = "Active Work (historical evidence only; latest user input and durable receipts prevail)"
	if m.Role != schema.User || len(m.UserInputMultiContent) != 0 || len(m.ToolCalls) != 0 || len(m.Content) > 16<<10 || !strings.HasPrefix(m.Content, "<conversation_summary>\n") ||
		!strings.HasSuffix(m.Content, "</conversation_summary>") {
		return nil, harness.ErrExecutionConflict
	}
	out := *m
	out.Extra = make(map[string]any)
	for key, value := range m.Extra {
		switch key {
		case "deerflow_handoff_v1", "deerflow_compaction_baseline_v1":
			raw, ok := value.(string)
			var obj map[string]json.RawMessage
			if !ok || len(raw) > 16<<10 || json.Unmarshal([]byte(raw), &obj) != nil || len(obj) == 0 {
				return nil, harness.ErrExecutionConflict
			}
			if key == "deerflow_handoff_v1" {
				var goal, latest *string
				if json.Unmarshal(obj["Goal"], &goal) != nil || json.Unmarshal(obj["Latest"], &latest) != nil || goal == nil || latest == nil ||
					!strings.Contains(m.Content, "\n\n"+marker+"\nGoal "+*goal+"\nLatest "+*latest+"\n") {
					return nil, harness.ErrExecutionConflict
				}
			}
		default:
			out.Extra[key] = value
		}
	}
	return &out, nil
}

func legacyMessage(ctx context.Context, tx *sql.Tx, id string, m *schema.Message, pending map[string]string) (*session.Event, error) {
	// Provider-private messages, handoffs and model reasoning may only be
	// replayed by the original engine. Never flatten them into user text.
	for key := range m.Extra {
		switch key {
		case "_eino_msg_id", "openai-request-id":
			// Transport correlation keys contain no prompt material.
			// Neither value is forwarded to the new provider.
		case "deerflow_tool_coverage_v1", "deerflow_tool_outcome_v1":
			// Eino's accounting annotations accompany the visible result.
			// They are not receipts and cannot authorize any operation.
			if value, ok := m.Extra[key].(string); m.Role != schema.Tool || !ok || value == "" {
				return nil, harness.ErrExecutionConflict
			}
		case "deerflow_tool_cleaned_v1":
			if m.Role != schema.Tool || m.Extra[key] != true || m.Extra["deerflow_tool_coverage_v1"] == nil {
				return nil, harness.ErrExecutionConflict
			}
		case "deerflow_output_consolidated":
			// A completed output continuation already contains the entire
			// visible reply. Partial continuations remain unsupported.
			if m.Role != schema.Assistant || m.Extra[key] != true || len(m.ToolCalls) > 0 || m.Content == "" || len(m.AssistantGenMultiContent) > 0 {
				return nil, harness.ErrExecutionConflict
			}
		default:
			return nil, fmt.Errorf("%w: unsupported private message metadata", harness.ErrExecutionConflict)
		}
	}
	if m.ReasoningContent != "" || m.Name != "" || len(m.MultiContent) > 0 ||
		(len(m.AssistantGenMultiContent) > 0 || len(m.ToolCalls) > 0) && m.Role != schema.Assistant ||
		(len(pending) != 0 || m.ToolCallID != "" || m.ToolName != "") && m.Role != schema.Tool ||
		len(m.UserInputMultiContent) > 0 && m.Role != schema.User && m.Role != schema.Tool {
		return nil, harness.ErrExecutionConflict
	}
	e := session.NewEvent(ctx, "")
	e.Author = "lead"
	c := &genai.Content{Role: genai.RoleUser}
	e.Content = c
	switch m.Role {
	case schema.User:
		e.Author = "user"
		for _, part := range m.UserInputMultiContent {
			if part.ToolSearchResult != nil || part.Video != nil || part.File != nil {
				return nil, harness.ErrPermissionDenied
			}
			if part.Type == schema.ChatMessagePartTypeText {
				if part.Image != nil || part.Audio != nil || len(part.Extra) > 0 {
					return nil, harness.ErrPermissionDenied
				}
				c.Parts = append(c.Parts, &genai.Part{Text: part.Text})
				continue
			}
			metadata, _ := part.Extra["deerflow_asset_ref"].(string)
			var ref, stored harness.AssetRef
			if json.Unmarshal([]byte(metadata), &ref) != nil || ref.SessionID != id || (ref.Kind != harness.AssetImage && ref.Kind != harness.AssetAudio) {
				return nil, harness.ErrPermissionDenied
			}
			var media schema.MessagePartCommon
			switch {
			case part.Type == schema.ChatMessagePartTypeImageURL && ref.Kind == harness.AssetImage && part.Image != nil && part.Audio == nil:
				media = part.Image.MessagePartCommon
			case part.Type == schema.ChatMessagePartTypeAudioURL && ref.Kind == harness.AssetAudio && part.Audio != nil && part.Image == nil:
				media = part.Audio.MessagePartCommon
			default:
				return nil, harness.ErrPermissionDenied
			}
			if len(part.Extra) != 1 || len(media.Extra) > 0 || part.File != nil || part.Video != nil || media.FileID != nil || media.Base64Data != nil || media.URL == nil || *media.URL != harness.AssetURI(ref) || media.MIMEType != ref.MimeType {
				return nil, harness.ErrPermissionDenied
			}
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT metadata FROM harness_assets WHERE session_id=? AND id=?`, id, ref.ID).Scan(&raw); err != nil {
				return nil, err
			}
			if json.Unmarshal(raw, &stored) != nil || stored != ref {
				return nil, harness.ErrPermissionDenied
			}
			normalized, err := json.Marshal(stored)
			if err != nil {
				return nil, err
			}
			c.Parts = append(c.Parts, &genai.Part{FileData: &genai.FileData{DisplayName: string(normalized), FileURI: harness.AssetURI(stored), MIMEType: stored.MimeType}})
		}
	case schema.Assistant:
		c.Role = genai.RoleModel
		var joined strings.Builder
		for _, part := range m.AssistantGenMultiContent {
			if part.Type != schema.ChatMessagePartTypeText || part.Reasoning != nil || part.Image != nil || part.Audio != nil || part.Video != nil || len(part.Extra) > 0 || part.Text == "" {
				return nil, harness.ErrExecutionConflict
			}
			joined.WriteString(part.Text)
			c.Parts = append(c.Parts, &genai.Part{Text: part.Text})
		}
		if len(c.Parts) > 0 && m.Content != "" && m.Content != joined.String() {
			return nil, harness.ErrExecutionConflict
		}
	case schema.Tool:
		name := pending[m.ToolCallID]
		if name == "" || m.ToolName != "" && m.ToolName != name {
			return nil, harness.ErrExecutionConflict
		}
		// Eino can persist an MCP text envelope as a typed input part.
		// Keep the envelope verbatim, without flattening media, choosing
		// between conflicting representations or combining distinct parts.
		text := m.Content
		if parts := m.UserInputMultiContent; len(parts) != 0 {
			p := parts[0]
			if len(parts) != 1 || p.Type != schema.ChatMessagePartTypeText || p.Text == "" ||
				p.Image != nil || p.Audio != nil || p.Video != nil || p.File != nil || p.ToolSearchResult != nil || len(p.Extra) != 0 ||
				text != "" && text != p.Text {
				return nil, harness.ErrExecutionConflict
			}
			text = p.Text
		}
		delete(pending, m.ToolCallID)
		c.Parts = []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: name, ID: m.ToolCallID, Response: map[string]any{"result": text}}}}
		return e, nil
	default:
		return nil, fmt.Errorf("%w: unsupported Eino message role", harness.ErrExecutionConflict)
	}
	if len(c.Parts) == 0 && m.Content != "" {
		c.Parts = append(c.Parts, &genai.Part{Text: m.Content})
	}
	for _, call := range m.ToolCalls {
		var args map[string]any
		raw := []byte(call.Function.Arguments)
		if (call.Type != "" && call.Type != "function") || len(call.Extra) > 0 || call.ID == "" || call.Function.Name == "" || adkControl(call.Function.Name) || pending[call.ID] != "" ||
			!toolargs.ADKObject(raw, strings.HasPrefix(call.Function.Name, "mcp_")) || json.Unmarshal(raw, &args) != nil || args == nil {
			return nil, harness.ErrExecutionConflict
		}
		pending[call.ID] = call.Function.Name
		c.Parts = append(c.Parts, &genai.Part{FunctionCall: &genai.FunctionCall{ID: call.ID, Name: call.Function.Name, Args: args}})
	}
	if len(c.Parts) == 0 {
		return nil, harness.ErrExecutionConflict
	}
	return e, nil
}
