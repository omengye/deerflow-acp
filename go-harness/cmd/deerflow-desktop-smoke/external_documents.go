package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Exercise the packaged daemon and Bridge against an isolated sibling of
// the workspace. No optional extra directory is attached to either session.
func (s *smoke) externalDocuments() {
	dir := filepath.Join(s.root, "external documents")
	need(!below(dir, s.workspace), "document fixture must be outside the session workspace")
	must(os.Mkdir(dir, 0700))
	input := filepath.Join(dir, "report.txt")
	sensitive := filepath.Join(dir, ".env.test")
	const content = "external-document-marker"
	for _, path := range []string{input, sensitive} {
		must(os.WriteFile(path, []byte(content), 0600))
	}
	session := uuid()
	runtime, _ := s.startApproval(session, nil)
	invoke := func(name string, args obj, decision, want string) {
		marker, id := s.fake.plan(name, args)
		start, prompts := s.fake.count(), 0
		s.prompt(session, runtime, marker+": exercise the temporary document")
		end := object(s.waku.event(runtime, "turnFinished", nil, func(p obj) {
			prompts++
			need(prompts == 1 && decision != "", "unexpected approval for %s", name)
			s.respond(session, runtime, p, decision)
		}))
		need(end["success"] == true && (prompts == 1) == (decision != ""), "wrong approval count for %s: %d", name, prompts)
		result := toolResult(s.fake.since(start), id)
		need(result != nil && strings.Contains(hostToolResult(result, name), want), "missing external document result for %s", name)
	}
	readDoc := func(path, decision string) { invoke("read_file", obj{"path": path}, decision, content) }
	quote := func(path string) string { return "'" + strings.ReplaceAll(path, "'", "''") + "'" }
	for _, mode := range []string{"full_access", "auto", "ask"} {
		if mode != "full_access" {
			s.setApproval(session, runtime, mode)
		}
		decision := ""
		if mode == "ask" {
			decision = "allow_once"
		}
		readDoc(input, decision)
		written := filepath.Join(dir, mode+".txt")
		invoke("write_file", obj{"path": written, "content": content}, decision, `"written":true`)
		need(read(written) == content, "external document write failed")
		shellOutput := filepath.Join(dir, mode+"-command.txt")
		script := fmt.Sprintf("Get-Content -LiteralPath %s; Set-Content -LiteralPath %s -Value '%s'", quote(input), quote(shellOutput), content)
		invoke("execute", obj{"script": script}, decision, content)
		need(strings.TrimSpace(read(shellOutput)) == content, "PowerShell document write failed")
		if mode == "auto" {
			decision = "allow_once"
		}
		readDoc(sensitive, decision)
		invoke("execute", obj{"script": "Get-Content -LiteralPath " + quote(sensitive)}, decision, content)
		s.log("External document and sensitive file approval through file tools and PowerShell", obj{"mode": mode})
	}
	readDoc(input, "allow_workspace")
	s.waku.rpc(obj{"type": "closeSession"}, session, runtime)
	session = uuid()
	runtime, _ = s.startApproval(session, nil)
	s.setApproval(session, runtime, "ask")
	readDoc(input, "")
	readDoc(sensitive, "allow_once")
	s.checkDeniedCommandContinuation(session, runtime)
	s.waku.rpc(obj{"type": "closeSession"}, session, runtime)
	s.log("Remembered external read is reusable across sessions only for the same request", obj{})
}

func (s *smoke) checkDeniedCommandContinuation(session, runtime string) {
	// All inputs are local. Approve each request, including the relative
	// escape that the document check must still block before dispatch.
	blocked, first := s.fake.plan("execute", obj{"script": `Get-Content -LiteralPath '../outside.txt'`})
	headers, second := s.fake.plan("execute", obj{"script": `Write-Output 'HTTP/2 200' | Select-String 'HTTP/|location:|content-type'`})
	media, third := s.fake.plan("execute", obj{"script": `Write-Output 'Stream #0: fixture' | Select-String 'Duration|Stream #0:|frame=|Error'`})
	start, approvals := s.fake.count(), 0
	s.prompt(session, runtime, strings.Join([]string{blocked, headers, media}, " "))
	end := object(s.waku.event(runtime, "turnFinished", nil, func(p obj) {
		approvals++
		need(approvals <= 3, "replayed a settled approval")
		s.respond(session, runtime, p, "allow_once")
	}))
	need(end["success"] == true && approvals == 3, "interrupted after host denial: %v approvals=%d", end, approvals)
	requests := s.fake.since(start)
	for id, expected := range map[string]string{first: "permission denied", second: "HTTP/2 200", third: "Stream #0: fixture"} {
		result := toolResult(requests, id)
		need(result != nil && strings.Contains(messageText(result), expected), "missing tool result %s after host denial", expected)
	}
	s.log("Blocked call and two approved PowerShell filters completed in one turn", obj{"approvals": approvals})
}
