package main

import "strings"

func (s *smoke) runApprovals() {
	s.startWaku(uuid(), "waku-approvals")
	saved := s.configure(false)
	object(saved["memory"])["enabled"] = false
	s.waku.deerflow("save", saved)
	s.waku.deerflow("start")
	s.settled()
	session := uuid()
	runtime, _ := s.startApproval(session, nil)
	s.writeTurn(session, runtime, "full-access.txt", "", "", false, false)
	s.checkApprovalModes(session, runtime)
	s.waku.rpc(obj{"type": "closeSession"}, session, runtime)
	s.externalDocuments()
}

// Run only harmless fixture scripts against the isolated workspace and vault.
func (s *smoke) approvalCommand(session, runtime, script string, secret bool, decision, expected string) {
	args := obj{"script": script}
	if secret {
		args["secret_out"] = true
	}
	marker, call := s.fake.plan("execute", args)
	start, prompts := s.fake.count(), 0
	s.prompt(session, runtime, marker+": run the isolated fixture")
	finished := object(s.waku.event(runtime, "turnFinished", nil, func(p obj) {
		prompts++
		need(prompts == 1 && decision != "", "unexpected approval for %s", expected)
		s.respond(session, runtime, p, decision)
	}))
	need(finished["success"] == true && (prompts == 1) == (decision != ""), "wrong approval count: %d", prompts)
	result := toolResult(s.fake.since(start), call)
	need(result != nil && strings.Contains(messageText(result), expected), "missing fixture result %s", expected)
}

const rememberedScript = `Write-Output 'remember-me'`

func (s *smoke) checkApprovalModes(session, runtime string) {
	run := func(script string, secret bool, decision, expected string) {
		s.approvalCommand(session, runtime, script, secret, decision, expected)
	}
	run(`[IO.File]::WriteAllText((Join-Path $env:DEERFLOW_SECRET_OUT 'SMOKE_TOKEN'), [guid]::NewGuid().ToString())`, true, "", "created")
	s.setApproval(session, runtime, "auto")
	run(`Write-Output 'ordinary-command'`, false, "", "ordinary-command")
	s.writeTurn(session, runtime, "auto-write.txt", "", "", false, false)
	for i := 0; i < 2; i++ {
		run(`Write-Output 'sensitive-command'; $null = $env:DEERFLOW_SECRET_OUT`, false, "allow_once", "sensitive-command")
	}
	risk := `Write-Output 'remember-high'; $null = $env:DEERFLOW_SECRET_OUT`
	run(risk, false, "allow_always", "remember-high")
	run(risk, false, "", "remember-high")
	s.setApproval(session, runtime, "ask")
	for i := 0; i < 2; i++ {
		run(`Write-Output 'ordinary-command'`, false, "allow_once", "ordinary-command")
	}
	run(rememberedScript, false, "allow_workspace", "remember-me")
	run(rememberedScript, false, "", "remember-me")
	s.log("Full Access vault operation, Auto PowerShell, one-use confirmations and remembered Ask approvals", obj{})
}

// The management API revokes a durable Ask grant in an already connected session.
func (s *smoke) checkRestoredApproval(session, runtime string) {
	s.approvalCommand(session, runtime, rememberedScript, false, "", "remember-me")
	rules := array(s.waku.deerflow("manage", obj{"operation": "permissions.remembered.list"})["rules"])
	need(len(rules) == 1 && object(rules[0])["scope"] == "exact" && strings.EqualFold(str(object(rules[0])["workspace"]), s.workspace), "expected just the workspace approval after restart")
	removed := s.waku.deerflow("manage", obj{"operation": "permissions.remembered.delete", "id": object(rules[0])["id"]})
	need(removed["removed"] == true, "failed to revoke remembered grant")
	s.approvalCommand(session, runtime, rememberedScript, false, "allow_once", "remember-me")
	s.log("Ask workspace approval survives restart and revocation takes immediate effect", obj{})
}
