package acp

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const maxTrackedToolCalls = 200

// ToolCall tracks one tool invocation observed live or reconstructed from history.
type ToolCall struct {
	CallID       string
	Name         string
	Status       string
	ReceiptState string
	Summary      string
	Error        string
	StartedAt    *time.Time
	CompletedAt  *time.Time
}

// Idle reports the end of a prompt that this connection observed running.
type Idle struct {
	StopReason string
	Error      string
	Execution  *Execution
}

func executionFromMeta(meta json.RawMessage) *Execution {
	var fields map[string]struct {
		Execution *Execution `json:"execution"`
	}
	if json.Unmarshal(meta, &fields) != nil {
		return nil
	}
	return fields[ExtensionsMetaKey].Execution
}

type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// PermissionRequest is a live tool approval request from a member run. It
// stays pending until Select or Reject is called.
type PermissionRequest struct {
	SessionID   string             `json:"sessionId"`
	Title       string             `json:"title"`
	Description string             `json:"description,omitempty"`
	Subject     json.RawMessage    `json:"subject,omitempty"`
	Options     []PermissionOption `json:"options"`
	Meta        struct {
		// The Bridge carries the daemon's metadata under ExtensionsMetaKey.
		DeerFlow struct {
			// MCPServer and MCPTool name the MCP origin of the tool, when the
			// daemon reports it.
			CredentialForm        json.RawMessage `json:"credentialForm,omitempty"`
			MCPServer             string          `json:"mcpServer"`
			MCPTool               string          `json:"mcpTool"`
			TrustedBuiltin        bool            `json:"trustedBuiltin"`
			CanRemember           bool            `json:"canRemember,omitempty"`
			Risk                  string          `json:"risk,omitempty"`
			ReviewDecision        string          `json:"reviewDecision,omitempty"`
			RequiresHuman         bool            `json:"requiresHuman"`
			Operation             string          `json:"operation"`
			NormalizedTarget      string          `json:"normalizedTarget"`
			ExternalDocumentRead  bool            `json:"externalDocumentRead,omitempty"`
			ExternalDocumentWrite bool            `json:"externalDocumentWrite,omitempty"`
			ExpectedFileVersion   string          `json:"expectedFileVersion"`
			BindingID             string          `json:"bindingId"`
			ApprovalID            string          `json:"approvalId"`
			ToolCallID            string          `json:"toolCallId"`
			ExecutionRunID        string          `json:"executionRunId"`
			ArgumentsDigest       string          `json:"argumentsDigest"`
			ResourceIdentity      string          `json:"resourceIdentity"`
			ConfigVersion         int64           `json:"configVersion"`
		} `json:"io.github.omengye.deerflow/extensions"`
	} `json:"_meta"`

	respond func(any, *RPCError)
	once    sync.Once
}

// Select answers with an offered option. It reports false for an unknown ID.
func (p *PermissionRequest) Select(optionID string) bool {
	for _, o := range p.Options {
		if o.OptionID == optionID {
			p.answer(map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": optionID}})
			return true
		}
	}
	return false
}

// Reject uses only the one-use rejection offered by this request.
func (p *PermissionRequest) Reject() {
	if id := p.Option("reject_once"); id != "" && p.Select(id) {
		return
	}
	p.interrupt()
}

func (p *PermissionRequest) interrupt() {
	p.answer(map[string]any{"outcome": map[string]string{"outcome": "cancelled"}})
}

// Option returns the first option of a kind, such as "allow_once".
func (p *PermissionRequest) Option(kind string) string {
	for _, o := range p.Options {
		if o.Kind == kind {
			return o.OptionID
		}
	}
	return ""
}

func (p *PermissionRequest) answer(result any) {
	p.once.Do(func() {
		if p.respond != nil {
			p.respond(result, nil)
		}
	})
}

// Turn collects the updates of one tracked session.
type Turn struct {
	mu          sync.Mutex
	changed     chan struct{}
	running     bool
	idle        *Idle
	order       []string
	text        map[string]*strings.Builder
	userMessage string
	permissions []*PermissionRequest
	dismissed   bool
	tools       bool
	toolOrder   []string
	toolCalls   map[string]*ToolCall
	toolRev     uint64
}

func newTurn() *Turn {
	return &Turn{
		changed:   make(chan struct{}, 1),
		text:      map[string]*strings.Builder{},
		toolCalls: map[string]*ToolCall{},
	}
}

// Changed signals that the turn has new state to read.
func (t *Turn) Changed() <-chan struct{} { return t.changed }

func (t *Turn) signal() {
	select {
	case t.changed <- struct{}{}:
	default:
	}
}

// Idle returns the observed end of the prompt, if any.
func (t *Turn) Idle() *Idle {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.idle
}

// Observed reports whether this connection saw the given user message
// inserted, which means its live updates belong to that run.
func (t *Turn) Observed(messageID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return messageID != "" && t.userMessage == messageID
}

// ToolsUsed reports whether the run started a tool call.
func (t *Turn) ToolsUsed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tools
}

