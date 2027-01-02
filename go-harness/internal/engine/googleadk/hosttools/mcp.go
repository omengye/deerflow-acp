package hosttools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolutils"
)

type originProvider interface{ MCPOrigin() (string, string) }

// directory exposes the authorized host catalog without creating a second MCP
// client. Discovery uses the host's transport, command and credential policies.
type directory struct {
	set             *Set
	mu              sync.Mutex
	entries         map[string]*entry
	searchServerSig string
	changed         bool
}

func (*directory) Name() string { return "deerflow_mcp" }

type mcpFunction interface {
	tool.Tool
	toolutils.Tool
	Run(agent.Context, any) (map[string]any, error)
}

// ADK enumerates the toolset once, then processes confirmations before
// building the model request. Preserve the native declaration and dispatch
// for this reply only. A new model call still needs a new discovery.
type confirmationOnly struct{ mcpFunction }

func (confirmationOnly) ProcessRequest(agent.Context, *model.LLMRequest) error { return nil }

// Remember visibility, never grants. A later approval rebuilds this toolset
// from a fresh lease. Only an identical authorized card in the same invocation
// may reappear without another search. Do not put connection IDs in history.
func selection(ctx agent.ReadonlyContext, card mcp.CatalogTool) (string, string) {
	data, _ := json.Marshal([]any{ctx.AppName(), ctx.UserID(), ctx.SessionID(), ctx.InvocationID(), ctx.Branch(), ctx.AgentName(), card.ToolPin, card.Original})
	return fmt.Sprintf("deerflow_mcp_selected_%x", sha256.Sum256([]byte(card.Name))), fmt.Sprintf("%x", sha256.Sum256(data))
}

func (d *directory) catalog() ([]mcp.CatalogServer, error) {
	lease := d.set.cfg.MCP
	if err := lease.Check(); err != nil {
		return nil, harness.ErrResourcesWaiting
	}
	var out []mcp.CatalogServer
	seen := map[string]bool{}
	for _, server := range lease.Catalog() {
		var allowed []mcp.CatalogTool
		for _, card := range server.Tools {
			if !d.set.allows(card.Name, false, card.Server, card.Original) {
				continue
			}
			if seen[card.Name] || d.set.local[card.Name] != nil || card.Name == "tool_search" || card.Name == "mcp_discover" || card.Server != server.Name || card.Original == "" {
				return nil, harness.ErrResourcesIncompatible
			}
			seen[card.Name] = true
			allowed = append(allowed, card)
		}
		if len(allowed) == 0 {
			c := d.set.cfg
			if c.Policy.Allowlist != nil || c.Request.RoleTools != nil || c.Request.Session.TeamControlled() || c.Request.Session.Role != "" || !server.CanDiscover {
				continue
			}
		}
		server.Tools = allowed
		out = append(out, server)
	}
	return out, nil
}

func (d *directory) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	servers, err := d.catalog()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var items []tool.Tool
	var names []string
	count, cold := 0, false
	for _, server := range servers {
		names = append(names, server.Name)
		count += len(server.Tools)
		cold = cold || !server.Ready
	}
	search := d.set.cfg.MCPExposure != "full" && (count > 10 || cold) && d.set.allows("tool_search", true, "", "")
	for _, server := range servers {
		for _, card := range server.Tools {
			if !card.HasDefinition() {
				continue
			}
			if search {
				if ctx == nil {
					continue
				}
				key, want := selection(ctx, card)
				got, err := ctx.ReadonlyState().Get(key)
				if err != nil && !errors.Is(err, session.ErrStateKeyNotExist) {
					return nil, err
				}
				if got != want {
					// The old selection must not follow a new lease. Offer
					// only the exact adapter already pinned and validated by
					// the guard for an outstanding confirmation in this run.
					e := d.entries[card.Name]
					if e == nil || !d.set.guard.Confirming(ctx, card.Name, e.currentSource()) {
						continue
					}
					fn, ok := e.item.(mcpFunction)
					if !ok || !e.matches(card) {
						return nil, harness.ErrResourcesIncompatible
					}
					items = append(items, confirmationOnly{fn})
					continue
				}
			}
			e, err := d.register(card)
			if err != nil {
				return nil, err
			}
			items = append(items, e.item)
		}
	}
	serverSig := strings.Join(names, ", ")
	for _, name := range []string{"tool_search", "mcp_discover"} {
		if !d.set.allows(name, true, "", "") || !cold && (name == "mcp_discover" || !search) {
			continue
		}
		if cached := d.entries[name]; cached != nil && d.searchServerSig == serverSig {
			items = append(items, cached.item)
			continue
		}
		e := &entry{trusted: true}
		params := &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{"query": {Type: "string", Description: "Tool name or keywords."}}}
		desc := "Search the authorized MCP catalog. Matches are available on the next model step."
		if name == "mcp_discover" {
			params.Properties["server"] = &jsonschema.Schema{Type: "string", Description: "Exact server name."}
			params.Required = []string{"server"}
			desc = "Discover tools from one authorized MCP server."
		}
		info := &hosttool.Spec{Name: name, Description: desc + " Authorized servers: " + serverSig, InputSchema: params}
		if err := d.set.adapt(e, info); err != nil {
			return nil, err
		}
		d.entries[name] = e
		items = append(items, e.item)
	}
	d.searchServerSig = serverSig
	return items, nil
}

