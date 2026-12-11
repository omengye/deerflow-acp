package tools

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
)

// ScopeToken derives a deterministic Bearer token bound to one team, member,
// and isolated task scope so coordinator restarts keep identical MCP configs.
func ScopeToken(secret []byte, teamID, memberID, scopeID string) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte("agent-team-mcp-v1\x00"))
	_, _ = mac.Write([]byte(teamID))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(memberID))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(scopeID))
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyScopeToken compares candidate against the expected scoped token in
// constant time.
func VerifyScopeToken(secret []byte, teamID, memberID, scopeID, candidate string) bool {
	if candidate == "" {
		return false
	}
	expected := ScopeToken(secret, teamID, memberID, scopeID)
	return hmac.Equal([]byte(expected), []byte(candidate))
}

// ScopeURL builds the scoped HTTP MCP endpoint URL for one task conversation.
func ScopeURL(baseURL, teamID, memberID, scopeID string) string {
	return strings.TrimRight(baseURL, "/") + "/" + teamID + "/" + memberID + "/" + scopeID
}

// HTTPHandler serves the team tools over stateless Streamable HTTP MCP.
// Routes are scoped as <basePath>/<teamID>/<memberID>/<scopeID> and require
// Authorization: Bearer <ScopeToken>. Execution state is checked inside the
// tool handlers themselves so session/new can inspect tools before Freeze.
func HTTPHandler(st *store.Store, secret []byte, basePath string) http.Handler {
	prefix := strings.TrimRight(strings.TrimSpace(basePath), "/")
	if prefix == "" {
		prefix = "/mcp"
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	prefix += "/"

	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		teamID, memberID, scopeID, ok := parseScopePath(r.URL.Path, prefix)
		if !ok {
			return nil
		}
		return (&Server{Store: st, TeamID: teamID, MemberID: memberID, ScopeID: scopeID}).New()
	}, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		JSONResponse:               true,
		DisableLocalhostProtection: true,
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		teamID, memberID, scopeID, ok := parseScopePath(r.URL.Path, prefix)
		if !ok {
			http.NotFound(w, r)
			return
		}
		token, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !hasBearer || !VerifyScopeToken(secret, teamID, memberID, scopeID, strings.TrimSpace(token)) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	})
}

func parseScopePath(path, prefix string) (teamID, memberID, scopeID string, ok bool) {
	rest, found := strings.CutPrefix(path, prefix)
	if !found {
		return "", "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		return "", "", "", false
	}
	for _, p := range parts {
		if !validScopeSegment(p) {
			return "", "", "", false
		}
	}
	return parts[0], parts[1], parts[2], true
}

func validScopeSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '\\' {
			return false
		}
	}
	return true
}