// ToolCalls returns a deep copy of observed tool calls in appearance order
// together with a monotonic revision counter that increments on state changes.
func (t *Turn) ToolCalls() ([]ToolCall, uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.toolOrder) == 0 {
		return nil, t.toolRev
	}
	out := make([]ToolCall, 0, len(t.toolOrder))
	for _, id := range t.toolOrder {
		tc := t.toolCalls[id]
		if tc == nil {
			continue
		}
		cp := *tc
		if tc.StartedAt != nil {
			s := *tc.StartedAt
			cp.StartedAt = &s
		}
		if tc.CompletedAt != nil {
			c := *tc.CompletedAt
			cp.CompletedAt = &c
		}
		out = append(out, cp)
	}
	return out, t.toolRev
}

// Answer is the last assistant message of the turn. Tool calls separate
// assistant messages, so earlier messages are intermediate narration.
func (t *Turn) Answer() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.order) - 1; i >= 0; i-- {
		if text := strings.TrimSpace(t.text[t.order[i]].String()); text != "" {
			return text
		}
	}
	return ""
}

// Permission returns the oldest unanswered permission request.
func (t *Turn) Permission() *PermissionRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.permissions) == 0 {
		return nil
	}
	return t.permissions[0]
}

// Resolve removes an answered permission request.
func (t *Turn) Resolve(p *PermissionRequest) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, item := range t.permissions {
		if item == p {
			t.permissions = append(t.permissions[:i], t.permissions[i+1:]...)
			return
		}
	}
}

func (t *Turn) addPermission(p *PermissionRequest) bool {
	t.mu.Lock()
	if t.dismissed {
		t.mu.Unlock()
		return false
	}
	t.permissions = append(t.permissions, p)
	t.mu.Unlock()
	t.signal()
	return true
}

