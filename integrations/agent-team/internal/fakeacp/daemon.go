// Package fakeacp is a test double for a DeerFlow daemon behind the ACP v2
// Bridge. It keeps sessions and runs across connections like the daemon,
// deduplicates prompts by idempotency key, interrupts active runs when their
// connection closes and resumes them through the executions extension.
// Member team tools run through a real MCP client against the arguments the
// coordinator configured for the session.
package fakeacp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/tools"
)

// Script is a member's behaviour for one run. It returns the stop reason.
type Script func(r *Run) string

type Daemon struct {
	// Behave chooses the script for a prompt; Resume continues an interrupted run.
	Behave func(prompt string) Script
	Resume Script
	// NoExtensions hides the durable execution and history methods.
	NoExtensions bool
	// RefuseResume makes resume fail as the real daemon does for a run whose
	// client MCP connection ended: the run stays waiting until cancelled.
	RefuseResume string
	BusyOnResume func() bool
	// NoTeamMode rejects the team-controlled approval mode, like a daemon
	// that predates it.
	NoTeamMode bool
	// NoHTTPMCP omits http from advertised session MCP capabilities.
	NoHTTPMCP bool
	// DenyMCP simulates a daemon whose allow-list references an old executable.
	DenyMCP bool

	mu       sync.Mutex
	next     int
	sessions map[string]*session
	runs     map[string]*Run
	keys     map[string]string
	conns    []*Conn
	// Submissions counts prompts that started a new run.
	submissions int
	closes      int
}

type session struct {
	id       string
	cwd      string
	mcp      []mcpServer
	owner    *Conn
	running  *Run
	approval string
	marker   acp.Marker
	binding  acp.Binding
}

func (s *session) options() map[string]any {
	return map[string]any{"configOptions": []map[string]any{{"configId": "approval", "type": "id", "currentValue": s.approval}}}
}

type mcpHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type mcpServer struct {
	Type    string      `json:"type"`
	Name    string      `json:"name"`
	Command string      `json:"command"`
	Args    []string    `json:"args"`
	URL     string      `json:"url"`
	Headers []mcpHeader `json:"headers"`
}

// Run is one member run.
type Run struct {
	ID      string
	Session string
	Prompt  string
	Status  string // running, waiting_input, completed, cancelled, failed
	Version int64
	// Events is the run history, as returned by _deerflow/history/list.
	Events []map[string]any

	d        *Daemon
	conn     *Conn
	resumed  bool
	cancel   chan struct{}
	finished chan struct{}
	msgs     int
}

func New() *Daemon {
	return &Daemon{sessions: map[string]*session{}, runs: map[string]*Run{}, keys: map[string]string{}}
}

func (d *Daemon) id(prefix string) string {
	d.next++
	return prefix + strconv.Itoa(d.next)
}

// Submissions reports how many prompts started a run.
func (d *Daemon) Submissions() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.submissions
}

// Closes reports how many session/close requests succeeded.
func (d *Daemon) Closes() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closes
}

// SessionMCP returns the MCP server arguments a session was attached with.
func (d *Daemon) SessionMCP(id string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.sessions[id]; s != nil && len(s.mcp) > 0 {
		return append([]string{s.mcp[0].Command}, s.mcp[0].Args...)
	}
	return nil
}

// SessionHTTPMCP returns the first HTTP MCP server URL and headers a session
// was attached with.
func (d *Daemon) SessionHTTPMCP(id string) (string, map[string]string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.sessions[id]
	if s == nil || len(s.mcp) == 0 || s.mcp[0].Type != "http" {
		return "", nil, false
	}
	headers := make(map[string]string, len(s.mcp[0].Headers))
	for _, h := range s.mcp[0].Headers {
		headers[h.Name] = h.Value
	}
	return s.mcp[0].URL, headers, true
}

