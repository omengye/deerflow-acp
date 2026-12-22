package service_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func TestNativeTeamDiscoveryRestart(t *testing.T) {
	for _, mode := range []string{"adapter", "resource", "tool"} {
		t.Run(mode, func(t *testing.T) {
			cfg, st := nativeFixture(t, "ok", "")
			ctx, cancel := context.WithTimeout(t.Context(), 65*time.Second)
			defer cancel()
			var current atomic.Pointer[mcp.Server]
			var effects [11]atomic.Int32
			catalog := func(replace bool) *mcp.Server {
				s := mcp.NewServer(&mcp.Implementation{Name: "external", Version: "1"}, nil)
				for i := range effects {
					name := fmt.Sprintf("batch%d", i)
					if replace && i == 1 {
						name = "replacement"
					}
					mcp.AddTool(s, &mcp.Tool{Name: name, Description: "batch fixture"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
						effects[i].Add(1)
						return nil, map[string]bool{"done": true}, nil
					})
				}
				return s
			}
			current.Store(catalog(false))
			server := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return current.Load() }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
			defer server.Close()
			p := cfg.Profiles["member"]
			p.ExternalMCP = map[string]string{"external": server.URL + "/mcp"}
			p.Args = []string{"--mcp-allow-url-prefix", server.URL + "/mcp"}
			cfg.Profiles[p.Name] = p
			tm, err := st.CreateTeam(ctx, "batch", "Batch", "", []store.NewMember{{Name: "Member", Profile: p.Name}})
			if err != nil {
				t.Fatal(err)
			}
			ms, err := st.Members(ctx, tm.ID)
			if err != nil {
				t.Fatal(err)
			}
			id := ms[0].ID
			g := team.Grant{MemberID: id, ExtraTools: []string{"tool_search"}}
			for i := range effects {
				g.ExtraTools = append(g.ExtraTools, fmt.Sprintf("external/batch%d", i))
			}
			j, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: id, RequestKey: "batch", Text: "batch-discovery", Access: "review", Input: store.RunInput{MemberIDs: []string{id}, Grants: []team.Grant{g}}})
			if err != nil {
				t.Fatal(err)
			}
			var stop func()
			start := func() {
				srv := service.New(cfg, st, nil, nil)
				srv.Tick, srv.Poll, srv.ExecPoll, srv.RetryBackoff = 40*time.Millisecond, 40*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond
				live, quit := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() { done <- srv.Serve(live, ctx) }()
				stop = func() {
					quit()
					if e := <-done; e != nil && ctx.Err() == nil {
						t.Error(e)
					}
					stop = nil
				}
			}
			defer func() {
				if stop != nil {
					stop()
				}
			}()
			wait := func(prev int64) team.Job {
				t.Helper()
				for {
					job, e := st.Job(ctx, j.ID)
					if e != nil {
						t.Fatal(e)
					}
					if team.Terminal(job.Status) || job.Status == team.StatusBlocked || job.Status == team.StatusWaitingInput && job.ApprovalVersion > prev && job.Decision == "" {
						return job
					}
					select {
					case <-ctx.Done():
						t.Fatalf("timeout %s %s", job.Status, job.Error)
					case <-time.After(50 * time.Millisecond):
					}
				}
			}
			count := func() int32 {
				var total int32
				for i := range effects {
					total += effects[i].Load()
				}
				return total
			}
			start()
			pending := wait(0)
			// The engine collects a whole batch's approvals before dispatch.
			// Complete a distinct discovered call, then pause the next pair.
			for count() == 0 {
				if pending.Status != team.StatusWaitingInput || (!strings.Contains(pending.Permission, "tool_search") && !strings.Contains(pending.Permission, "batch")) {
					t.Fatalf("expected discovered call %s %s %.175s", pending.Status, pending.Error, pending.Permission)
				}
				if _, e := st.Decide(ctx, j.ID, "allow_once", pending.ApprovalVersion); e != nil {
					t.Fatal(e)
				}
				pending = wait(pending.ApprovalVersion)
			}
			if pending.Status != team.StatusWaitingInput || count() != 1 || effects[2].Load() != 1 || !strings.Contains(pending.Permission, "batch") {
				t.Fatalf("no batch pause %s effects=%d", pending.Status, count())
			}
			stop()
			switch mode {
			case "resource":
				p.ExternalMCP["external"] = server.URL + "/mcp/other"
			case "tool":
				current.Store(catalog(true))
			case "adapter":
				current.Store(catalog(false))
			}
			start()
			finished := wait(pending.ApprovalVersion)
			if _, e := st.Decide(ctx, j.ID, "allow_once", pending.ApprovalVersion); e == nil {
				t.Fatal("accepted stale approval")
			}
			// A saved decision request can be presented again before Eino
			// reconstructs the adapter. Answer the current versions and check
			// the actual dispatch boundary, not just the waiting state.
			for i := 0; i < 2 && finished.Status == team.StatusWaitingInput; i++ {
				if _, e := st.Decide(ctx, finished.ID, "allow_once", finished.ApprovalVersion); e != nil {
					t.Fatal(e)
				}
				finished = wait(finished.ApprovalVersion)
			}
			if finished.Status != team.StatusFailed && finished.Status != team.StatusBlocked || count() != 1 || finished.SessionID != pending.SessionID || finished.RunID != pending.RunID {
				t.Fatalf("unsafe resume %s %s effects=%d", finished.Status, finished.Error, count())
			}
			t.Logf("%s: %s, one original effect, stale approval rejected", mode, finished.Status)
		})
	}
}