// dismiss rejects requests nobody will answer once tracking stops.
func (t *Turn) dismiss() {
	t.mu.Lock()
	t.dismissed = true
	pending := t.permissions
	t.permissions = nil
	t.mu.Unlock()
	for _, p := range pending {
		p.interrupt()
	}
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (t *Turn) apply(raw json.RawMessage) {
	var u struct {
		Kind       string          `json:"sessionUpdate"`
		State      string          `json:"state"`
		StopReason string          `json:"stopReason"`
		Error      json.RawMessage `json:"error"`
		MessageID  string          `json:"messageId"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"toolCallId"`
		Title      string          `json:"title"`
		Status     string          `json:"status"`
		RawInput   json.RawMessage `json:"rawInput"`
		Meta       json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	t.mu.Lock()
	switch u.Kind {
	case "user_message":
		t.userMessage = u.MessageID
	case "tool_call", "tool_call_update":
		t.tools = true
		t.applyToolUpdate(u.Kind, u.ToolCallID, u.Title, u.Status, u.RawInput, u.Content, u.Meta)
	case "tool_call_content_chunk":
		t.tools = true
	case "state_update":
		switch u.State {
		case "running", "requires_action":
			t.running = true
		case "idle":
			if t.running {
				t.running = false
				idle := &Idle{StopReason: u.StopReason, Execution: executionFromMeta(u.Meta)}
				if len(u.Error) > 0 && string(u.Error) != "null" {
					idle.Error = string(u.Error)
				}
				t.idle = idle
			}
		}
	case "agent_message_chunk":
		var block contentBlock
		if u.MessageID != "" && json.Unmarshal(u.Content, &block) == nil && block.Type == "text" {
			t.message(u.MessageID).WriteString(block.Text)
		}
	case "agent_message":
		var blocks []contentBlock
		if u.MessageID != "" && json.Unmarshal(u.Content, &blocks) == nil {
			b := t.message(u.MessageID)
			b.Reset()
			for _, block := range blocks {
				if block.Type == "text" {
					b.WriteString(block.Text)
				}
			}
		}
	}
	t.mu.Unlock()
	t.signal()
}

func (t *Turn) applyToolUpdate(kind, callID, title, status string, rawInput, content, meta json.RawMessage) {
	id := strings.TrimSpace(callID)
	if id == "" {
		id = fmt.Sprintf("call-%d", len(t.toolOrder)+1)
	}
	now := time.Now().UTC()
	tc, exists := t.toolCalls[id]
	changed := false
	if !exists {
		if len(t.toolOrder) >= maxTrackedToolCalls {
			return
		}
		tc = &ToolCall{CallID: id, StartedAt: &now}
		t.toolCalls[id] = tc
		t.toolOrder = append(t.toolOrder, id)
		changed = true
	}
	if title = strings.TrimSpace(title); title != "" && tc.Name != title {
		tc.Name = title
		changed = true
	}
	if status = strings.TrimSpace(status); status == "" && kind == "tool_call" && tc.Status == "" {
		status = "pending"
	}
	if status != "" && tc.Status != status {
		tc.Status = status
		changed = true
	}
	if summary := summarizeRawInput(rawInput); summary != "" && tc.Summary == "" {
		tc.Summary = summary
		changed = true
	}
	receiptState, receiptErr, extActivity := parseToolMeta(meta)
	if receiptState != "" && tc.ReceiptState != receiptState {
		tc.ReceiptState = receiptState
		changed = true
	}
	if receiptErr != "" {
		errText := compactText(receiptErr, 300, 600)
		if errText != "" && tc.Error != errText {
			tc.Error = errText
			changed = true
		}
	}
	if extActivity != "" {
		act := compactText(extActivity, 160, 320)
		if act != "" && tc.Summary != act {
			tc.Summary = act
			changed = true
		}
	}
	if isFailedToolState(tc.Status, tc.ReceiptState) && tc.Error == "" {
		if errText := extractACPContentText(content); errText != "" {
			errText = compactText(errText, 300, 600)
			if errText != "" && tc.Error != errText {
				tc.Error = errText
				changed = true
			}
		}
	}
	if (tc.Status == "completed" || tc.Status == "failed") && tc.CompletedAt == nil {
		tc.CompletedAt = &now
	}
	if changed {
		t.toolRev++
	}
}

func isFailedToolState(status, receiptState string) bool {
	if status == "failed" {
		return true
	}
	switch receiptState {
	case "failed", "not_executed", "no_effect", "uncertain":
		return true
	}
	return false
}

type toolMetaPayload struct {
	Receipt *struct {
		State string `json:"state"`
		Error string `json:"error"`
	} `json:"receipt"`
	ExternalToolActivity string `json:"externalToolActivity"`
}

func parseToolMeta(raw json.RawMessage) (receiptState, receiptErr, extActivity string) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", "", ""
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return "", "", ""
	}
	extRaw := m[ExtensionsMetaKey]
	if len(extRaw) == 0 {
		extRaw = m["deerflow"]
	}
	if len(extRaw) == 0 {
		return "", "", ""
	}
	var payload toolMetaPayload
	if json.Unmarshal(extRaw, &payload) != nil {
		return "", "", ""
	}
	if payload.Receipt != nil {
		receiptState = strings.TrimSpace(payload.Receipt.State)
		receiptErr = strings.TrimSpace(payload.Receipt.Error)
	}
	extActivity = strings.TrimSpace(payload.ExternalToolActivity)
	return receiptState, receiptErr, extActivity
}

var summaryPriorityKeys = []string{
	"path", "file_path", "command", "cmd", "query", "url",
	"pattern", "member", "agent", "tool_name", "name", "title", "target",
}

func summarizeRawInput(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || len(obj) == 0 {
		return ""
	}
	for _, key := range summaryPriorityKeys {
		val, ok := obj[key]
		if !ok || val == nil {
			continue
		}
		if s, ok := val.(string); ok {
			if c := compactText(s, 160, 320); c != "" {
				return c
			}
		}
	}
	return ""
}

func extractACPContentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var entries []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Content *struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &entries) != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.Content != nil && entry.Content.Type == "text" && strings.TrimSpace(entry.Content.Text) != "" {
			return entry.Content.Text
		}
		if entry.Type == "text" && strings.TrimSpace(entry.Text) != "" {
			return entry.Text
		}
	}
	return ""
}

func compactText(s string, maxRunes, maxBytes int) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	if utf8.RuneCountInString(joined) <= maxRunes && len(joined) <= maxBytes {
		return joined
	}
	var b strings.Builder
	runes := 0
	for _, r := range joined {
		rl := utf8.RuneLen(r)
		if runes+1 > maxRunes || b.Len()+rl > maxBytes {
			break
		}
		b.WriteRune(r)
		runes++
	}
	return strings.TrimSpace(b.String()) + "…"
}

func (t *Turn) message(id string) *strings.Builder {
	b := t.text[id]
	if b == nil {
		b = &strings.Builder{}
		t.text[id] = b
		t.order = append(t.order, id)
	}
	return b
}