// Sessions returns the IDs of every session created so far.
func (d *Daemon) Sessions() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.sessions))
	for id := range d.sessions {
		out = append(out, id)
	}
	return out
}

// Approval returns a session's approval mode.
func (d *Daemon) Approval(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.sessions[id]; s != nil {
		return s.approval
	}
	return ""
}

// Runs returns a snapshot of the runs.
func (d *Daemon) Runs() []Run {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]Run, 0, len(d.runs))
	for _, r := range d.runs {
		out = append(out, Run{ID: r.ID, Session: r.Session, Prompt: r.Prompt, Status: r.Status})
	}
	return out
}

// Disconnect closes every connection, like a coordinator restart.
func (d *Daemon) Disconnect() {
	d.mu.Lock()
	conns := d.conns
	d.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

// Conn is one client connection.
type Conn struct {
	d       *Daemon
	in      *io.PipeReader
	out     *io.PipeWriter
	writeMu sync.Mutex
	mu      sync.Mutex
	next    int
	pending map[string]chan json.RawMessage
	done    chan struct{}
	once    sync.Once
}

// Connect opens a connection; the returned pipes belong to the client.
func (d *Daemon) Connect() (io.ReadCloser, io.WriteCloser) {
	clientR, agentW := io.Pipe()
	agentR, clientW := io.Pipe()
	c := &Conn{d: d, in: agentR, out: agentW, pending: map[string]chan json.RawMessage{}, done: make(chan struct{})}
	d.mu.Lock()
	d.conns = append(d.conns, c)
	d.mu.Unlock()
	go c.serve()
	return clientR, clientW
}

func (c *Conn) Close() {
	c.once.Do(func() {
		close(c.done)
		c.in.Close()
		c.out.Close()
		// A closed transport interrupts its active runs; the daemon keeps a
		// resumable checkpoint.
		c.d.mu.Lock()
		for _, s := range c.d.sessions {
			if s.owner == c {
				s.owner = nil
			}
		}
		var active []*Run
		for _, r := range c.d.runs {
			if r.conn == c && r.Status == "running" {
				active = append(active, r)
			}
		}
		c.d.mu.Unlock()
		for _, r := range active {
			r.interrupt()
		}
	})
}

func (c *Conn) send(m map[string]any) {
	m["jsonrpc"] = "2.0"
	data, _ := json.Marshal(m)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, _ = c.out.Write(append(data, '\n'))
}

func (c *Conn) update(sessionID string, u map[string]any) {
	c.send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": sessionID, "update": u}})
}

func (c *Conn) request(method string, params any) (json.RawMessage, bool) {
	c.mu.Lock()
	c.next++
	id := "a" + strconv.Itoa(c.next)
	ch := make(chan json.RawMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	c.send(map[string]any{"id": id, "method": method, "params": params})
	select {
	case r := <-ch:
		return r, true
	case <-c.done:
		return nil, false
	}
}

type frame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
}

func (c *Conn) serve() {
	defer c.Close()
	scanner := bufio.NewScanner(c.in)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		var f frame
		if json.Unmarshal(scanner.Bytes(), &f) != nil {
			return
		}
		if f.Method == "" {
			var id string
			_ = json.Unmarshal(f.ID, &id)
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				ch <- f.Result
			}
			continue
		}
		if len(f.ID) == 0 {
			c.notification(f.Method, f.Params)
			continue
		}
		go func(f frame) {
			if f.Method == "session/new" && c.d.DenyMCP {
				c.send(map[string]any{"id": f.ID, "error": map[string]any{
					"code": -32602, "message": "MCP launch denied", "data": map[string]string{"kind": "mcp_launch_denied"},
				}})
				return
			}
			if f.Method == acp.ExecutionResumeMethod && c.d.BusyOnResume != nil && c.d.BusyOnResume() {
				c.send(map[string]any{"id": f.ID, "error": map[string]any{
					"code": -32000, "message": "busy", "data": map[string]string{"kind": "session_busy"},
				}})
				return
			}
			result, code, msg := c.handle(f.Method, f.Params)
			if code != 0 {
				c.send(map[string]any{"id": f.ID, "error": map[string]any{"code": code, "message": msg}})
				return
			}
			c.send(map[string]any{"id": f.ID, "result": result})
		}(f)
	}
}