// ProcessRequest runs after ADK has executed approved tools, but before the
// guard snapshots declarations and budgets the model request. ADK enumerates
// Tools before confirmation, so an approved search can reveal more functions
// in the same step. Pack the live adapters into both the model and dispatch
// tables without trusting a model-provided name or duplicating a declaration.
func (d *directory) ProcessRequest(ctx agent.Context, req *model.LLMRequest) error {
	d.mu.Lock()
	changed := d.changed
	d.changed = false
	d.mu.Unlock()
	if !changed {
		return nil
	}
	items, err := d.Tools(ctx)
	if err != nil {
		return err
	}
	for _, item := range items {
		if _, temporary := item.(confirmationOnly); temporary {
			continue
		}
		name := item.Name()
		if name == "tool_search" || name == "mcp_discover" {
			continue
		}
		if prior, ok := req.Tools[name]; ok {
			if prior != item {
				return harness.ErrResourcesIncompatible
			}
			continue
		}
		fn, ok := item.(toolutils.Tool)
		if !ok {
			return harness.ErrResourcesIncompatible
		}
		if err := toolutils.PackTool(req, fn); err != nil {
			return err
		}
	}
	return nil
}

// register runs under d.mu. A different connection, program or schema cannot
// replace an already-offered adapter within the same attempt.
func (d *directory) register(card mcp.CatalogTool) (*entry, error) {
	if e := d.entries[card.Name]; e != nil {
		if !e.matches(card) {
			return nil, harness.ErrResourcesWaiting
		}
		return e, nil
	}
	info, err := card.Definition()
	if err != nil || info.Name != card.Name || card.Binding == "" || card.Digest == "" {
		return nil, harness.ErrResourcesIncompatible
	}
	e := &entry{card: card}
	if err = d.set.adapt(e, info); err != nil {
		return nil, err
	}
	def, err := guard.Definition(e.item)
	if err != nil {
		return nil, err
	}
	c := d.set.cfg
	generation, _ := json.Marshal([]string{card.Program, card.Digest})
	e.source = guard.Source{Server: card.Server, Original: card.Original, Binding: card.Binding, Connection: card.Connection, Generation: string(generation), Definition: def}
	// Only host-approved recipe or coordinator restoration is eligible for
	// cross-generation continuity. pin verifies that grant before dispatch.
	if c.MCPOrigin != "" && (c.MCPHostRestore || d.teamRestore(card)) {
		e.source.RestoreOrigin = c.MCPOrigin
	}
	d.entries[card.Name] = e
	return e, nil
}

func (d *directory) teamRestore(card mcp.CatalogTool) bool {
	b := d.set.cfg.Request.Session.Team
	return card.Server == "agent-team" && b != nil && b.ExecutionKind == "work" && b.BindingID != "" && b.ResourceIdentity != ""
}

