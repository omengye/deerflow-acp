package team

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// DecodeRequest is the common trust boundary for machine-readable CLI input.
// Check duplicate keys before decoding: encoding/json otherwise keeps the last.
func DecodeRequest(r io.Reader, dst any) error {
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return err
	}
	if len(data) > limit || !utf8.Valid(data) || !json.Valid(data) {
		return Invalid("expected one UTF-8 JSON document up to 1 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	var check func(int) error
	check = func(depth int) error {
		if depth > 64 {
			return Invalid("JSON nesting limit exceeded")
		}
		x, e := d.Token()
		if e != nil {
			return e
		}
		if depth == 0 && x != json.Delim('{') {
			return Invalid("expected an object")
		}
		if x != json.Delim('{') && x != json.Delim('[') {
			return nil
		}
		seen := map[string]bool{}
		for d.More() {
			if x == json.Delim('{') {
				key, e := d.Token()
				if e != nil {
					return e
				}
				name := strings.ToLower(key.(string))
				if seen[name] {
					return Invalid("duplicate field %s", name)
				}
				seen[name] = true
			}
			if e = check(depth + 1); e != nil {
				return e
			}
		}
		_, e = d.Token()
		return e
	}
	if err = check(0); err != nil {
		return err
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err = d.Decode(dst); err != nil {
		return Invalid("%s", err)
	}
	return nil
}

// WorkspaceIdentity is returned by an authenticated node. LocalRoot is only
// populated by a local coordinator, never from an untrusted remote path.
type WorkspaceIdentity struct {
	NodeID         string `json:"nodeId"`
	Key            string `json:"workspaceKey"`
	Domain         string `json:"storageDomain"`
	LocalRoot      string `json:"localRoot,omitempty"`
	ExplicitDomain bool   `json:"explicitDomain,omitempty"`
}

func (w WorkspaceIdentity) Conflicts(b WorkspaceIdentity) bool {
	if w.Key == "" || b.Key == "" || w.Key == b.Key {
		return true
	}
	if w.LocalRoot != "" && b.LocalRoot != "" {
		aRoot, bRoot := strings.TrimRight(w.LocalRoot, "/")+"/", strings.TrimRight(b.LocalRoot, "/")+"/"
		if strings.HasPrefix(aRoot, bRoot) || strings.HasPrefix(bRoot, aRoot) {
			return true
		}
		if !w.ExplicitDomain && !b.ExplicitDomain {
			return false
		}
	}
	return !w.ExplicitDomain || !b.ExplicitDomain || w.Domain == "" || b.Domain == "" || w.Domain == b.Domain
}

// Ceiling includes the lowest cap already observed in this run. Empty
// overrides inherit. Unknown policy values cannot grant capabilities.
func Ceiling(node string, limits ...string) string {
	if node == "" {
		node = "ask"
	}
	cap := "full_access"
	for _, v := range append(limits, node) {
		switch v {
		case "full_access", "":
		case "auto":
			if cap == "full_access" {
				cap = "auto"
			}
		case "ask":
			cap = "ask"
		default:
			return "deny"
		}
	}
	return cap
}

// ThreadApproval is an approval preference, never a grant of additional tools.
func ThreadApproval(value string) (string, error) {
	switch value {
	case "":
		return "auto", nil
	case "ask", "auto", "full_access":
		return value, nil
	default:
		return "", Invalid("invalid conversation approval mode")
	}
}

type Grant struct {
	MemberID         string           `json:"memberId"`
	ReadWorkspace    *bool            `json:"readWorkspace,omitempty"`
	WriteFiles       []string         `json:"writeFiles,omitempty"`
	WriteDirectories []string         `json:"writeDirectories,omitempty"`
	WebTools         []string         `json:"webTools,omitempty"`
	MCPServers       []string         `json:"mcpServers,omitempty"`
	ExtraTools       []string         `json:"extraTools,omitempty"`
	DelegateTo       []string         `json:"delegateTo,omitempty"`
	Delegable        map[string]Grant `json:"delegable,omitempty"`
}

func (g Grant) Reads() bool      { return g.ReadWorkspace == nil || *g.ReadWorkspace }
func (g Grant) EditsFiles() bool { return len(g.WriteFiles)+len(g.WriteDirectories) > 0 }

// Writes is conservative for lease acquisition. An extension is never file delivery evidence.
func (g Grant) Writes() bool {
	return len(g.WriteFiles)+len(g.WriteDirectories)+len(g.ExtraTools)+len(g.MCPServers) > 0
}

func (g Grant) ContainsPath(target string) bool {
	if !ValidArtifactPath(target) {
		return false
	}
	if slices.Contains(g.WriteFiles, target) {
		return true
	}
	return g.containsDirectory(target)
}
func (g Grant) containsDirectory(name string) bool {
	for _, dir := range g.WriteDirectories {
		if dir == "." || dir == name || strings.HasPrefix(name, dir+"/") {
			return true
		}
	}
	return false
}
func (g Grant) SubsetOf(base Grant) bool {
	if g.MemberID != base.MemberID || g.Reads() && !base.Reads() {
		return false
	}
	for _, f := range g.WriteFiles {
		if !base.ContainsPath(f) {
			return false
		}
	}
	for _, d := range g.WriteDirectories {
		if !base.containsDirectory(d) {
			return false
		}
	}
	for _, pair := range [][2][]string{{g.WebTools, base.WebTools}, {g.ExtraTools, base.ExtraTools}, {g.MCPServers, base.MCPServers}, {g.DelegateTo, base.DelegateTo}} {
		for _, s := range pair[0] {
			if !slices.Contains(pair[1], s) {
				return false
			}
		}
	}
	for id, child := range g.Delegable {
		b, ok := base.Delegable[id]
		if !ok || !child.SubsetOf(b) {
			return false
		}
	}
	return true
}

func (g Grant) Validate(reviewer, central bool) error {
	if g.MemberID == "" || reviewer && g.Writes() || (reviewer || central) && (len(g.DelegateTo)+len(g.Delegable) > 0) {
		return Invalid("member grant exceeds seat or scheduling policy")
	}
	for _, list := range [][]string{g.WriteFiles, g.WriteDirectories, g.WebTools, g.ExtraTools, g.MCPServers, g.DelegateTo} {
		seen := map[string]bool{}
		for _, s := range list {
			if s == "" || strings.TrimSpace(s) != s || seen[s] || strings.ContainsAny(s, "\x00\r\n") {
				return Invalid("invalid or duplicate grant")
			}
			seen[s] = true
		}
	}
	for _, f := range g.WriteFiles {
		if !ValidArtifactPath(f) {
			return Invalid("invalid write file")
		}
	}
	for _, d := range g.WriteDirectories {
		if d != "." && !ValidArtifactPath(d) {
			return Invalid("invalid write directory")
		}
	}
	for _, name := range g.WebTools {
		if name != "web_search" && name != "web_fetch" {
			return Invalid("unknown web tool")
		}
	}
	for _, server := range g.MCPServers {
		if !central || server == "agent-team" || strings.ContainsAny(server, "/\\") {
			return Invalid("invalid inherited MCP server")
		}
	}
	for _, name := range g.ExtraTools {
		switch name {
		case "write_file", "edit_file", "str_replace", "move_path", "delete_path", "read_file", "ls", "glob", "grep", "list_directory", "search_files", "web_search", "web_fetch", "send_member", "submit_verdict", "read_team_context", "read_team_result", "task", "background_agent":
			return Invalid("reserved tool %s", name)
		}
	}
	for id, child := range g.Delegable {
		if id == g.MemberID || id != child.MemberID || !slices.Contains(g.DelegateTo, id) || len(child.Delegable) > 0 || child.Validate(false, false) != nil {
			return Invalid("invalid delegation grant")
		}
	}
	return nil
}

type Verdict struct {
	Verdict  string   `json:"verdict"`
	Revision string   `json:"artifact_revision"`
	Summary  string   `json:"summary"`
	Evidence []string `json:"evidence"`
}

func (v Verdict) Validate(purpose, revision string, visible []string) error {
	if (purpose != "review" && purpose != "fact_check") || revision == "" || revision != v.Revision {
		return Invalid("invalid review scope or artifact revision")
	}
	switch v.Verdict {
	case "pass", "changes_requested", "insufficient_evidence":
	default:
		return Invalid("unknown verdict")
	}
	if _, err := Text("summary", v.Summary, TaskChars); err != nil {
		return err
	}
	if len(v.Evidence) == 0 {
		return Invalid("missing evidence")
	}
	for _, ref := range v.Evidence {
		if ref == "" || !slices.Contains(visible, ref) {
			return Invalid("inaccessible evidence")
		}
	}
	return nil
}