func (c *Conn) notification(method string, params json.RawMessage) {
	if method != "session/cancel" {
		return
	}
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(params, &p)
	c.d.mu.Lock()
	var r *Run
	if s := c.d.sessions[p.SessionID]; s != nil {
		r = s.running
	}
	c.d.mu.Unlock()
	if r != nil {
		select {
		case <-r.cancel:
		default:
			close(r.cancel)
		}
	}
}

func (c *Conn) handle(method string, raw json.RawMessage) (any, int, string) {
	d := c.d
	var p struct {
		SessionID       string           `json:"sessionId"`
		RunID           string           `json:"runId"`
		Cwd             string           `json:"cwd"`
		MCP             []mcpServer      `json:"mcpServers"`
		Prompt          []map[string]any `json:"prompt"`
		Key             string           `json:"idempotencyKey"`
		ExpectedVersion int64            `json:"expectedVersion"`
		Meta            map[string]struct {
			Marker acp.Marker `json:"teamSession"`
		} `json:"_meta"`
		acp.Marker
		Selections                                        []acp.Selection
		Selection                                         acp.Selection
		StepPurpose, ArtifactRevision, ExpectedPlanDigest string
	}
	_ = json.Unmarshal(raw, &p)
	switch method {
	case "initialize":
		meta := map[string]any{}
		if !d.NoExtensions {
			meta["io.github.omengye.deerflow/extensions"] = map[string]any{
				"team":             map[string]string{"capabilitiesMethod": "_deerflow/team/capabilities", "resolveMethod": "_deerflow/team/resolve", "bindingMethod": "_deerflow/team/binding", "discardMethod": "_deerflow/team/discard", "bindMethod": "_deerflow/team/bind"},
				"promptSubmission": map[string]any{"version": 1, "lookupMethod": "_deerflow/prompts/lookup"},
				"executions":       map[string]any{"version": 1, "getMethod": "_deerflow/executions/get", "resumeMethod": "_deerflow/executions/resume", "cancelMethod": "_deerflow/executions/cancel"},
				"history":          map[string]any{"listMethod": "_deerflow/history/list"},
			}
		}
		mcpCaps := map[string]any{"stdio": map[string]any{}}
		if !d.NoHTTPMCP {
			mcpCaps["http"] = map[string]any{}
		}
		return map[string]any{"protocolVersion": 2, "capabilities": map[string]any{"session": map[string]any{"prompt": map[string]any{}, "mcp": mcpCaps}}, "_meta": meta}, 0, ""
	case "_deerflow/team/capabilities":
		return map[string]any{"nodeId": "fake-node", "workspaceKey": team.Identity(p.Cwd), "storageDomain": "fake", "supportedScopes": []string{"readWorkspace", "writeFiles", "writeDirectories", "webTools", "extraTools", "delegateTo"}}, 0, ""
	case "_deerflow/team/resolve":
		var items []acp.Resolution
		for _, in := range p.Selections {
			items = append(items, fakeResolution(p.Cwd, in))
		}
		return map[string]any{"items": items}, 0, ""
	case "_deerflow/team/discard":
		d.mu.Lock()
		defer d.mu.Unlock()
		s := d.sessions[p.SessionID]
		if s == nil || s.owner != c || p.Scope == "" || s.marker != p.Marker {
			return nil, -32602, "wrong owner"
		}
		for _, run := range d.runs {
			if run.Session == s.id {
				return nil, -32602, "session was used"
			}
		}
		delete(d.sessions, s.id)
		return map[string]any{"sessionId": s.id, "discarded": true}, 0, ""
	case "_deerflow/team/bind", "_deerflow/team/binding":
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, s := range d.sessions {
			if s.marker.Scope != p.Scope || s.marker.Request != p.Request || p.SessionID != "" && p.SessionID != s.id {
				continue
			}
			if method == "_deerflow/team/binding" {
				if p.Proof != s.marker.Proof {
					return nil, -32602, "wrong owner"
				}
				return s.binding, 0, ""
			}
			res := fakeResolution(s.cwd, p.Selection)
			if s.owner != c || res.PlanDigest != p.ExpectedPlanDigest {
				return nil, -32602, "binding mismatch"
			}
			res.Effective.Purpose = p.StepPurpose
			res.Effective.Artifact = p.ArtifactRevision
			s.approval = res.Effective.ApprovalMode
			s.binding = acp.Binding{Resolution: res, SessionID: s.id, Scope: p.Scope, ID: "binding-" + s.id, Digest: team.Identity(s.id, res.PlanDigest), Resource: "resource-" + s.id, Version: 2, Valid: true}
			return s.binding, 0, ""
		}
		return nil, -32002, "session missing"
	case "session/new":
		d.mu.Lock()
		s := &session{id: d.id("s"), cwd: p.Cwd, mcp: p.MCP, owner: c, approval: "ask"}
		s.marker = p.Meta[acp.ExtensionsMetaKey].Marker
		s.binding = acp.Binding{SessionID: s.id, Scope: s.marker.Scope, Version: 1}
		out := s.options()
		if s.marker.Scope != "" {
			if d.NoTeamMode {
				d.mu.Unlock()
				return map[string]any{"sessionId": "unmanaged"}, 0, ""
			}
			for _, existing := range d.sessions {
				if existing.marker.Scope == s.marker.Scope {
					if existing.marker != s.marker {
						d.mu.Unlock()
						return nil, -32602, "owner mismatch"
					}
					s = existing
					s.owner = c
					break
				}
			}

			out["_meta"] = map[string]any{acp.ExtensionsMetaKey: map[string]any{"teamSession": map[string]any{"scopeId": s.marker.Scope, "executionKind": s.marker.Kind, "bindRequestId": s.marker.Request, "configVersion": 1, "managed": true}}}
		}
		d.sessions[s.id] = s
		d.mu.Unlock()
		out["sessionId"] = s.id
		return out, 0, ""
	case "session/set_config_option":
		var o struct {
			ConfigID string `json:"configId"`
			Value    string `json:"value"`
		}
		_ = json.Unmarshal(raw, &o)
		d.mu.Lock()
		defer d.mu.Unlock()
		s := d.sessions[p.SessionID]
		if s == nil || s.owner != c {
			return nil, -32002, "Session not found"
		}
		if o.ConfigID != "approval" || d.NoTeamMode && o.Value == "team_controlled" {
			return nil, -32602, "unsupported config option"
		}
		s.approval = o.Value
		return s.options(), 0, ""
	case "session/resume":
		d.mu.Lock()
		defer d.mu.Unlock()
		s := d.sessions[p.SessionID]
		if s == nil {
			return nil, -32002, "Session not found"
		}
		if s.owner != nil && s.owner != c {
			return nil, -32603, "session is attached elsewhere"
		}
		if s.marker != p.Meta[acp.ExtensionsMetaKey].Marker {
			return nil, -32602, "owner mismatch"
		}
		s.owner, s.mcp = c, p.MCP
		return s.options(), 0, ""
	case "session/close":
		d.mu.Lock()
		defer d.mu.Unlock()
		if s := d.sessions[p.SessionID]; s != nil && s.owner == c {
			s.owner = nil
			d.closes++
		}
		return map[string]any{}, 0, ""
	case "session/prompt":
		return c.prompt(p.SessionID, p.Prompt, p.Key)
	case "_deerflow/prompts/lookup":
		if d.NoExtensions {
			break
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if s := d.sessions[p.SessionID]; s == nil || s.owner != c {
			return nil, -32002, "Session not attached"
		}
		if id := d.keys[p.SessionID+"/"+p.Key]; id != "" {
			return map[string]string{"messageId": id + "/user"}, 0, ""
		}
		return map[string]string{}, 0, ""
	case "_deerflow/executions/get":
		if d.NoExtensions {
			break
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		r := d.runs[p.RunID]
		if r == nil {
			return nil, -32602, "execution not found"
		}
		return map[string]any{"runId": r.ID, "status": r.Status, "version": r.Version, "resumable": r.Status == "waiting_input"}, 0, ""
	case "_deerflow/executions/resume":
		if d.NoExtensions {
			break
		}
		if d.RefuseResume != "" {
			return nil, -32000, d.RefuseResume
		}
		return c.resume(p.SessionID, p.RunID, p.ExpectedVersion)
	case "_deerflow/executions/cancel":
		if d.NoExtensions {
			break
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		r := d.runs[p.RunID]
		if r == nil || r.Version != p.ExpectedVersion {
			return nil, -32013, "execution conflict"
		}
		if r.Status == "waiting_input" {
			r.Status = "cancelled"
			r.Version++
			if s := d.sessions[r.Session]; s != nil && s.running == r {
				s.running = nil
			}
		}
		return map[string]any{"runId": r.ID, "status": r.Status, "version": r.Version}, 0, ""
	case "_deerflow/history/list":
		if d.NoExtensions {
			break
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		var events []map[string]any
		for _, r := range d.runs {
			if r.Session == p.SessionID {
				events = append(events, r.Events...)
			}
		}
		return map[string]any{"events": events}, 0, ""
	}
	return nil, -32601, "method not found"
}

func (c *Conn) prompt(sessionID string, blocks []map[string]any, key string) (any, int, string) {
	d := c.d
	d.mu.Lock()
	s := d.sessions[sessionID]
	if s == nil || s.owner != c {
		d.mu.Unlock()
		return nil, -32002, "Session not found"
	}
	if runID, ok := d.keys[sessionID+"/"+key]; ok && key != "" {
		d.mu.Unlock()
		return map[string]any{"messageId": runID + "/user"}, 0, ""
	}
	if s.running != nil {
		d.mu.Unlock()
		return nil, -32603, "session busy"
	}
	var text strings.Builder
	for _, b := range blocks {
		if t, _ := b["text"].(string); t != "" {
			text.WriteString(t)
		}
	}
	r := &Run{ID: d.id("run"), Session: sessionID, Prompt: text.String(), Status: "running", Version: 1, d: d, conn: c, cancel: make(chan struct{}), finished: make(chan struct{})}
	d.runs[r.ID] = r
	if key != "" {
		d.keys[sessionID+"/"+key] = r.ID
	}
	s.running = r
	d.submissions++
	script := d.Behave(r.Prompt)
	d.mu.Unlock()
	go func() {
		c.update(sessionID, map[string]any{"sessionUpdate": "user_message", "messageId": r.ID + "/user"})
		c.update(sessionID, map[string]any{"sessionUpdate": "state_update", "state": "running"})
		r.finish(script(r))
	}()
	return map[string]any{"messageId": r.ID + "/user"}, 0, ""
}

func (c *Conn) resume(sessionID, runID string, version int64) (any, int, string) {
	d := c.d
	d.mu.Lock()
	r := d.runs[runID]
	s := d.sessions[sessionID]
	if r == nil || s == nil || s.owner != c {
		d.mu.Unlock()
		return nil, -32602, "execution not found"
	}
	if r.Status != "waiting_input" || r.Version != version {
		d.mu.Unlock()
		return nil, -32013, "execution conflict"
	}
	r.Status, r.conn, r.cancel, r.finished, r.resumed = "running", c, make(chan struct{}), make(chan struct{}), true
	r.Version++
	s.running = r
	script := d.Resume
	d.mu.Unlock()
	if script == nil {
		script = func(r *Run) string { r.Say("resumed"); return "end_turn" }
	}
	reason := script(r)
	r.finish(reason)
	if reason == "wait_meta" || reason == "wait_without_meta" {
		return r.waitResult(reason), 0, ""
	}
	if r.Interrupted() {
		return nil, -32603, "connection closed"
	}
	return map[string]any{"stopReason": reason}, 0, ""
}

func (r *Run) waitResult(reason string) map[string]any {
	out := map[string]any{"stopReason": "end_turn"}
	if reason == "wait_meta" {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		out["_meta"] = map[string]any{acp.ExtensionsMetaKey: map[string]any{"execution": acp.Execution{RunID: r.ID, SessionID: r.Session, Status: "waiting_input", Version: r.Version, Resumable: true}}}
	}
	return out
}

func (r *Run) finish(reason string) {
	d := r.d
	d.mu.Lock()
	if r.Status != "running" {
		d.mu.Unlock()
		return
	}
	switch reason {
	case "wait_meta", "wait_without_meta":
		r.Status = "waiting_input"
	case "end_turn":
		r.Status = "completed"
	case "cancelled":
		r.Status = "cancelled"
	case "interrupted":
		// interrupt already recorded the wait.
		d.mu.Unlock()
		return
	default:
		r.Status = "failed"
	}
	r.Version++
	if s := d.sessions[r.Session]; s != nil && s.running == r {
		s.running = nil
	}
	conn, resumed := r.conn, r.resumed
	d.mu.Unlock()
	close(r.finished)
	// Like the Bridge, only a session/prompt turn reports idle; a resumed
	// execution answers its extension request instead.
	if !resumed {
		idle := map[string]any{"sessionUpdate": "state_update", "state": "idle", "stopReason": reason}
		if reason == "wait_meta" || reason == "wait_without_meta" {
			for key, v := range r.waitResult(reason) {
				idle[key] = v
			}
		}
		conn.update(r.Session, idle)
	}
}

func (r *Run) interrupt() {
	d := r.d
	d.mu.Lock()
	if r.Status == "running" {
		r.Status = "waiting_input"
		r.Version++
		if s := d.sessions[r.Session]; s != nil && s.running == r {
			s.running = nil
		}
	}
	d.mu.Unlock()
	select {
	case <-r.cancel:
	default:
		close(r.cancel)
	}
}

// Say streams one assistant message and records it in history.
func (r *Run) Say(text string) {
	r.d.mu.Lock()
	r.msgs++
	id := fmt.Sprintf("%s/assistant/%d", r.ID, r.msgs)
	if len(r.Events) > 0 {
		r.Events = append(r.Events, map[string]any{"runId": r.ID, "kind": "tool_end"})
	}
	r.Events = append(r.Events, map[string]any{"runId": r.ID, "kind": "text_delta", "text": text})
	conn := r.conn
	r.d.mu.Unlock()
	half := len(text) / 2
	conn.update(r.Session, map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": id, "content": map[string]any{"type": "text", "text": text[:half]}})
	conn.update(r.Session, map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": id, "content": map[string]any{"type": "text", "text": text[half:]}})
}

// ToolCall reports that the run started a tool, live and in history.
func (r *Run) ToolCall(name string) {
	id := r.ID + "/" + name
	r.d.mu.Lock()
	r.Events = append(r.Events, map[string]any{"runId": r.ID, "kind": "tool_start", "toolCallId": id, "toolName": name, "name": name, "status": "pending"})
	conn := r.conn
	r.d.mu.Unlock()
	conn.update(r.Session, map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "title": name, "status": "pending"})
}

// ToolCallLifecycle emits one stage of a tool invocation both to durable
// history and as a live ACP v2 session/update notification.
func (r *Run) ToolCallLifecycle(id, name, status string, args map[string]any, errText, receiptState string) {
	if id == "" {
		id = r.ID + "/" + name
	}
	histKind := "tool_update"
	switch status {
	case "pending":
		histKind = "tool_start"
	case "in_progress":
		histKind = "tool_execute"
	case "completed", "failed":
		histKind = "tool_end"
	}
	hist := map[string]any{
		"runId":      r.ID,
		"kind":       histKind,
		"toolCallId": id,
		"toolName":   name,
		"status":     status,
	}
	if len(args) > 0 {
		hist["arguments"] = args
	}
	if errText != "" {
		hist["content"] = []map[string]string{{"type": "text", "text": errText}}
	}
	if receiptState != "" || errText != "" {
		receipt := map[string]any{}
		if receiptState != "" {
			receipt["state"] = receiptState
		}
		if errText != "" {
			receipt["error"] = errText
		}
		hist["receipt"] = receipt
	}
	r.d.mu.Lock()
	r.Events = append(r.Events, hist)
	conn := r.conn
	r.d.mu.Unlock()

	update := map[string]any{
		"toolCallId": id,
		"status":     status,
	}
	if status == "pending" {
		update["sessionUpdate"] = "tool_call"
		update["title"] = name
		if len(args) > 0 {
			update["rawInput"] = args
		}
	} else {
		update["sessionUpdate"] = "tool_call_update"
	}
	if errText != "" {
		update["content"] = []map[string]any{{"type": "content", "content": map[string]string{"type": "text", "text": errText}}}
	}
	if receiptState != "" {
		update["_meta"] = map[string]any{
			"io.github.omengye.deerflow/extensions": map[string]any{
				"receipt": map[string]any{"state": receiptState},
			},
		}
	}
	conn.update(r.Session, update)
}

// Permission asks the client to approve a tool and returns the selected
// option ID, or "cancelled". A path describes a file tool's target, like the
// daemon's tool call subject.
func (r *Run) Permission(title string, path ...string) string {
	params := map[string]any{
		"sessionId": r.Session, "title": title,
		"options": []map[string]string{{"optionId": "allow", "name": "Allow once", "kind": "allow_once"}, {"optionId": "always", "name": "Always allow", "kind": "allow_always"}, {"optionId": "deny", "name": "Deny", "kind": "reject_once"}},
	}
	params["_meta"] = r.approvalMeta(title, "", "", path)
	if len(path) > 0 {
		params["subject"] = map[string]any{"type": "tool_call", "toolCall": map[string]any{"title": title, "rawInput": map[string]string{"path": path[0]}}}
	}
	raw, ok := r.conn.request("session/request_permission", params)
	if !ok {
		return "cancelled"
	}
	var out struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.Outcome.Outcome == "selected" {
		return out.Outcome.OptionID
	}
	return "cancelled"
}

// MCPPermission asks to run an MCP tool whose origin the daemon reports.
func (r *Run) MCPPermission(title, server, tool string) string {
	params := map[string]any{
		"sessionId": r.Session, "title": title,
		"options": []map[string]string{{"optionId": "allow", "name": "Allow once", "kind": "allow_once"}, {"optionId": "deny", "name": "Deny", "kind": "reject_once"}},
		"_meta":   r.approvalMeta(title, server, tool, nil),
	}
	raw, ok := r.conn.request("session/request_permission", params)
	if !ok {
		return "cancelled"
	}
	var out struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.Outcome.Outcome == "selected" {
		return out.Outcome.OptionID
	}
	return "cancelled"
}

// Cancelled is closed when the run is cancelled or its connection closes.
func (r *Run) Cancelled() <-chan struct{} { return r.cancel }

// Interrupted reports whether the run lost its connection.
func (r *Run) Interrupted() bool {
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	return r.Status == "waiting_input"
}

// Tool calls a team tool through the MCP server configured for the session,
// using the same arguments the member daemon would start it with.
func (r *Run) Tool(name string, args map[string]any) (string, bool, error) {
	r.d.mu.Lock()
	s := r.d.sessions[r.Session]
	var srv mcpServer
	if s != nil && len(s.mcp) > 0 {
		srv = s.mcp[0]
	}
	r.d.mu.Unlock()
	var cs *mcp.ClientSession
	ctx := context.Background()
	switch srv.Type {
	case "http":
		httpClient := &http.Client{Transport: headerTransport{base: http.DefaultTransport, headers: srv.Headers}}
		var err error
		cs, err = mcp.NewClient(&mcp.Implementation{Name: "fake-daemon"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:   srv.URL,
			HTTPClient: httpClient,
		}, nil)
		if err != nil {
			return "", false, err
		}
		defer cs.Close()
	case "stdio":
		flags := map[string]string{}
		for i := 1; i+1 < len(srv.Args); i += 2 {
			flags[srv.Args[i]] = srv.Args[i+1]
		}
		if len(srv.Args) == 0 || srv.Args[0] != "mcp" || flags["--db"] == "" {
			return "", false, fmt.Errorf("session has no agent-team MCP server: %+v", srv)
		}
		st, err := store.Open(flags["--db"])
		if err != nil {
			return "", false, err
		}
		defer st.Close()
		server := (&tools.Server{Store: st, TeamID: flags["--team"], MemberID: flags["--member"], ScopeID: flags["--scope"]}).New()
		st1, ct := mcp.NewInMemoryTransports()
		ss, err := server.Connect(ctx, st1, nil)
		if err != nil {
			return "", false, err
		}
		defer ss.Close()
		cs, err = mcp.NewClient(&mcp.Implementation{Name: "fake-daemon"}, nil).Connect(ctx, ct, nil)
		if err != nil {
			return "", false, err
		}
		defer cs.Close()
	default:
		return "", false, fmt.Errorf("session has unsupported agent-team MCP server: %+v", srv)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", false, err
	}
	var text strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			text.WriteString(t.Text)
		}
	}
	return text.String(), res.IsError, nil
}

type headerTransport struct {
	base    http.RoundTripper
	headers []mcpHeader
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header = r.Header.Clone()
	for _, hdr := range h.headers {
		clone.Header.Set(hdr.Name, hdr.Value)
	}
	return h.base.RoundTrip(clone)
}
func fakeResolution(cwd string, in acp.Selection) acp.Resolution {
	mode := "team_controlled"
	if in.Writes() || len(in.WebTools)+len(in.DelegateTo) > 0 {
		mode = "team_tools"
	}
	model := in.Model
	if model == "" {
		model = "fake"
	}
	raw, _ := json.Marshal(in)
	return acp.Resolution{Effective: acp.Effective{NodeID: "fake-node", WorkspaceKey: team.Identity(cwd), Role: in.Role, RoleRevision: "role", Model: model, RouteRevision: "route", ReasoningEffort: in.ReasoningEffort, ApprovalMode: mode, ExecutionKind: in.ExecutionKind}, PlanDigest: team.Identity(string(raw), cwd)}
}

func (r *Run) approvalMeta(op, server, tool string, path []string) map[string]any {
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	b := r.d.sessions[r.Session].binding
	id := r.d.id("approval")
	m := map[string]any{"risk": "low", "bindingId": b.ID, "resourceIdentity": b.Resource, "approvalId": id, "executionRunId": r.ID, "configVersion": b.Version, "toolCallId": "call" + id, "operation": op, "argumentsDigest": "args" + id, "trustedBuiltin": server == "", "mcpServer": server, "mcpTool": tool}
	if len(path) > 0 {
		m["normalizedTarget"] = path[0]
		m["expectedFileVersion"] = "v1"
	}
	return map[string]any{acp.ExtensionsMetaKey: m}
}