func (d *directory) lookup(name string) (*entry, error) {
	// A confirmation can reach OnUserMessage before ADK enumerates tools.
	if name == "tool_search" || name == "mcp_discover" {
		if _, err := d.Tools(nil); err != nil {
			return nil, err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.entries[name]; e != nil {
		if e.card.Name != "" {
			if err := d.check(e); err != nil {
				return nil, err
			}
		}
		return e, nil
	}
	// OnUserMessage can precede the first toolset enumeration on resume.
	// Rebuild only a current authorized definition, never one from the reply.
	servers, err := d.catalog()
	if err != nil {
		return nil, err
	}
	for _, server := range servers {
		for _, card := range server.Tools {
			if card.Name == name && card.HasDefinition() {
				return d.register(card)
			}
		}
	}
	return nil, harness.ErrResourcesWaiting
}

func (e *entry) matches(card mcp.CatalogTool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.card.ToolPin
	if p.Connection == "" {
		p.Connection = e.pinnedConnection
		if p.Connection == "" {
			p.Connection = card.Connection
		}
	}
	return card.ToolPin == p && card.Original == e.card.Original
}

func (d *directory) check(e *entry) error {
	servers, err := d.catalog()
	if err != nil {
		return err
	}
	for _, server := range servers {
		for _, card := range server.Tools {
			if e.matches(card) {
				return nil
			}
		}
	}
	return harness.ErrResourcesWaiting
}

func (d *directory) pin(ctx context.Context, e *entry) error {
	e.mu.Lock()
	if e.base != nil {
		e.mu.Unlock()
		return d.check(e)
	}
	defer e.mu.Unlock()
	c := d.set.cfg
	pin := e.card.ToolPin
	var adapter hosttool.Tool
	var actual mcp.ToolPin
	var err error
	if c.MCPOrigin != "" && c.MCPOrigin != pin.Binding && (c.MCPHostRestore || d.teamRestore(e.card)) {
		pin.Binding, pin.Connection = c.MCPOrigin, c.MCPOrigin
		if d.teamRestore(e.card) {
			adapter, actual, err = c.MCP.RestoreTeamPin(ctx, c.MCPOrigin, pin)
			actual.Connection = e.card.Connection
		} else {
			adapter, actual, err = c.MCP.RestorePin(ctx, c.MCPOrigin, pin)
		}
	} else {
		adapter, actual, err = c.MCP.Pin(ctx, pin)
	}
	if err != nil || actual.Name != e.card.Name || actual.Digest != e.card.Digest || actual.Server != e.card.Server || actual.Program != e.card.Program || actual.Connection == "" || (e.card.Connection != "" && e.card.Connection != actual.Connection) {
		return harness.ErrResourcesWaiting
	}
	origin, ok := adapter.(originProvider)
	if !ok {
		return harness.ErrResourcesIncompatible
	}
	server, original := origin.MCPOrigin()
	if server != e.source.Server || original != e.source.Original {
		return harness.ErrResourcesIncompatible
	}
	e.base = adapter
	e.pinnedConnection = actual.Connection
	return nil
}

func (d *directory) search(ctx context.Context, p harness.PermissionRequest, native agent.Context) (map[string]any, error) {
	var in struct{ Server, Query string }
	if json.Unmarshal(p.Arguments, &in) != nil || len(in.Query) > 2048 {
		return nil, harness.ErrInvalidInput
	}
	servers, err := d.catalog()
	if err != nil {
		return nil, err
	}
	discover := p.ToolName == "mcp_discover"
	if discover {
		if !slices.ContainsFunc(servers, func(s mcp.CatalogServer) bool { return s.CanDiscover && s.Name == in.Server }) {
			return nil, harness.ErrPermissionDenied
		}
		if err := d.set.cfg.MCP.Discover(ctx, in.Server); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Discover only connects and lists tools. A setup failure for
			// this server is a negative catalog result, not an ambiguous
			// remote tool execution. Do not certify joined or policy errors.
			setup, ok := err.(*harness.MCPSetupError)
			if !ok || setup.Server != in.Server {
				return nil, err
			}
			current, err := d.catalog()
			if err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(current, func(s mcp.CatalogServer) bool { return s.CanDiscover && s.Name == in.Server }) {
				return nil, harness.ErrResourcesWaiting
			}
			return map[string]any{"matches": []string{}, "status": "MCP discovery unavailable"}, nil
		}
		servers, err = d.catalog()
		if err != nil {
			return nil, err
		}
	}
	query := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(in.Query, "select:")))
	words := strings.Fields(query)
	type scoredCard struct {
		card  mcp.CatalogTool
		score int
	}
	var scored []scoredCard
	var cold []string
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, server := range servers {
		if discover && server.Name != in.Server {
			continue
		}
		if !server.Ready {
			cold = append(cold, server.Name)
		}
		label := strings.ToLower(server.Name)
		if server.Description != "" {
			label += " — " + strings.ToLower(server.Description)
		}
		for _, card := range server.Tools {
			score := 0
			name, original, desc := strings.ToLower(card.Name), strings.ToLower(card.Original), strings.ToLower(card.Description)
			for _, word := range words {
				switch {
				case name == word || original == word:
					score += 100
				case strings.Contains(original, word) || strings.Contains(name, word):
					score += 8
				case strings.Contains(desc, word):
					score += 4
				case strings.Contains(label, word):
					score++
				}
			}
			if query == "" || score > 0 {
				scored = append(scored, scoredCard{card: card, score: score})
			}
		}
	}
	slices.SortFunc(scored, func(a, b scoredCard) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return strings.Compare(a.card.Name, b.card.Name)
	})
	limit := min(len(scored), 5)
	matches := make([]string, 0, limit)
	for _, item := range scored[:limit] {
		card := item.card
		matches = append(matches, card.Name)
		if !card.HasDefinition() {
			continue
		}
		if _, err := d.register(card); err != nil {
			return nil, err
		}
		key, value := selection(native, card)
		if err := native.State().Set(key, value); err != nil {
			return nil, err
		}
		d.changed = true
	}
	return map[string]any{"matches": matches, "discover": cold}, nil
}
