package acp

import (
	"encoding/json"
	"strings"
	"sync"
)

// Idle reports the end of a prompt that this connection observed running.
type Idle struct {
	StopReason string
	Error      string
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
			MCPServer string `json:"mcpServer"`
			MCPTool   string `json:"mcpTool"`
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

// Reject cancels the request; the member sees the tool as not approved.
func (p *PermissionRequest) Reject() {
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
}

func newTurn() *Turn {
	return &Turn{changed: make(chan struct{}, 1), text: map[string]*strings.Builder{}}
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
		p.Reject()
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
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	t.mu.Lock()
	switch u.Kind {
	case "user_message":
		t.userMessage = u.MessageID
	case "tool_call", "tool_call_update", "tool_call_content_chunk":
		t.tools = true
	case "state_update":
		switch u.State {
		case "running", "requires_action":
			t.running = true
		case "idle":
			if t.running {
				t.running = false
				idle := &Idle{StopReason: u.StopReason}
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

func (t *Turn) message(id string) *strings.Builder {
	b := t.text[id]
	if b == nil {
		b = &strings.Builder{}
		t.text[id] = b
		t.order = append(t.order, id)
	}
	return b
}
