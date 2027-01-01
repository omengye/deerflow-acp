package hosttools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	legacy "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
)

type originProvider interface{ MCPOrigin() (string, string) }

// directory exposes the authorized host catalog without creating a second MCP
// client. Discovery uses the host's transport, command and credential policies.
type directory struct {
	set      *Set
	mu       sync.Mutex
	selected map[string]bool
	entries  map[string]*entry
}

func (*directory) Name() string { return "deerflow_mcp" }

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
			if !card.HasDefinition() || (search && !d.selected[card.Name]) {
				continue
			}
			e, err := d.register(card)
			if err != nil {
				return nil, err
			}
			items = append(items, e.item)
		}
	}
	for _, name := range []string{"tool_search", "mcp_discover"} {
		if !d.set.allows(name, true, "", "") || !cold && (name == "mcp_discover" || !search) {
			continue
		}
		e := &entry{trusted: true}
		params := map[string]*schema.ParameterInfo{"query": {Type: schema.String, Desc: "Tool name or keywords."}}
		desc := "Search the authorized MCP catalog. Matches are available on the next model step."
		if name == "mcp_discover" {
			params["server"] = &schema.ParameterInfo{Type: schema.String, Required: true, Desc: "Exact server name."}
			desc = "Discover tools from one authorized MCP server."
		}
		info := &schema.ToolInfo{Name: name, Desc: desc + " Authorized servers: " + strings.Join(names, ", "), ParamsOneOf: schema.NewParamsOneOfByParams(params)}
		if err := d.set.adapt(e, info); err != nil {
			return nil, err
		}
		d.entries[name] = e
		items = append(items, e.item)
	}
	return items, nil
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
				d.selected[name] = true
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
	var adapter legacy.BaseTool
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

func (d *directory) search(ctx context.Context, p harness.PermissionRequest) (map[string]any, error) {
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
			return nil, err
		}
		servers, err = d.catalog()
		if err != nil {
			return nil, err
		}
	}
	query := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(in.Query, "select:")))
	var matches, cold []string
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, server := range servers {
		if discover && server.Name != in.Server {
			continue
		}
		if !server.Ready {
			cold = append(cold, server.Name)
		}
		for _, card := range server.Tools {
			text := strings.ToLower(fmt.Sprint(card.Name, " ", card.Original, " ", card.Description))
			if len(matches) < 5 && (query == "" || slices.ContainsFunc(strings.Fields(query), func(word string) bool { return strings.Contains(text, word) })) {
				matches = append(matches, card.Name)
				d.selected[card.Name] = true
			}
		}
	}
	return map[string]any{"matches": matches, "discover": cold}, nil
}
