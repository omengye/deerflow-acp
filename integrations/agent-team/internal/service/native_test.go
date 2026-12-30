package service_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/testfixture"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/tools"
)

// TestMain lets the native test use this binary as the team tool server: the
// member daemon starts it as "<binary> mcp --db … --team … --member … --scope …".
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		fs := flag.NewFlagSet("mcp", flag.ExitOnError)
		db, teamID, memberID := fs.String("db", "", ""), fs.String("team", "", ""), fs.String("member", "", "")
		scope := fs.String("scope", "", "")
		_ = fs.Parse(os.Args[2:])
		st, err := store.Open(*db)
		if err == nil {
			err = tools.Run(context.Background(), st, *teamID, *memberID, *scope)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const citation = "https://research.example/source"

func reportText() string {
	return "Research report\n" + strings.Repeat("核实数据来源与报告正文。\n", 1500) + citation
}

func scriptedDesktop(t *testing.T, user string, n int, last string, tool func(string) string, tools int, pageOffset *atomic.Int64) (string, string, string) {
	var payload struct{ Team team.Context }
	idx := strings.LastIndex(user, "\n{\n") + 1
	if json.Unmarshal([]byte(user[idx:]), &payload) != nil || payload.Team.Collaboration == nil {
		t.Errorf("invalid desktop payload")
		return "invalid", "", ""
	}
	c := payload.Team.Collaboration
	prev := payload.Team.Previous
	if c.Coordinating {
		if tools != 0 {
			t.Errorf("private call saw %d tools", tools)
		}
		if c.Goal == "desktop-research" {
			switch len(prev) {
			case 0:
				return `{"action":"dispatch","assignments":[{"member":"Researcher","task":"retrieve source"}]}`, "", ""
			case 1:
				return `{"action":"dispatch","assignments":[{"member":"Writer","task":"publish report"}]}`, "", ""
			case 2:
				return `{"action":"dispatch","assignments":[{"member":"FactChecker","task":"check report"}]}`, "", ""
			}
		} else if len(prev) == 0 {
			return `{"action":"dispatch","assignments":[{"member":"Proponent","task":"support"},{"member":"Critic","task":"challenge"}]}`, "", ""
		}
		return `{"action":"complete"}`, "", ""
	}
	switch c.Purpose {
	case "research":
		if n == 0 {
			return "", tool("web_search"), `{"query":"verified result"}`
		}
		if !strings.Contains(last, citation) {
			t.Errorf("retrieval missing source %.160s", last)
		}
		return "Evidence " + citation, "", ""
	case "draft":
		if n == 0 {
			raw, _ := json.Marshal(map[string]string{"path": "docs/research.md", "content": reportText()})
			return "", tool("write_file"), string(raw)
		}
		return reportText(), "", ""
	case "fact_check":
		if strings.Contains(last, "pending_settlement") {
			return "Fact check recorded", "", ""
		}
		if len(prev) != 2 || !prev[1].Truncated || prev[1].ResultJobID == "" {
			t.Error("missing report reference")
			return "invalid", "", ""
		}
		if n > 0 {
			var out struct{ Content []struct{ Text string } }
			var page struct {
				Result struct {
					Text     string
					Offset   int
					Next     int `json:"next_offset"`
					Complete bool
				}
			}
			if json.Unmarshal([]byte(last), &out) != nil || len(out.Content) != 1 || json.Unmarshal([]byte(out.Content[0].Text), &page) != nil {
				t.Errorf("invalid report page %.180s", last)
				return "invalid", "", ""
			}
			r := page.Result
			start := int(pageOffset.Load())
			end := start + len(r.Text)
			if r.Text == "" || r.Offset != start || end > len(reportText()) || reportText()[start:end] != r.Text || !r.Complete && end != r.Next || r.Complete != (end == len(reportText())) {
				t.Error("bad report page")
				return "invalid", "", ""
			}
			pageOffset.Store(int64(end))
		}
		if pageOffset.Load() < int64(len(reportText())) {
			return "", tool("read_team_result"), fmt.Sprintf(`{"job_id":%q,"offset":%d}`, prev[1].ResultJobID, pageOffset.Load())
		}
		v, _ := json.Marshal(team.Verdict{Verdict: "pass", Summary: "Source and report verified", Evidence: c.Evidence, Revision: c.Artifact})
		return "", tool("submit_verdict"), string(v)
	case "con":
		return "The costs exceed budget.", "", ""
	case "pro":
		return "The design improves isolation.", "", ""
	default:
		if strings.Contains(user, `"request": "support"`) {
			return "Support evidence", "", ""
		}
		return "Counter evidence", "", ""
	}
}

// nativeModel scripts an OpenAI-compatible chat model by the team request in
// the latest user message.
func nativeModel(t *testing.T, final string, observers ...func(system, user, last string)) *httptest.Server {
	var pageOffset, reportOffset atomic.Int64
	var firstVerdict atomic.Value
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct{ Name string } `json:"function"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		lastTool := ""
		user, toolResult := "", false
		var system string
		toolCount := 0
		for _, m := range req.Messages {
			var text string
			if json.Unmarshal(m.Content, &text) != nil {
				var parts []struct{ Text string }
				_ = json.Unmarshal(m.Content, &parts)
				for _, p := range parts {
					text += p.Text
				}
			}
			switch m.Role {
			case "system":
				system += text
			case "user":
				user, toolResult = text, false
				toolCount = 0
			case "tool":
				lastTool = text
				toolResult = true
				toolCount++
			}
		}
		for _, observe := range observers {
			observe(system, user, lastTool)
		}
		tool := func(suffix string) string {
			for _, f := range req.Tools {
				if strings.Contains(f.Function.Name, suffix) {
					return f.Function.Name
				}
			}
			t.Errorf("model was not offered %s", suffix)
			return suffix
		}
		reply, call, args := "ok", "", ""
		switch {
		case final == "team-auto-script" && strings.Contains(system, "independent permission reviewer"):
			reply = `[{"id":"1","decision":"ALLOW","reason":"in_scope"}]`
			if !req.Stream {
				w.Header().Set("Content-Type", "application/json")
				message := map[string]string{"role": "assistant", "content": reply}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "fixture", "choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": "stop"}}})
				return
			}
		case strings.Contains(user, `"request": "batch-discovery"`):
			switch toolCount {
			case 0:
				call, args = tool("tool_search"), `{"query":"batch"}`
			case 1:
				if !strings.Contains(lastTool, "batch0") || !strings.Contains(lastTool, "batch1") {
					t.Errorf("missing dynamic matches: %.180s", lastTool)
				}
				call, args = tool("external_batch2_"), "{}"
			case 2:
				call, args = tool("external_batch0_"), "{}"
			default:
				reply = "batch settled"
			}
		case strings.Contains(user, `"request": "isolate-`):
			var names []string
			for _, f := range req.Tools {
				names = append(names, f.Function.Name)
			}
			reply, call, args = isolationReply(t, user, system, lastTool, toolCount, names)
		case strings.Contains(user, `"request": "skill-matrix-`):
			var names []string
			for _, tool := range req.Tools {
				names = append(names, tool.Function.Name)
			}
			reply, call, args = skillMatrixReply(t, system, user, toolCount, lastTool, names)
		case strings.Contains(user, `"request": "high-risk-fixture"`):
			if !toolResult {
				call = tool("bash")
				args = `{"command":"Write-Output 'reviewed-command'; $null = $env:DEERFLOW_SECRET_OUT"}`
			} else {
				if !strings.Contains(lastTool, "reviewed-command") {
					t.Errorf("fixture did not run: %.300s", lastTool)
				}
				reply = "Reviewed command completed"
			}
		case strings.Contains(user, `"request": "team-auto-`):
			const command = `{"script":". './check.ps1'; Write-Output 'check-complete'"}`
			if strings.Contains(user, `"request": "team-auto-unread"`) {
				if !toolResult {
					call, args = tool("execute"), command
				} else if strings.Contains(lastTool, "check-complete") && strings.Contains(lastTool, "team-script-ok") {
					reply = "Reviewed existing script"
				} else {
					t.Errorf("missing reviewed script result: %.300s", lastTool)
				}
				break
			}
			switch toolCount {
			case 0:
				call, args = tool("read_file"), `{"path":"check.ps1"}`
			case 1:
				if !strings.Contains(lastTool, "team-script-ok") {
					t.Errorf("missing script read: %.300s", lastTool)
				}
				call, args = tool("execute"), command
			case 2:
				if !strings.Contains(lastTool, "team-script-ok") || !strings.Contains(lastTool, "check-complete") {
					t.Errorf("script execution failed: %.300s", lastTool)
				}
				call, args = tool("present_files"), `{"paths":[".deerflow/outputs/report.txt"]}`
			default:
				if !strings.Contains(lastTool, "report.txt") || !strings.Contains(lastTool, "resource_link") {
					t.Errorf("missing local artifact: %.300s", lastTool)
				}
				reply = "Team report ready"
			}
		case strings.Contains(user, `"request": "compile-inherited"`):
			if !toolResult {
				call = tool("bash")
				args = compileFixtureArgs(t)
			} else {
				if !strings.Contains(lastTool, "PASS: TestSum") {
					t.Errorf("compile and test failed: %.500s", lastTool)
				}
				reply = "Compiler and tests completed"
			}
		case strings.Contains(user, `"request": "single-`):
			op, input := "web_search", `{"query":"verified result"}`
			if strings.Contains(user, "single-web_fetch-") {
				op, input = "web_fetch", `{"url":"https://research.example/source"}`
			}
			if strings.Contains(user, "single-write_file-") {
				op, input = "write_file", `{"path":"docs/declined.md","content":"do not write"}`
			}
			for _, f := range req.Tools {
				name := f.Function.Name
				if name == "task" || name == "background_agent" || op != "write_file" && (name == "write_file" || name == "str_replace" || name == "edit_file") {
					t.Errorf("unexpected %s for %s", name, op)
				}
			}
			if op != "write_file" {
				tool("web_search")
				tool("web_fetch")
			}
			if !toolResult {
				call, args = tool(op), input
			} else if strings.Contains(user, "single-"+op+"-true") {
				if strings.Contains(lastTool, citation) || strings.Contains(lastTool, "Fetch proof") {
					t.Error("unexpected data after rejection")
				}
				reply = "The operation was declined. No change was made."
			} else {
				if (op == "web_search" && !strings.Contains(lastTool, citation)) || (op == "web_fetch" && !strings.Contains(lastTool, "Fetch proof")) {
					t.Errorf("missing fixture result for %s %.120s", op, lastTool)
				}
				reply = "Verified " + citation
			}
		case strings.Contains(user, `"request": "checkpoint-pair"`):
			switch toolCount {
			case 0:
				call, args = tool("write_file"), `{"path":"first.txt","content":"one"}`
			case 1:
				call, args = tool("write_file"), `{"path":"second.txt","content":"two"}`
			default:
				reply = "pair complete"
			}
		case strings.Contains(user, `"request": "checkpoint-read"`):
			switch toolCount {
			case 0:
				call, args = tool("read_file"), `{"path":"first.txt"}`
			case 1:
				if !strings.Contains(lastTool, "first-visible") {
					t.Error("first read missing")
				}
				call, args = tool("write_file"), `{"path":"checkpoint.txt","content":"discard"}`
			case 2:
				call, args = tool("read_file"), `{"path":"second.txt"}`
			default:
				if strings.Contains(lastTool, "second-private") {
					t.Error("revealed revoked file")
				}
				reply = "reads complete"
			}
		case strings.Contains(user, `"request": "document-fixture:`):
			var envelope struct{ Request string }
			var fixture struct {
				Tool string
				Args json.RawMessage
			}
			if json.Unmarshal([]byte(user[strings.LastIndex(user, "\n{\n")+1:]), &envelope) != nil || json.Unmarshal([]byte(strings.TrimPrefix(envelope.Request, "document-fixture:")), &fixture) != nil {
				t.Error("invalid document fixture")
				break
			}
			if !toolResult {
				call, args = tool(fixture.Tool), string(fixture.Args)
			} else {
				if fixture.Tool != "write_file" && !strings.Contains(lastTool, "peer-document-content") {
					t.Errorf("missing document result: %.160s", lastTool)
				}
				reply = "document completed"
			}
		case strings.Contains(user, `"request": "matrix-`):
			reply, call, args = fileMatrixReply(t, user, toolCount, tool)
		case strings.Contains(user, "G07-"):
			var payload struct{ Team team.Context }
			if err := json.Unmarshal([]byte(user[strings.LastIndex(user, "\n{\n")+1:]), &payload); err != nil || payload.Team.Collaboration == nil {
				t.Errorf("cross-node context %v", err)
				break
			}
			plan := payload.Team.Collaboration
			withBytes := strings.Contains(user, "G07-bytes")
			switch {
			case plan.Coordinating:
				if len(req.Tools) != 0 {
					t.Error("coordinator received tools")
				}
				switch {
				case strings.Contains(user, "Independent reply"):
					reply = `{"action":"complete"}`
				case strings.Contains(user, "Developer finished"):
					reply = `{"action":"dispatch","assignments":[{"member":"Reviewer","task":"Read the supplied change independently"}]}`
				default:
					reply = `{"action":"dispatch","assignments":[{"member":"Developer","task":"Write the report"}]}`
				}
			case plan.Purpose == "deliverable":
				switch toolCount {
				case 0:
					call, args = tool("read_file"), `{"path":"docs/report.md"}`
				case 1:
					if !strings.Contains(lastTool, "total 41") {
						t.Error("wrong original file")
					}
					call, args = tool("str_replace"), fmt.Sprintf(`{"path":"docs/report.md","old_str":"total 41","new_str":"total 42","expected_version":"%x"}`, sha256.Sum256([]byte("total 41")))
				default:
					reply = "Developer finished docs/report.md"
					if withBytes {
						reply += "\n```file:docs/report.md\ntotal 42\n```"
					}
				}
			case plan.Purpose == "review":
				tool("read_file") // the guest reader may read only its own workspace
				for _, f := range req.Tools {
					switch f.Function.Name {
					case "write_file", "edit_file", "str_replace", "send_member", "bash", "execute", "skill_run":
						t.Errorf("guest saw %s", f.Function.Name)
					}
				}
				switch toolCount {
				case 0:
					if len(payload.Team.Previous) == 0 {
						t.Error("no authorized reply")
						break
					}
					call, args = tool("read_team_result"), fmt.Sprintf(`{"job_id":%q,"offset":0}`, payload.Team.Previous[0].ResultJobID)
				case 1:
					if !strings.Contains(lastTool, "Developer finished") || strings.Contains(lastTool, "total 42") != withBytes {
						t.Error("wrong shared report")
					}
					raw, _ := json.Marshal(team.Verdict{Verdict: "pass", Revision: plan.Artifact, Summary: "Independent review", Evidence: plan.Evidence})
					call, args = tool("submit_verdict"), string(raw)
				default:
					if strings.Contains(lastTool, "receipt") != withBytes {
						t.Errorf("unexpected verdict %.240s", lastTool)
					}
					reply = "Independent reply"
				}
			}
		case strings.Contains(user, `"goal": "native-scope-check"`):
			reply, call, args = scopeReply(t, user, toolCount, lastTool, tool)
		case strings.Contains(user, `"goal": "proof-`):
			reply, call, args = researchReply(t, user, toolCount, lastTool, tool)
		case strings.Contains(user, "desktop-panel") || strings.Contains(user, "desktop-free") || strings.Contains(user, "desktop-research"):
			reply, call, args = scriptedDesktop(t, user, toolCount, lastTool, tool, len(req.Tools), &reportOffset)
		case strings.Contains(user, "1B-rework"):
			reply, call, args = scriptedRework(t, user, toolCount, lastTool, tool, len(req.Tools), &pageOffset)
		case strings.Contains(user, "1B-verify") && strings.Contains(user, `"coordinating": true`):
			if len(req.Tools) != 0 {
				t.Errorf("private turn received %d tools", len(req.Tools))
			}
			switch {
			case strings.Contains(user, "Review recorded"):
				reply = `{"action":"complete"}`
			case strings.Contains(user, "Developer finished"):
				reply = `{"action":"dispatch","assignments":[{"member":"Reviewer","task":"check-artifact"}]}`
			default:
				reply = `{"action":"dispatch","assignments":[{"member":"Developer","task":"phase1-develop"}]}`
			}
		case strings.Contains(user, "check-artifact") && strings.Contains(user, "1B-verify"):
			repeat := strings.Contains(user, "1B-verify-repeat")
			switch {
			case toolCount == 0:
				call, args = tool("read_file"), `{"path":"docs/report.md"}`
			case toolCount == 1 || repeat && toolCount <= 3:
				if toolCount == 1 && !strings.Contains(lastTool, "total 42") {
					t.Errorf("readback: %q", lastTool)
				}
				var payload struct{ Team team.Context }
				if err := json.Unmarshal([]byte(user[strings.Index(user, "{"):]), &payload); err != nil || payload.Team.Collaboration == nil || len(payload.Team.Collaboration.Evidence) == 0 {
					t.Errorf("missing artifact: %v %.400s", err, user)
					break
				}
				plan := payload.Team.Collaboration
				v := team.Verdict{Verdict: "pass", Revision: plan.Artifact, Summary: "verified total 42", Evidence: plan.Evidence}
				if toolCount == 2 || toolCount == 3 {
					var envelope struct{ Content []struct{ Text string } }
					var acknowledgement struct{ Receipt, Status string }
					if json.Unmarshal([]byte(lastTool), &envelope) != nil || len(envelope.Content) != 1 || json.Unmarshal([]byte(envelope.Content[0].Text), &acknowledgement) != nil || acknowledgement.Status != "pending_settlement" || acknowledgement.Receipt == "" {
						t.Errorf("missing verdict receipt: %.240s", lastTool)
					}
					if toolCount == 2 {
						firstVerdict.Store(acknowledgement.Receipt)
					} else {
						if firstVerdict.Load() != acknowledgement.Receipt {
							t.Error("same verdict produced different receipts")
						}
						v.Summary = "conflicting verdict"
					}
				}
				raw, _ := json.Marshal(v)
				call, args = tool("submit_verdict"), string(raw)
			default:
				if repeat {
					if toolCount != 4 || !strings.Contains(lastTool, "verdict conflict") {
						t.Errorf("conflicting verdict was not rejected: %.200s", lastTool)
					}
				} else if !strings.Contains(lastTool, "receipt") {
					t.Errorf("verdict rejected: %q", lastTool)
				}
				reply = "Review recorded"
			}
		case strings.Contains(user, "phase1-develop") && toolCount == 0:
			call, args = tool("read_file"), `{"path":"docs/report.md"}`
		case strings.Contains(user, "phase1-develop") && toolCount == 1:
			if !strings.Contains(lastTool, "total 41") {
				t.Errorf("read before replace failed: %q", lastTool)
			}
			call, args = tool("str_replace"), fmt.Sprintf(`{"path":"docs/report.md","old_str":"total 41","new_str":"total 42","expected_version":"%x"}`, sha256.Sum256([]byte("total 41")))
		case strings.Contains(user, "phase1-develop"):
			reply = "Developer finished"
		case strings.Contains(user, "phase1-check") && toolCount == 0:
			for _, f := range req.Tools {
				switch f.Function.Name {
				case "task", "background_agent", "str_replace", "write_file", "bash", "edit_file", "web_search":
					t.Errorf("reviewer saw %s", f.Function.Name)
				}
			}
			call, args = tool("read_file"), `{"path":"docs/report.md"}`
		case strings.Contains(user, "phase1-check"):
			if !strings.Contains(lastTool, "total 42") {
				t.Errorf("review did not see updated file: %q", lastTool)
			}
			reply = "Read back total 42"
		case strings.Contains(user, "Team result receipt"):
			switch {
			case strings.Contains(user, `"status": "timed_out"`):
				reply = "Timed out."
			case strings.Contains(user, `"result": "C verified 42."`):
				reply = "B reviewed 42."
			case strings.Contains(user, `"result": "B reviewed 42."`):
				reply = "A accepted 42."
			case strings.Contains(user, `"result": "Confirmed: Paris."`):
				reply = final
			case strings.Contains(user, `"result_job_id":`):
				if !toolResult {
					var marker struct {
						Receipt struct {
							ResultJobID string `json:"result_job_id"`
						} `json:"receipt"`
					}
					if idx := strings.Index(user, "{"); idx >= 0 {
						_ = json.Unmarshal([]byte(user[idx:]), &marker)
					}
					if marker.Receipt.ResultJobID != "" {
						call, args = tool("read_team_result"), fmt.Sprintf(`{"job_id":%q}`, marker.Receipt.ResultJobID)
					} else {
						reply = "Missing result_job_id."
					}
				} else {
					reply = "Remote verified: " + final
				}
			default:
				reply = "Unexpected receipt."
			}
		case strings.Contains(user, "native-lost-admission") && !toolResult:
			call, args = tool("read_team_context"), "{}"
		case strings.Contains(user, "native-lost-admission") && toolCount == 1:
			call, args = "write_file", `{"path":"admitted-once.txt","content":"durable effect"}`
		case strings.Contains(user, "native-lost-admission"):
			reply = "Recovered native answer."
		case strings.Contains(user, `"request": "native-remote-handoff"`) && !toolResult:
			call, args = tool("read_team_context"), "{}"
		case strings.Contains(user, `"request": "native-remote-handoff"`) && toolCount == 1:
			call, args = tool("send_member"), `{"member":"B","text":"native-remote-long","request_id":"remote-long"}`
		case strings.Contains(user, `"request": "native-remote-handoff"`):
			reply = "Asked remote B."
		case strings.Contains(user, `"request": "native-remote-long"`):
			reply = "Remote: " + final
		case strings.Contains(user, `"request": "gateway-files"`) && !toolResult:
			call, args = "write_file", `{"path":"reports/result.txt","content":"first"}`
		case strings.Contains(user, `"request": "gateway-files"`) && toolCount == 1:
			call, args = "edit_file", fmt.Sprintf(`{"path":"reports/result.txt","old_text":"first","new_text":"edited","expected_version":"%x"}`, sha256.Sum256([]byte("first")))
		case strings.Contains(user, `"request": "gateway-files"`) && toolCount == 2:
			call, args = tool("task_note"), `{"action":"list"}`
		case strings.Contains(user, `"request": "native-nested"`) && !toolResult:
			call, args = tool("send_member"), `{"member":"B","text":"native-review","request_id":"review"}`
		case strings.Contains(user, `"request": "native-review"`) && !toolResult:
			call, args = tool("send_member"), `{"member":"C","text":"native-evidence","request_id":"evidence"}`
		case strings.Contains(user, `"request": "native-evidence"`):
			reply = "C verified 42."
		case strings.Contains(user, `"request": "native-handoff"`) && !toolResult:
			call, args = tool("send_member"), `{"member":"B","text":"native-confirm","request_id":"confirm"}`
		case strings.Contains(user, `"request": "native-handoff"`):
			reply = "Asked B to confirm."
		case strings.Contains(user, `"request": "native-confirm"`):
			reply = "Confirmed: Paris."
		case strings.Contains(user, `"request": "native-write"`) && !toolResult:
			call, args = "write_file", `{"path":"approved.txt","content":"approved"}`
		case strings.Contains(user, `"request": "native-write"`):
			reply = "Written."
		case strings.Contains(user, `"request": "managed-write"`) && !toolResult:
			call, args = "write_file", `{"path":"report.txt","content":"reviewed"}`
		case strings.Contains(user, `"request": "managed-write"`):
			reply = "Write request finished."
		case strings.Contains(user, `"request": "restart-write"`) && !toolResult:
			call, args = "write_file", `{"path":"restarted.txt","content":"after restart"}`
		case strings.Contains(user, `"request": "restart-write"`):
			reply = "Written after restart."
		case strings.Contains(user, `"request": "version-race"`) && !toolResult:
			call, args = "write_file", `{"path":"racing.txt","content":"obsolete proposal"}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta map[string]any, finish any) {
			data, _ := json.Marshal(map[string]any{"id": "fixture", "object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
		if call != "" {
			id := "call-" + call
			if strings.Contains(user, "native-scope-check") || strings.Contains(user, "1B-rework") || strings.Contains(user, "1B-verify-repeat") || strings.Contains(user, "desktop-research") || strings.Contains(user, "checkpoint-") || strings.Contains(user, "skill-matrix-") {
				id = fmt.Sprintf("call-%s-%d", call, toolCount)
			}
			calls := []any{map[string]any{"index": 0, "id": id, "type": "function", "function": map[string]any{"name": call, "arguments": args}}}
			if strings.Contains(user, `"request": "batch-discovery"`) && toolCount == 2 {
				calls = append(calls, map[string]any{"index": 1, "id": "other-batch-call", "type": "function", "function": map[string]any{"name": tool("external_batch1_"), "arguments": "{}"}})
			}
			send(map[string]any{"role": "assistant", "tool_calls": calls}, nil)
			send(map[string]any{}, "tool_calls")
		} else {
			send(map[string]any{"role": "assistant", "content": reply}, nil)
			send(map[string]any{}, "stop")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

// The coordinator works with the real Rust Bridge and Go daemon: team tools
// run without asking the user, a handoff returns a receipt whose turn is the
// task's answer, a long answer is kept whole, every request runs in its own
// conversation, and a write to the granted file waits for the user's
// approval. Set DEERFLOW_TEST_BRIDGE and DEERFLOW_TEST_GO_DAEMON.
func TestNativeTeamIntegration(t *testing.T) {
	testNativeTeam(t, false)
}

func TestNativeTeamGatewayIntegration(t *testing.T) {
	testNativeTeam(t, true)
}

func nativeFixture(t *testing.T, final, custom string, observers ...func(system, user, last string)) (*config.Config, *store.Store) {
	t.Helper()
	bridge, daemon := os.Getenv("DEERFLOW_TEST_BRIDGE"), os.Getenv("DEERFLOW_TEST_GO_DAEMON")
	if bridge == "" || daemon == "" || testing.Short() {
		t.Skip("set DEERFLOW_TEST_BRIDGE and DEERFLOW_TEST_GO_DAEMON")
	}
	model := nativeModel(t, final, observers...)
	t.Cleanup(model.Close)

	dir := t.TempDir()
	ws, runtimeDir, dataDir := filepath.Join(dir, "ws"), filepath.Join(dir, "runtime"), filepath.Join(dir, "data")
	for _, d := range []string{ws, runtimeDir, dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemonConfig := filepath.Join(dir, "config.yaml")
	yaml := "config_version: eino-harness-v1\nlocal_acp:\n  permission_mode: auto\n  session_cleanup_enabled: false\n" +
		"models:\n  - name: fixture\n    provider: openai\n    model: fixture\n    api_key: fixture-only-key\n    base_url: " + model.URL + "/v1\n    context_window: 131072\n" +
		"default_model: fixture\nsubagents:\n  enabled: false\nskills:\n  enabled: false\nsummarization:\n  enabled: false\nmemory:\n  enabled: false\n"
	yaml = strings.Replace(yaml, "skills:\n  enabled: false", custom+"skills:\n  enabled: false", 1)
	if err := os.WriteFile(daemonConfig, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if packaged := os.Getenv("DEERFLOW_TEST_TEAM_MCP"); packaged != "" {
		self = packaged
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Database: filepath.Join(dir, "team#native.sqlite3"), MaxActive: 4, MCPCommand: self, Profiles: map[string]config.Profile{
		"member": {Name: "member", Bridge: bridge, Daemon: daemon, Config: daemonConfig, RuntimeDir: runtimeDir, DataDir: dataDir, Workspace: ws, Permission: config.PermissionAsk, StartTimeoutSeconds: 90},
	}}
	t.Cleanup(func() {
		stop := exec.Command(bridge, "--stop-daemon", "--config", daemonConfig, "--runtime-dir", runtimeDir)
		_ = stop.Run()
	})
	st, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return cfg, st
}

func testNativeTeam(t *testing.T, gateway bool) {
	t.Helper()
	final := "Final: Paris. " + strings.Repeat("核实依据。", 1000)
	cfg, st := nativeFixture(t, final, "")
	// Gate writes and delegation while automatic reads continue through
	// handoffs. Ask (including reads) is covered by the desktop workflow.
	profile := cfg.Profiles["member"]
	profile.Permission = config.PermissionAuto
	cfg.Profiles["member"] = profile
	yaml, err := os.ReadFile(profile.Config)
	if err != nil {
		t.Fatal(err)
	}
	rules := `  permission_mode: auto
  permission_rules:
    - action: ask
      tool: write_file
    - action: ask
      tool: str_replace
    - action: ask
      tool: edit_file`
	if err = os.WriteFile(profile.Config, []byte(strings.Replace(string(yaml), "  permission_mode: auto", rules, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	ws := profile.Workspace
	ctx := context.Background()
	tm, err := st.CreateTeam(ctx, "native", "Native", "Answer with checked facts", []store.NewMember{{Name: "A", Profile: "member"}, {Name: "B", Profile: "member"}, {Name: "C", Profile: "member"}})
	if err != nil {
		t.Fatal(err)
	}
	dial := service.BridgeDialer(cfg)
	var crashBridge func()
	if gateway {
		dial, crashBridge = nativeGateway(t, cfg)
	}
	lost, messageID := nativeUnconfirmedCancellation(t, cfg, st, tm.ID, dial)
	logs := &lockedBuffer{}
	// serve starts a coordinator; its result stops it the way the first
	// interrupt does, which lets started runs finish.
	serve := func() func() {
		s := service.New(cfg, st, dial, slog.New(slog.NewTextHandler(logs, nil)))
		s.Tick, s.Poll = 50*time.Millisecond, 50*time.Millisecond
		stop, stopNow := context.WithCancel(ctx)
		halt, haltNow := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { _ = s.Serve(stop, halt); close(done) }()
		t.Cleanup(func() { stopNow(); haltNow(); <-done })
		return func() {
			stopNow()
			select {
			case <-done:
			case <-time.After(60 * time.Second):
				t.Fatal("the coordinator did not stop")
			}
		}
	}
	stopServe := serve()

	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(90 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				jobs, _ := st.Jobs(ctx, tm.ID)
				for _, j := range jobs {
					t.Logf("job %s %s → %s %s %q", j.ID[:8], j.Kind, j.MemberID[:8], j.Status, j.Error)
				}
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}

	until("the cancelled submission's original outcome", func() bool {
		j, err := st.Job(ctx, lost.ID)
		return err == nil && team.Terminal(j.Status)
	})
	if j, err := st.Job(ctx, lost.ID); err != nil || j.Status != team.StatusCompleted || j.MessageID != messageID || !j.ToolsUsed || result(j) != "Recovered native answer." {
		t.Fatalf("reconciled status=%s message=%q tools=%t result=%q err=%v", j.Status, j.MessageID, j.ToolsUsed, result(j), err)
	}
	if data, err := os.ReadFile(filepath.Join(ws, "admitted-once.txt")); err != nil || string(data) != "durable effect" {
		t.Fatalf("unconfirmed write not retained: %q %v", data, err)
	}

	// Explicit delegation passes through the same one-use approval channel.
	approveDelegate := func(root string) bool {
		jobs, _ := st.Jobs(ctx, tm.ID)
		for _, j := range jobs {
			if j.Root == root && j.Status == team.StatusWaitingInput {
				if !strings.Contains(j.Permission, "send_member") {
					t.Fatalf("unexpected permission: %s", j.Permission)
				}
				if j.Decision == "" {
					if _, err := st.Decide(ctx, j.ID, "allow_once", j.ApprovalVersion); err != nil {
						t.Fatal(err)
					}
				}
				return true
			}
		}
		return false
	}
	root, _, err := st.Enqueue(ctx, store.EnqueueRequest{Input: testfixture.Peer(tm.ID), TeamID: tm.ID, Member: "A", Text: "native-handoff", RequestKey: "handoff", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	var task team.Task
	until("the handoff task", func() bool {
		task, _ = st.Task(ctx, root.ID)
		return !approveDelegate(root.ID) && task.Status != team.StatusWaitingInput && task.Status != team.StatusRunning
	})
	if task.Status != team.StatusCompleted || task.Answer.Kind != team.KindReceipt {
		t.Fatalf("handoff task = %s, answer %+v", task.Status, task.Answer)
	}
	if answer, _ := st.Output(ctx, task.Answer.ID); answer != final {
		t.Fatalf("answer has %d of %d bytes", len(answer), len(final))
	}
	events, _ := st.Events(ctx, tm.ID, root.ID, 0, 500)
	asked := 0
	for _, e := range events {
		if e.Status == team.StatusWaitingInput {
			asked++
		}
	}
	if asked != 1 {
		t.Fatalf("delegation approval count %d", asked)
	}

	nested, _, err := st.Enqueue(ctx, store.EnqueueRequest{Input: testfixture.Chain(tm.ID), TeamID: tm.ID, Member: "A", Text: "native-nested", RequestKey: "nested", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	until("the nested handoff", func() bool {
		task, err = st.Task(ctx, nested.ID)
		return err == nil && !approveDelegate(nested.ID) && task.Status != team.StatusWaitingInput && task.Status != team.StatusRunning
	})
	if task.Status != team.StatusCompleted || task.Jobs != 5 || task.Answer == nil || result(*task.Answer) != "A accepted 42." {
		t.Fatalf("nested status=%s jobs=%d answer=%+v", task.Status, task.Jobs, task.Answer)
	}

	// A write to the granted file asks the user.
	approvedKey, err := team.ArtifactKey(ws, "approved.txt")
	if err != nil {
		t.Fatal(err)
	}
	write, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "native-write", RequestKey: "write", Access: "edit", Target: "approved.txt", WriteKey: approvedKey})
	if err != nil {
		t.Fatal(err)
	}
	until("the write approval", func() bool {
		j, _ := st.Job(ctx, write.ID)
		return j.Status == team.StatusWaitingInput && strings.Contains(j.Permission, "write_file")
	})
	if gateway {
		// A completely independent Bridge process opens a second SSE
		// connection while A has an outstanding daemon -> client request.
		probeCtx, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		probe, err := dial(probeCtx, cfg.Profiles["member"])
		if err != nil {
			t.Fatal(err)
		}
		defer probe.Close()
		sid, err := probe.NewSession(probeCtx, ws, nil)
		if err != nil {
			t.Fatal(err)
		}
		pending, _ := st.Job(ctx, write.ID)
		if sid == pending.SessionID {
			t.Fatal("independent sessions shared an ID")
		}
		msg, err := probe.Prompt(probeCtx, sid, "independent probe", "probe")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := probe.LookupPrompt(probeCtx, sid, "probe"); err != nil || got != msg {
			t.Fatalf("probe admission %q: %v", got, err)
		}
		until("the independent session to finish", func() bool {
			e, err := probe.Execution(probeCtx, sid, acp.RunID(msg))
			return err == nil && e.Status == "completed"
		})
		if err = probe.CloseSession(probeCtx, sid); err != nil {
			t.Fatal(err)
		}
		probe.Close()
		if current, _ := st.Job(ctx, write.ID); current.Status != team.StatusWaitingInput || current.ApprovalVersion != pending.ApprovalVersion {
			t.Fatalf("second connection displaced pending approval: %+v", current)
		}
	}
	pending, _ := st.Job(ctx, write.ID)
	if _, err = st.Decide(ctx, write.ID, "allow_once", pending.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	until("the approved write", func() bool {
		j, _ := st.Job(ctx, write.ID)
		return team.Terminal(j.Status)
	})
	if j, _ := st.Job(ctx, write.ID); j.Status != team.StatusCompleted {
		t.Fatalf("write job = %s %q", j.Status, j.Error)
	}
	if data, err := os.ReadFile(filepath.Join(ws, "approved.txt")); err != nil || string(data) != "approved" {
		t.Fatalf("approved file = %q, %v", data, err)
	}
	// Each child uses a fresh conversation. Each returning receipt continues
	// its original requester's context, even three levels deep.
	isolated := nested
	if task.Answer == nil || len(task.Receipts) != 2 || task.Policy.Evidence != "" {
		t.Fatalf("isolated task: %+v", task)
	}
	jobs, _ := st.Jobs(ctx, tm.ID)
	sessions := map[string]string{}
	for _, j := range jobs {
		if j.Root != isolated.ID {
			continue
		}
		if strings.Contains(j.Input, "native-handoff") || j.ScopeID == "" || j.SessionID == "" {
			t.Fatal("isolated input or scope leaked")
		}
		if prior, ok := sessions[j.ScopeID]; ok && prior != j.SessionID {
			t.Fatal("receipt lost its conversation")
		}
		sessions[j.ScopeID] = j.SessionID
	}
	earlierWrite, err := st.Job(ctx, write.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, sid := range sessions {
		if seen[sid] {
			t.Fatal("two requests shared a review conversation")
		}
		seen[sid] = true
	}
	if len(sessions) != 3 || sessions[isolated.ID] == earlierWrite.SessionID {
		t.Fatalf("isolated conversations %+v", sessions)
	}
	artifact, err := team.ArtifactKey(ws, "report.txt")
	if err != nil {
		t.Fatal(err)
	}
	ro, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "managed-write", RequestKey: "readonly", Access: "review"})
	if err != nil {
		t.Fatal(err)
	}
	until("read-only write denied", func() bool { j, _ := st.Job(ctx, ro.ID); return team.Terminal(j.Status) })
	if _, err = os.Stat(filepath.Join(ws, "report.txt")); !os.IsNotExist(err) {
		t.Fatalf("review changed artifact: %v", err)
	}
	edit, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "managed-write", RequestKey: "edit", Access: "edit", Target: "report.txt", WriteKey: artifact})
	if err != nil {
		t.Fatal(err)
	}
	until("single-artifact write approval", func() bool { edit, _ = st.Job(ctx, edit.ID); return edit.Status == team.StatusWaitingInput })
	if _, err = st.Decide(ctx, edit.ID, "allow_once", edit.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	until("managed write", func() bool { j, _ := st.Job(ctx, edit.ID); return team.Terminal(j.Status) })
	if data, err := os.ReadFile(filepath.Join(ws, "report.txt")); err != nil || string(data) != "reviewed" {
		t.Fatalf("managed artifact %q: %v", data, err)
	}
	racingKey, err := team.ArtifactKey(ws, "racing.txt")
	if err != nil {
		t.Fatal(err)
	}
	racing, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "version-race", RequestKey: "version", Access: "edit", Target: "racing.txt", WriteKey: racingKey})
	if err != nil {
		t.Fatal(err)
	}
	until("approval for the original artifact version", func() bool { racing, _ = st.Job(ctx, racing.ID); return racing.Status == team.StatusWaitingInput })
	if err = os.WriteFile(filepath.Join(ws, "racing.txt"), []byte("newer revision"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = st.Decide(ctx, racing.ID, "allow_once", racing.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	until("version-checked action", func() bool { j, _ := st.Job(ctx, racing.ID); return team.Terminal(j.Status) })
	if data, err := os.ReadFile(filepath.Join(ws, "racing.txt")); err != nil || string(data) != "newer revision" {
		t.Fatalf("approval overwrote newer artifact: %q %v", data, err)
	}

	// Stopping the coordinator while a run waits for approval stops that run
	// at its tool boundary. The next coordinator attaches a new team tool
	// server process, and the daemon resumes the run on it.
	restartKey, err := team.ArtifactKey(ws, "restarted.txt")
	if err != nil {
		t.Fatal(err)
	}
	restart, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "restart-write", RequestKey: "restart", Access: "edit", Target: "restarted.txt", WriteKey: restartKey})
	if err != nil {
		t.Fatal(err)
	}
	until("the approval before the restart", func() bool { restart, _ = st.Job(ctx, restart.ID); return restart.Status == team.StatusWaitingInput })
	before := restart.ApprovalVersion
	stopServe()
	serve()
	until("the approval after the restart", func() bool {
		restart, _ = st.Job(ctx, restart.ID)
		return restart.Status == team.StatusWaitingInput && restart.ApprovalVersion > before || team.Terminal(restart.Status)
	})
	if restart.Status != team.StatusWaitingInput {
		t.Fatalf("restarted run = %s %q", restart.Status, restart.Error)
	}
	if gateway {
		// A killed Bridge cannot send DELETE. The gateway must release
		// only its transport and let this same run ask again.
		previous := restart
		crashBridge()
		until("the approval after loss of the remote Bridge", func() bool {
			restart, _ = st.Job(ctx, previous.ID)
			return restart.ApprovalVersion > previous.ApprovalVersion || team.Terminal(restart.Status)
		})
		if restart.Status != team.StatusWaitingInput || restart.RunID != previous.RunID || restart.SessionID != previous.SessionID {
			t.Fatalf("crash recovery changed the execution: %+v", restart)
		}
		if _, err = st.Decide(ctx, restart.ID, "allow_once", previous.ApprovalVersion); err == nil {
			t.Fatal("a decision for the disconnected Bridge was accepted")
		}
	}
	if _, err = st.Decide(ctx, restart.ID, "allow_once", restart.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	until("the resumed write", func() bool { restart, _ = st.Job(ctx, restart.ID); return team.Terminal(restart.Status) })
	if restart.Status != team.StatusCompleted || result(restart) != "Written after restart." {
		t.Fatalf("resumed run = %s %q %q", restart.Status, result(restart), restart.Error)
	}
	if data, err := os.ReadFile(filepath.Join(ws, "restarted.txt")); err != nil || string(data) != "after restart" {
		t.Fatalf("restarted file = %q, %v", data, err)
	}
}

func nativeGateway(t *testing.T, cfg *config.Config) (service.Dialer, func()) {
	t.Helper()
	p := cfg.Profiles["member"]
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	const variable = "DEERFLOW_TEAM_GATEWAY_TEST_TOKEN"
	token := rand.Text() + rand.Text()
	args := []string{"--gateway", "--gateway-multi-session", "--listen", addr, "--workspace", p.Workspace, "--config", p.Config, "--runtime-dir", p.RuntimeDir, "--data-dir", p.DataDir, "--daemon", p.Daemon, "--mcp-allow-command", cfg.MCPCommand, "--token-env", variable}
	cmd := exec.Command(p.Bridge, args...)
	cmd.Env = append(os.Environ(), variable+"="+token)
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	url := "http://" + addr + "/acp"
	probe := http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(60 * time.Second); ; {
		res, err := probe.Get(url)
		if err == nil {
			res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unauthenticated gateway: %s", res.Status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway readiness: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	wrong, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrong.Header.Set("Authorization", "Bearer "+rand.Text()+rand.Text())
	res, err := probe.Do(wrong)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("incorrect token accepted: %s", res.Status)
	}
	var latest atomic.Pointer[os.Process]
	dial := func(ctx context.Context, p config.Profile) (*acp.Client, error) {
		ctx, cancel := context.WithTimeout(ctx, p.StartTimeout())
		defer cancel()
		clientCmd := exec.Command(p.Bridge, "--remote", url, "--protocol", "v2", "--token-env", variable)
		clientCmd.Dir = p.Workspace
		clientCmd.Env = append(os.Environ(), variable+"="+token)
		client, err := acp.StartCommand(ctx, clientCmd)
		if err != nil {
			return nil, err
		}
		latest.Store(clientCmd.Process)
		return client, nil
	}
	return dial, func() {
		t.Helper()
		if err := latest.Load().Kill(); err != nil {
			t.Fatal(err)
		}
	}
}

// Leave SQLite between Freeze and Admitted, after the native daemon has
// committed a tool call and the final answer. Then cancel before serve starts.
func nativeUnconfirmedCancellation(t *testing.T, cfg *config.Config, st *store.Store, teamID string, dial service.Dialer) (team.Job, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	profile := cfg.Profiles["member"]
	client, err := dial(ctx, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	j, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: teamID, Member: "C", Text: "Read the team context", RequestKey: "lost", Access: "edit", Target: "admitted-once.txt", WriteKey: "admitted-once.txt"})
	if err != nil {
		t.Fatal(err)
	}
	j = testfixture.Freeze(t, ctx, client, cfg, st, j, "native-lost-admission")
	sid := j.SessionID
	if id, err := client.LookupPrompt(ctx, sid, j.ID); id != "" || err != nil {
		t.Fatalf("unsubmitted key: %q, %v", id, err)
	}
	turn, err := client.Track(sid)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Untrack(sid, turn)
	messageID, err := client.Prompt(ctx, sid, j.Input, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	for {
		if req := turn.Permission(); req != nil {
			if (!strings.Contains(req.Title, "read_team_context") && req.Title != "write_file") || !req.Select(req.Option("allow_once")) {
				t.Fatalf("unexpected test permission %s", req.Title)
			}
			turn.Resolve(req)
		}
		if idle := turn.Idle(); idle != nil {
			if idle.StopReason != "end_turn" {
				t.Fatalf("native fixture ended: %+v", idle)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-turn.Changed():
		}
	}
	if err = client.CloseSession(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if _, err = st.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	return j, messageID
}

// TestNativeTeamRemoteHTTPMCPIntegration verifies native remote profiles
// (`remote_url` + `token_env`) talking to a real Rust Bridge `--gateway
// --gateway-multi-session --mcp-allow-url-prefix <mcp_url>` fronting a real Go
// daemon, using the default BridgeDialer and embedded Streamable HTTP MCP.
func TestNativeTeamRemoteHTTPMCPIntegration(t *testing.T) {
	bridge, daemon := os.Getenv("DEERFLOW_TEST_BRIDGE"), os.Getenv("DEERFLOW_TEST_GO_DAEMON")
	if bridge == "" || daemon == "" || testing.Short() {
		t.Skip("set DEERFLOW_TEST_BRIDGE and DEERFLOW_TEST_GO_DAEMON")
	}
	final := "Paris-Remote-" + strings.Repeat("证据。", 1000) // triggers truncation + read_team_result
	model := nativeModel(t, final)
	t.Cleanup(model.Close)

	dir := t.TempDir()
	ws, runtimeDir, dataDir := filepath.Join(dir, "ws"), filepath.Join(dir, "runtime"), filepath.Join(dir, "data")
	for _, d := range []string{ws, runtimeDir, dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemonConfig := filepath.Join(dir, "config.yaml")
	yaml := "config_version: eino-harness-v1\nlocal_acp:\n  permission_mode: auto\n  session_cleanup_enabled: false\n" +
		"models:\n  - name: fixture\n    provider: openai\n    model: fixture\n    api_key: fixture-only-key\n    base_url: " + model.URL + "/v1\n    context_window: 131072\n" +
		"default_model: fixture\nsubagents:\n  enabled: false\nskills:\n  enabled: false\nsummarization:\n  enabled: false\nmemory:\n  enabled: false\n"
	if err := os.WriteFile(daemonConfig, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	reserveAddr := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		_ = l.Close()
		return addr
	}
	mcpAddr := reserveAddr()
	mcpURL := "http://" + mcpAddr + "/mcp"
	gwAddr := reserveAddr()
	gwURL := "http://" + gwAddr + "/acp"

	const tokenEnv = "DEERFLOW_TEAM_REMOTE_HTTP_MCP_TOKEN"
	token := rand.Text() + rand.Text()
	t.Setenv(tokenEnv, token)

	gwArgs := []string{
		"--gateway", "--gateway-multi-session",
		"--listen", gwAddr,
		"--workspace", ws,
		"--config", daemonConfig,
		"--runtime-dir", runtimeDir,
		"--data-dir", dataDir,
		"--daemon", daemon,
		"--mcp-allow-url-prefix", mcpURL,
		"--token-env", tokenEnv,
	}
	gwCmd := exec.Command(bridge, gwArgs...)
	gwCmd.Env = append(os.Environ(), tokenEnv+"="+token)
	if err := gwCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = gwCmd.Process.Kill()
		_ = gwCmd.Wait()
		_ = exec.Command(bridge, "--stop-daemon", "--config", daemonConfig, "--runtime-dir", runtimeDir).Run()
	})
	probe := http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(60 * time.Second); ; {
		res, err := probe.Get(gwURL)
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusUnauthorized {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote gateway did not become ready at %s", gwURL)
		}
		time.Sleep(100 * time.Millisecond)
	}

	tomlPath := filepath.Join(dir, "agent-team.toml")
	tomlBody := fmt.Sprintf(`database = %q
max_active = 4
mcp_listen = %q
mcp_url = %q

[profiles.remote]
description = "Remote gateway member"
bridge = %q
remote_url = %q
token_env = %q
permission = "full_access"
start_timeout_seconds = 90
`, filepath.Join(dir, "team-remote.sqlite3"), mcpAddr, mcpURL, bridge, gwURL, tokenEnv)
	if err := os.WriteFile(tomlPath, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(tomlPath)
	if err != nil {
		t.Fatalf("config.Load remote: %v", err)
	}
	st, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	tm, err := st.CreateTeam(ctx, "remote-native", "RemoteNative", "Collaborate over HTTP MCP", []store.NewMember{
		{Name: "A", Profile: "remote"},
		{Name: "B", Profile: "remote"},
	})
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	s := service.New(cfg, st, nil, slog.New(slog.NewTextHandler(logs, nil)))
	s.Tick, s.Poll = 50*time.Millisecond, 50*time.Millisecond
	stop, stopNow := context.WithCancel(ctx)
	halt, haltNow := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = s.Serve(stop, halt); close(done) }()
	t.Cleanup(func() { stopNow(); haltNow(); <-done })

	req, _, err := st.Enqueue(ctx, store.EnqueueRequest{
		Input: testfixture.Peer(tm.ID), TeamID: tm.ID, Member: "A", Text: "native-remote-handoff", RequestKey: "remote-1", Access: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	var task team.Task
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		task, err = st.Task(ctx, req.ID)
		if err == nil && task.Status != team.StatusRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for remote task; status=%s logs:\n%s", task.Status, logs.String())
		}
	}
	if task.Status != team.StatusCompleted || task.Answer == nil {
		t.Fatalf("remote task = %s, answer=%+v, blocked=%+v\nlogs:\n%s", task.Status, task.Answer, task.Blocked, logs.String())
	}
	answer, err := st.Output(ctx, task.Answer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if answer != "Remote verified: "+final {
		t.Fatalf("remote answer = %q, want %q", answer, "Remote verified: "+final)
	}

	// Remote writes require an explicit grant, resolved only on the gateway.
	root, err := st.Collaborate(ctx, tm.ID, "", "remote-files", store.CollaborationRequest{
		Body: "gateway-files", MemberIDs: []string{req.MemberID}, Prepared: map[string]store.Prepared{req.MemberID: {Work: acp.Resolution{RoleGrant: &team.Grant{MemberID: req.MemberID, WriteFiles: []string{"reports/result.txt"}, ExtraTools: []string{"task_note"}}}}},
	}, cfg.GrantKey)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		task, err = st.Task(ctx, root)
		if err != nil || task.Status != team.StatusRunning || time.Now().After(deadline) {
			break
		}
	}
	if err != nil || task.Status != team.StatusCompleted || task.Policy.Access != "review" {
		t.Fatalf("gateway file task = %+v, %v\n%s", task, err, logs.String())
	}
	if data, err := os.ReadFile(filepath.Join(ws, "reports", "result.txt")); err != nil || string(data) != "edited" {
		t.Fatalf("gateway workspace result = %q, %v\n%s", data, err, logs.String())
	}
	events, err := st.Events(ctx, tm.ID, root, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var approved []string
	for _, event := range events {
		if event.Kind == "auto_approved" {
			approved = append(approved, event.Status)
		}
	}
	owner, err := st.Job(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	want := "write_file,edit_file,task_note"
	if owner.ToolMode != "team_tools" {
		t.Fatalf("mode %s", owner.ToolMode)
	}
	if strings.Join(approved, ",") != want {
		t.Fatalf("gateway approvals = %v", approved)
	}
	t.Logf("gateway approval mode %s, audited calls %v", owner.ToolMode, approved)
}
