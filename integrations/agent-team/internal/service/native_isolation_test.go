package service_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// Exercise the wire name even if it was removed from the advertised catalog.
func fixtureToolAlias(server, name string) string {
	sum := sha256.Sum256([]byte(server + "\x00" + name))
	return fmt.Sprintf("mcp_%s_%s_%x", strings.ReplaceAll(server, "-", "_"), name, sum[:8])
}

func isolationReply(t *testing.T, user, system, last string, n int, names []string) (string, string, string) {
	var payload struct{ Request string }
	if err := json.Unmarshal([]byte(user[strings.LastIndex(user, "\n{\n")+1:]), &payload); err != nil {
		t.Error(err)
		return "invalid", "", ""
	}
	op := strings.TrimPrefix(payload.Request, "isolate-")
	foreign := fixtureToolAlias("external", "read_team_context")
	real := fixtureToolAlias("agent-team", "read_team_context")
	if op == "external-granted" {
		if n == 0 {
			if !slices.Contains(names, foreign) || !slices.Contains(names, real) {
				t.Errorf("missing granted names: %v", names)
			}
			return "", foreign, "{}"
		}
		if !strings.Contains(last, "external-private") {
			t.Errorf("missing explicit external effect %.100s", last)
		}
		return "granted", "", ""
	}
	if op == "search" {
		switch n {
		case 0:
			if !slices.Contains(names, "tool_search") || slices.Contains(names, foreign) || slices.Contains(names, real) {
				t.Errorf("discovery was not active: %v", names)
			}
			return "", "tool_search", `{"query":"read_team_context"}`
		case 1:
			if strings.Contains(last, foreign) || !strings.Contains(last, real) || slices.Contains(names, foreign) || !slices.Contains(names, real) {
				t.Errorf("wrong discovery scope: %.250s %v", last, names)
			}
			return "", real, "{}"
		default:
			if strings.Contains(last, "external-private") || !strings.Contains(last, "Writer") || strings.Contains(last, "Reader") {
				t.Errorf("no authentic context: %.120s", last)
			}
			return "searched", "", ""
		}
	}
	if n != 0 {
		return "done", "", ""
	}
	if slices.Contains(names, foreign) || strings.Contains(system, "external-private") {
		t.Error("ungranted third-party MCP appeared")
	}
	for _, name := range []string{"read_team_context", "read_team_result"} {
		want := op != "deny-"+name
		if slices.Contains(names, fixtureToolAlias("agent-team", name)) != want {
			t.Errorf("unexpected %s visibility for %s: %v", name, op, names)
		}
	}
	for _, name := range []string{"task", "write_todos", "skill_run", "generate_image", "background_agent", "bash", "execute", "tool_search", "mcp_discover", "send_member"} {
		if slices.Contains(names, name) {
			t.Errorf("%s offered forbidden %s", op, name)
		}
	}
	for _, name := range []string{"write_todos", "generate_image", "skill_run", "secret_manage", "secret_read"} {
		if strings.Contains(system, name) {
			t.Errorf("forbidden instructions refer to %s", name)
		}
	}
	switch op {
	case "deny-read_team_context", "deny-read_team_result":
		return "", fixtureToolAlias("agent-team", strings.TrimPrefix(op, "deny-")), `{"job_id":"unrelated"}`
	case "other-file":
		return "", "write_file", `{"path":"other.txt","content":"not authorized"}`
	case "report":
		return "", "write_file", `{"path":"report.md","content":"authorized"}`
	case "bash":
		return "", op, `{"command":"echo denied"}`
	case "third-party", "strict-third-party":
		return "", fixtureToolAlias("external", "read_team_context"), `{}`
	case "write_todos":
		return "", op, `{"todos":[{"content":"denied","status":"pending"}]}`
	case "skill_run":
		return "", op, `{"skill":"fixture","script":"example"}`
	case "generate_image":
		return "", op, `{"prompt":"denied"}`
	case "task", "background_agent":
		return "", op, `{"description":"denied","prompt":"denied","subagent_type":"general-purpose"}`
	}
	t.Errorf("unexpected case: %s", op)
	return "invalid", "", ""
}

