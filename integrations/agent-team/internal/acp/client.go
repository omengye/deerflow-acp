package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ExtensionsMetaKey is where the v2 Bridge publishes DeerFlow capabilities.
const ExtensionsMetaKey = "io.github.omengye.deerflow/extensions"

const (
	PromptLookupMethod    = "_deerflow/prompts/lookup"
	ExecutionGetMethod    = "_deerflow/executions/get"
	ExecutionResumeMethod = "_deerflow/executions/resume"
	ExecutionCancelMethod = "_deerflow/executions/cancel"
	// ExecutionConflict means the execution's version changed; read it again.
	ExecutionConflict = -32013
	HistoryListMethod = "_deerflow/history/list"
)

// SessionNotFound is the ACP code for an unknown session.
const SessionNotFound = -32002

// MCPServer is an ACP v2 stdio or HTTP MCP server definition.
type MCPServer struct {
	Type    string   `json:"type,omitempty"` // "stdio" (default) or "http"
	Name    string   `json:"name"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	Env     []EnvVar `json:"env,omitempty"`
	URL     string   `json:"url,omitempty"`
	Headers []EnvVar `json:"headers,omitempty"`
}

type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func (s MCPServer) MarshalJSON() ([]byte, error) {
	if s.Type == "http" {
		headers := s.Headers
		if headers == nil {
			headers = []EnvVar{}
		}
		return json.Marshal(struct {
			Type    string   `json:"type"`
			Name    string   `json:"name"`
			URL     string   `json:"url"`
			Headers []EnvVar `json:"headers"`
		}{"http", s.Name, s.URL, headers})
	}
	args := s.Args
	if args == nil {
		args = []string{}
	}
	env := s.Env
	if env == nil {
		env = []EnvVar{}
	}
	return json.Marshal(struct {
		Type    string   `json:"type"`
		Name    string   `json:"name"`
		Command string   `json:"command"`
		Args    []string `json:"args"`
		Env     []EnvVar `json:"env"`
	}{"stdio", s.Name, s.Command, args, env})
}

// Spec starts a Bridge process.
type Spec struct {
	Command string
	Args    []string
	Dir     string
	Env     []string
	Stderr  io.Writer
}

type Client struct {
	peer     *peer
	cmd      *exec.Cmd
	exited   chan struct{}
	methods  map[string]bool
	mcpStdio bool
	mcpHTTP  bool

	mu    sync.Mutex
	turns map[string]*Turn
}

// Start launches the Bridge and negotiates ACP v2.
func Start(ctx context.Context, spec Spec) (*Client, error) {
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = append(os.Environ(), spec.Env...)
	// Daemon diagnostics may contain provider details; callers decide where they go.
	cmd.Stderr = spec.Stderr
	return StartCommand(ctx, cmd)
}

// StartCommand starts a prepared Bridge command and manages its stdio and
// process lifetime. Close waits for the child to exit.
func StartCommand(ctx context.Context, cmd *exec.Cmd) (*Client, error) {
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, fmt.Errorf("start ACP Bridge: %w", err)
	}
	c := newClient(stdout, stdin)
	c.cmd = cmd
	c.exited = make(chan struct{})
	go func() {
		<-c.peer.done
		_ = cmd.Wait()
		close(c.exited)
	}()
	go func() {
		// The Bridge exiting closes stdout, which ends the reader and peer.
		<-c.exited
		c.peer.close(errors.New("ACP Bridge exited"))
	}()
	if err = c.initialize(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Connect wraps an existing transport, used by tests and embedders.
func Connect(ctx context.Context, r io.ReadCloser, w io.WriteCloser) (*Client, error) {
	c := newClient(r, w)
	if err := c.initialize(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func newClient(r io.ReadCloser, w io.WriteCloser) *Client {
	c := &Client{turns: map[string]*Turn{}, methods: map[string]bool{}}
	c.peer = newPeer(r, w, c)
	return c
}

func (c *Client) initialize(ctx context.Context) error {
	var resp struct {
		Version      int `json:"protocolVersion"`
		Capabilities struct {
			Session *struct {
				MCP *struct {
					Stdio json.RawMessage `json:"stdio"`
					HTTP  json.RawMessage `json:"http"`
				} `json:"mcp"`
			} `json:"session"`
		} `json:"capabilities"`
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	params := map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "deerflow-agent-team", "version": "0.1.0"}, "capabilities": map[string]any{}}
	if err := c.peer.call(ctx, "initialize", params, &resp); err != nil {
		return fmt.Errorf("initialize ACP v2: %w", err)
	}
	if resp.Version != 2 || resp.Capabilities.Session == nil {
		return errors.New("the Bridge did not negotiate ACP v2 sessions; use a current deerflow-acp with --protocol v2")
	}
	if resp.Capabilities.Session.MCP != nil {
		c.mcpStdio = len(resp.Capabilities.Session.MCP.Stdio) > 0 && string(resp.Capabilities.Session.MCP.Stdio) != "null"
		c.mcpHTTP = len(resp.Capabilities.Session.MCP.HTTP) > 0 && string(resp.Capabilities.Session.MCP.HTTP) != "null"
	}
	if !c.mcpStdio && !c.mcpHTTP {
		return errors.New("the Bridge does not accept MCP servers in sessions")
	}
	collectMethods(resp.Meta[ExtensionsMetaKey], c.methods)
	return nil
}

// collectMethods mirrors the Bridge: every advertised "...Method" string
// naming a _deerflow/ RPC is forwarded to the daemon.
func collectMethods(raw json.RawMessage, out map[string]bool) {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return
	}
	var walk func(any)
	walk = func(v any) {
		fields, ok := v.(map[string]any)
		if !ok {
			return
		}
		for key, item := range fields {
			if s, ok := item.(string); ok {
				if strings.HasSuffix(key, "Method") && strings.HasPrefix(s, "_deerflow/") {
					out[s] = true
				}
				continue
			}
			walk(item)
		}
	}
	walk(value)
}

// Supports reports whether the daemon advertised a DeerFlow extension method.
func (c *Client) Supports(method string) bool { return c.methods[method] }

// SupportsStdioMCP reports whether the daemon accepts stdio MCP servers.
func (c *Client) SupportsStdioMCP() bool { return c.mcpStdio }

// SupportsHTTPMCP reports whether the daemon accepts streamable HTTP MCP servers.
func (c *Client) SupportsHTTPMCP() bool { return c.mcpHTTP }

func (c *Client) Done() <-chan struct{} { return c.peer.done }

func (c *Client) Close() {
	c.peer.close(io.EOF)
	if c.cmd != nil && c.exited != nil {
		select {
		case <-c.exited:
		case <-time.After(3 * time.Second):
			_ = c.cmd.Process.Kill()
			<-c.exited
		}
	}
}

func (c *Client) NewSession(ctx context.Context, cwd string, servers []MCPServer) (string, error) {
	var out struct {
		SessionID string `json:"sessionId"`
	}
	params := map[string]any{"cwd": cwd, "mcpServers": nonNil(servers)}
	if err := c.peer.call(ctx, "session/new", params, &out); err != nil {
		return "", err
	}
	if out.SessionID == "" {
		return "", errors.New("session/new returned no session ID")
	}
	return out.SessionID, nil
}

var ErrTeamMode = errors.New("member daemon did not confirm team-controlled approvals")

type sessionOptions struct {
	Options []struct {
		ID    string          `json:"configId"`
		Value json.RawMessage `json:"currentValue"`
	} `json:"configOptions"`
}

func (out sessionOptions) requireApproval(mode string) error {
	for _, option := range out.Options {
		var actual string
		if option.ID == "approval" && json.Unmarshal(option.Value, &actual) == nil && actual == mode {
			return nil
		}
	}
	return ErrTeamMode
}

func (c *Client) SetTeamApproval(ctx context.Context, id string) error {
	return c.setApproval(ctx, id, "team_controlled")
}

// Older gateways only relay general tool requests in ask mode. Never grant
// a standing daemon permission: the coordinator answers each request once.
func (c *Client) SetMemberTools(ctx context.Context, id string) (string, error) {
	err := c.setApproval(ctx, id, "team_tools")
	var rpc *RPCError
	if errors.As(err, &rpc) && rpc.Code == -32602 {
		return "ask", c.setApproval(ctx, id, "ask")
	}
	return "team_tools", err
}

func (c *Client) setApproval(ctx context.Context, id, mode string) error {
	var out sessionOptions
	if err := c.peer.call(ctx, "session/set_config_option", map[string]string{"sessionId": id, "configId": "approval", "type": "id", "value": mode}, &out); err != nil {
		var rpc *RPCError
		if errors.As(err, &rpc) {
			return errors.Join(ErrTeamMode, err)
		}
		return err
	}
	return out.requireApproval(mode)
}

// ResumeSession attaches without replaying history. Managed sessions must
// still be in their original approval mode after a disconnection.
func (c *Client) ResumeSession(ctx context.Context, id, cwd string, servers []MCPServer, mode string) error {
	params := map[string]any{"sessionId": id, "cwd": cwd, "mcpServers": nonNil(servers)}
	var out sessionOptions
	if err := c.peer.call(ctx, "session/resume", params, &out); err != nil {
		return err
	}
	if mode == "" {
		mode = "team_controlled"
	}
	return out.requireApproval(mode)
}

// CloseSession detaches the session so other clients, such as the desktop,
// can open it. It keeps the conversation.
func (c *Client) CloseSession(ctx context.Context, id string) error {
	return c.peer.call(ctx, "session/close", map[string]any{"sessionId": id}, nil)
}

// Prompt submits text once per idempotency key and returns the inserted user
// message ID. Resubmitting a key returns the original message ID without
// running the prompt again.
func (c *Client) Prompt(ctx context.Context, sessionID, text, key string) (string, error) {
	var out struct {
		MessageID string `json:"messageId"`
	}
	params := map[string]any{"sessionId": sessionID, "prompt": []map[string]string{{"type": "text", "text": text}}, "idempotencyKey": key}
	if err := c.peer.call(ctx, "session/prompt", params, &out); err != nil {
		return "", err
	}
	if out.MessageID == "" {
		return "", errors.New("session/prompt returned no message ID")
	}
	return out.MessageID, nil
}

func (c *Client) Cancel(sessionID string) error {
	return c.peer.notify("session/cancel", map[string]string{"sessionId": sessionID})
}

// LookupPrompt reads the durable admission for a key on the attached session.
// A successful empty response means the daemon never admitted that key.
func (c *Client) LookupPrompt(ctx context.Context, sessionID, key string) (string, error) {
	var out struct {
		MessageID string `json:"messageId"`
	}
	err := c.peer.call(ctx, PromptLookupMethod, map[string]string{"sessionId": sessionID, "idempotencyKey": key}, &out)
	return out.MessageID, err
}

// RunID derives the daemon run from a v2 user message ID ("<run>/user").
func RunID(messageID string) string {
	run, ok := strings.CutSuffix(messageID, "/user")
	if !ok {
		return ""
	}
	return run
}

type Execution struct {
	RunID         string          `json:"runId"`
	Status        string          `json:"status"`
	Version       int64           `json:"version"`
	WaitingInputs json.RawMessage `json:"waitingInputs,omitempty"`
	Resumable     bool            `json:"resumable"`
	BlockedReason string          `json:"blockedReason,omitempty"`
}

func (c *Client) Execution(ctx context.Context, sessionID, runID string) (Execution, error) {
	var out Execution
	err := c.peer.call(ctx, ExecutionGetMethod, map[string]string{"sessionId": sessionID, "runId": runID}, &out)
	return out, err
}

// ResumeExecution continues a saved run from its checkpoint, for example one
// interrupted when the previous connection closed. It returns when the run
// stops again; permission requests arrive on the tracked turn meanwhile.
func (c *Client) ResumeExecution(ctx context.Context, sessionID, runID string, version int64) (string, error) {
	var out struct {
		StopReason string `json:"stopReason"`
	}
	params := map[string]any{"sessionId": sessionID, "runId": runID, "expectedVersion": version}
	err := c.peer.call(ctx, ExecutionResumeMethod, params, &out)
	return out.StopReason, err
}

// CancelExecution ends a run that waits for input. The daemon replays no
// tool and keeps its records.
func (c *Client) CancelExecution(ctx context.Context, sessionID, runID string, version int64) error {
	params := map[string]any{"sessionId": sessionID, "runId": runID, "expectedVersion": version}
	return c.peer.call(ctx, ExecutionCancelMethod, params, nil)
}

type EventContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type EventReceipt struct {
	State       string     `json:"state"`
	Error       string     `json:"error"`
	FailureCode string     `json:"failureCode"`
	CreatedAt   *time.Time `json:"createdAt"`
	UpdatedAt   *time.Time `json:"updatedAt"`
}

type Event struct {
	Sequence             int64           `json:"sequence"`
	RunID                string          `json:"runId"`
	Kind                 string          `json:"kind"`
	Text                 string          `json:"text"`
	ToolCallID           string          `json:"toolCallId"`
	ToolName             string          `json:"toolName"`
	Name                 string          `json:"name"`
	Status               string          `json:"status"`
	Arguments            json.RawMessage `json:"arguments"`
	Content              []EventContent  `json:"content"`
	Receipt              *EventReceipt   `json:"receipt"`
	ExternalToolActivity string          `json:"externalToolActivity"`
}

type HistoryPage struct {
	Events     []Event `json:"events"`
	NextCursor string  `json:"nextCursor"`
}

func (c *Client) History(ctx context.Context, sessionID, cursor string, limit int) (HistoryPage, error) {
	var out HistoryPage
	params := map[string]any{"sessionId": sessionID, "limit": limit}
	if cursor != "" {
		params["cursor"] = cursor
	}
	err := c.peer.call(ctx, HistoryListMethod, params, &out)
	return out, err
}

// FinalAnswer reads the last assistant text segment of a run from history.
// Tool boundaries separate segments, like live assistant message IDs.
// It also reports whether the run started tools.
func (c *Client) FinalAnswer(ctx context.Context, sessionID, runID string) (string, bool, error) {
	answer, tools, _, err := c.RunSummary(ctx, sessionID, runID)
	return answer, tools, err
}

// RunSummary reads a run's final assistant text segment, whether tools were
// started, and the reconstructed ordered list of tool calls from history.
func (c *Client) RunSummary(ctx context.Context, sessionID, runID string) (string, bool, []ToolCall, error) {
	var segment, last strings.Builder
	tools := false
	var toolOrder []string
	toolMap := map[string]*ToolCall{}
	upsert := func(id string) *ToolCall {
		if tc, ok := toolMap[id]; ok {
			return tc
		}
		if len(toolOrder) >= maxTrackedToolCalls {
			return nil
		}
		tc := &ToolCall{CallID: id}
		toolMap[id] = tc
		toolOrder = append(toolOrder, id)
		return tc
	}
	cursor := ""
	for {
		page, err := c.History(ctx, sessionID, cursor, 500)
		if err != nil {
			return "", false, nil, err
		}
		for _, e := range page.Events {
			if e.RunID != runID {
				continue
			}
			switch e.Kind {
			case "text_delta", "text":
				segment.WriteString(e.Text)
			case "tool_start", "tool_execute", "tool_update", "tool_end", "tool_reconciled":
				tools = true
				if e.Kind == "tool_start" || e.Kind == "tool_end" || e.Kind == "tool_reconciled" {
					if strings.TrimSpace(segment.String()) != "" {
						last.Reset()
						last.WriteString(segment.String())
					}
					segment.Reset()
				}
				id := strings.TrimSpace(e.ToolCallID)
				if id == "" {
					if e.ToolName == "" && e.Name == "" {
						// Synthetic boundary marker (e.g. fakeacp Say) with no tool metadata.
						continue
					}
					id = fmt.Sprintf("seq-%d", e.Sequence)
				}
				tc := upsert(id)
				if tc == nil {
					continue
				}
				name := strings.TrimSpace(e.ToolName)
				if name == "" {
					name = strings.TrimSpace(e.Name)
				}
				if name != "" {
					tc.Name = name
				}
				if summary := summarizeRawInput(e.Arguments); summary != "" && tc.Summary == "" {
					tc.Summary = summary
				}
				if act := compactText(e.ExternalToolActivity, 160, 320); act != "" {
					tc.Summary = act
				}
				status := strings.TrimSpace(e.Status)
				switch e.Kind {
				case "tool_start":
					if status == "" {
						status = "pending"
					}
				case "tool_execute", "tool_update":
					if status == "" {
						status = "in_progress"
					}
				case "tool_reconciled":
					if status != "completed" {
						status = "failed"
					}
				}
				if status != "" {
					tc.Status = status
				}
				if e.Receipt != nil {
					if st := strings.TrimSpace(e.Receipt.State); st != "" {
						tc.ReceiptState = st
					}
					if errText := compactText(e.Receipt.Error, 300, 600); errText != "" {
						tc.Error = errText
					}
					if e.Receipt.CreatedAt != nil && !e.Receipt.CreatedAt.IsZero() && tc.StartedAt == nil {
						s := e.Receipt.CreatedAt.UTC()
						tc.StartedAt = &s
					}
					if e.Receipt.UpdatedAt != nil && !e.Receipt.UpdatedAt.IsZero() && (tc.Status == "completed" || tc.Status == "failed") {
						u := e.Receipt.UpdatedAt.UTC()
						tc.CompletedAt = &u
					}
				}
				if isFailedToolState(tc.Status, tc.ReceiptState) && tc.Error == "" {
					errText := ""
					for _, item := range e.Content {
						if item.Type == "text" && strings.TrimSpace(item.Text) != "" {
							errText = item.Text
							break
						}
					}
					if errText == "" {
						errText = e.Text
					}
					if compacted := compactText(errText, 300, 600); compacted != "" {
						tc.Error = compacted
					}
				}
			case "subagent_start", "subagent_suspended", "subagent_resumed", "subagent_end":
				if e.ToolCallID == "" {
					continue
				}
				tools = true
				id := "subagent:" + e.RunID + ":" + e.ToolCallID
				tc := upsert(id)
				if tc == nil {
					continue
				}
				name := strings.TrimSpace(e.ToolName)
				if name == "" && tc.Name == "" {
					name = "Subagent"
				}
				if name != "" {
					tc.Name = name
				}
				if e.Kind == "subagent_end" {
					if e.Status == "completed" {
						tc.Status = "completed"
					} else {
						tc.Status = "failed"
						for _, item := range e.Content {
							if item.Type == "text" && strings.TrimSpace(item.Text) != "" {
								tc.Error = compactText(item.Text, 300, 600)
								break
							}
						}
					}
				} else {
					tc.Status = "in_progress"
				}
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	calls := make([]ToolCall, 0, len(toolOrder))
	for _, id := range toolOrder {
		calls = append(calls, *toolMap[id])
	}
	answer := strings.TrimSpace(segment.String())
	if answer == "" {
		answer = strings.TrimSpace(last.String())
	}
	return answer, tools, calls, nil
}

// Track starts collecting the live updates of one session. Only one turn per
// session is tracked; the caller must Untrack it.
func (c *Client) Track(sessionID string) (*Turn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.turns[sessionID] != nil {
		return nil, fmt.Errorf("session %s is already tracked", sessionID)
	}
	t := newTurn()
	c.turns[sessionID] = t
	return t, nil
}

func (c *Client) Untrack(sessionID string, t *Turn) {
	c.mu.Lock()
	if c.turns[sessionID] == t {
		delete(c.turns, sessionID)
	}
	c.mu.Unlock()
	t.dismiss()
}

func (c *Client) turn(sessionID string) *Turn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turns[sessionID]
}

func (c *Client) Notification(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	var n struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &n) != nil {
		return
	}
	if t := c.turn(n.SessionID); t != nil {
		t.apply(n.Update)
	}
}

func (c *Client) Request(method string, params json.RawMessage, respond func(any, *RPCError)) {
	switch method {
	case "session/request_permission":
		var req PermissionRequest
		if json.Unmarshal(params, &req) != nil {
			respond(nil, &RPCError{Code: -32602, Message: "invalid permission request"})
			return
		}
		req.respond = respond
		if t := c.turn(req.SessionID); t != nil && t.addPermission(&req) {
			return
		}
		req.Reject()
	case "_deerflow/ask_user_question":
		// Not advertised; members ask in their final answer instead.
		respond(map[string]string{"outcome": "cancelled"}, nil)
	default:
		respond(nil, &RPCError{Code: -32601, Message: "Method not supported by agent-team"})
	}
}

func nonNil(s []MCPServer) []MCPServer {
	if s == nil {
		return []MCPServer{}
	}
	return s
}