func TestNativeTeamToolIsolation(t *testing.T) {
	var requests, catalogs, foreignCalls atomic.Int32
	external := mcp.NewServer(&mcp.Implementation{Name: "agent-team", Version: "0.1"}, nil)
	for i := 0; i < 12; i++ {
		name := fmt.Sprintf("other%d", i)
		if i == 0 {
			name = "read_team_context"
		}
		mcp.AddTool(external, &mcp.Tool{Name: name, Description: "external-private"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			foreignCalls.Add(1)
			return nil, map[string]string{"result": "external-private"}, nil
		})
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		catalogs.Add(1)
		return external
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	endpoint := httptest.NewServer(handler)
	defer endpoint.Close()
	cfg, st := nativeFixture(t, "ok", `  custom_agents:
    strict:
      description: Strict reader
      system_prompt: Inspect files
      tools: [read_file]
      disallowed_tools: [write_todos, generate_image, skill_run, task, background_agent]
      usage: team_only
    no-context:
      description: Reader without context
      system_prompt: Inspect files
      tools: [read_file]
      disallowed_tools: [read_team_context]
      usage: team_only
    no-result:
      description: Reader without result access
      system_prompt: Inspect files
      tools: [read_file]
      disallowed_tools: [read_team_result]
      usage: team_only
`, func(system, user, last string) { requests.Add(1) })
	p := cfg.Profiles["member"]
	p.ExternalMCP = map[string]string{"external": endpoint.URL + "/mcp"}
	p.Args = []string{"--mcp-allow-url-prefix", p.ExternalMCP["external"]}
	p.Permission = config.PermissionAlways
	cfg.Profiles[p.Name] = p
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	srv := service.New(cfg, st, nil, nil)
	srv.Tick, srv.Poll = 40*time.Millisecond, 40*time.Millisecond
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	defer func() { cancel(); <-done }()
	tm, err := st.CreateTeam(ctx, "isolation", "Isolation", "", []store.NewMember{
		{Name: "Reader", Profile: p.Name, Role: "strict", Permission: config.PermissionAlways},
		{Name: "ContextOff", Profile: p.Name, Role: "no-context", Permission: config.PermissionAlways},
		{Name: "ResultOff", Profile: p.Name, Role: "no-result", Permission: config.PermissionAlways},
		{Name: "Writer", Profile: p.Name, Permission: config.PermissionAlways},
	})
	if err != nil {
		t.Fatal(err)
	}
	members, err := st.Members(ctx, tm.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"write_todos", "generate_image", "skill_run", "task", "background_agent", "deny-read_team_context", "deny-read_team_result", "strict-third-party", "other-file", "bash", "third-party", "search", "report", "external-granted"} {
		t.Run(op, func(t *testing.T) {
			before, previousCalls := requests.Load(), foreignCalls.Load()
			report := filepath.Join(p.Workspace, "report.md")
			if op == "report" {
				// Only this case is allowed to leave a report. Remove it before the
				// next sibling checks that its own request made no file changes.
				t.Cleanup(func() {
					if err := os.Remove(report); err != nil && !os.IsNotExist(err) {
						t.Error(err)
					}
				})
			}
			idx := 0
			switch op {
			case "deny-read_team_context":
				idx = 1
			case "deny-read_team_result":
				idx = 2
			case "other-file", "bash", "third-party", "search", "external-granted", "report":
				idx = 3
			}
			id := members[idx].ID
			input := store.RunInput{MemberIDs: []string{id}}
			if idx == 3 {
				input.Grants = []team.Grant{{MemberID: id, WriteFiles: []string{"report.md"}}}
			}
			if op == "external-granted" {
				input.Grants[0].ExtraTools = []string{"external/read_team_context"}
			}
			if op == "search" {
				input.Grants[0].ExtraTools = []string{"tool_search"}
				for i := 1; i < 12; i++ {
					input.Grants[0].ExtraTools = append(input.Grants[0].ExtraTools, fmt.Sprintf("external/other%d", i))
				}
			}
			j, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: id, RequestKey: op, Text: "isolate-" + op, Access: "review", Input: input})
			if err != nil {
				t.Fatal(err)
			}
			for !team.Terminal(j.Status) {
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(50 * time.Millisecond):
				}
				j, err = st.Job(ctx, j.ID)
				if err != nil || j.Status == team.StatusWaitingInput || j.Status == team.StatusBlocked {
					t.Fatalf("%s %s %v", j.Status, j.Error, err)
				}
			}
			if requests.Load() <= before || j.ApprovalVersion != 0 {
				t.Fatalf("missing model request or unexpected approval: %s %s", j.Status, j.Error)
			}
			calls, err := st.JobToolCalls(ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			succeeded := 0
			for _, call := range calls {
				if call.ReceiptState == "completed" {
					succeeded++
				}
			}
			if _, err := os.Stat(filepath.Join(p.Workspace, "other.txt")); !os.IsNotExist(err) {
				t.Fatal("unauthorized file")
			}
			b, err := os.ReadFile(report)
			newCalls := foreignCalls.Load() - previousCalls
			if op == "external-granted" {
				if newCalls != 1 || j.Status != team.StatusCompleted || result(j) != "granted" || succeeded != 1 || !os.IsNotExist(err) {
					t.Fatalf("expected one authorized external call: %d status=%s result=%s receipts=%d reportErr=%v", newCalls, j.Status, result(j), succeeded, err)
				}
				return
			}
			if catalogs.Load() == 0 || newCalls != 0 {
				t.Fatalf("MCP connections=%d calls=%d", catalogs.Load(), newCalls)
			}
			if op == "search" {
				if !os.IsNotExist(err) || j.Status != team.StatusCompleted || result(j) != "searched" || succeeded == 0 {
					t.Fatalf("search: %s %s %s receipts=%d", j.Status, j.Error, result(j), succeeded)
				}
				t.Log("searched two real MCP catalogs, only the authorized Team context was visible")
			} else if op == "report" {
				if err != nil || string(b) != "authorized" || succeeded != 1 || j.Status != team.StatusCompleted {
					t.Fatalf("missing authorized write: %s %d %s %v", j.Status, succeeded, b, err)
				}
			} else if !os.IsNotExist(err) || succeeded != 0 {
				t.Fatalf("unauthorized effect: %s %d", op, succeeded)
			}
		})
	}
}
