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
	session, runtime = s.secretRefreshApproval(session, runtime, true)
	s.setApproval(session, runtime, "ask")
	allowed := s.writeTurn(session, runtime, "exact.txt", "allow_workspace", "", false, false)
	s.waku.rpc(obj{"type": "closeSession"}, session, runtime)
	session = uuid()
	runtime, _ = s.startApproval(session, nil)
	s.setApproval(session, runtime, "ask")
	s.writeTurn(session, runtime, "exact.txt", "", allowed, false, false)
	s.writeTurn(session, runtime, "other.txt", "reject_once", "", false, false)
	s.waku.deerflow("manage", obj{"operation": "permissions.remembered.clear"})
	s.writeTurn(session, runtime, "exact.txt", "reject_once", allowed, false, false)
	s.waku.rpc(obj{"type": "closeSession"}, session, runtime)
}

// Use only the disposable smoke package's vault. No credential values need
// to cross the model, UI, or test boundary.
func (s *smoke) secretRefreshApproval(session, runtime string, restart bool) (string, string) {
	run := func(script, env, decision, expected string) {
		args := obj{"script": script, "secret_out": true}
		if env != "" {
			args["secrets"] = obj{env: "SMOKE_TOKEN"}
		}
		marker, call := s.fake.plan("execute", args)
		start, prompts := s.fake.count(), 0
		s.prompt(session, runtime, marker+": run the isolated fixture")
		finished := object(s.waku.event(runtime, "turnFinished", nil, func(p obj) {
			prompts++
			need(prompts == 1 && decision != "", "unexpected second approval for matching bindings")
			offered, sessionOnly := false, false
			for _, entry := range array(p["options"]) {
				option := object(entry)
				need(option["id"] != "allow_always" && option["id"] != "allow_workspace", "unrestricted write-back offered")
				sessionOnly = sessionOnly || option["id"] == "allow_secret_refresh" && option["allow"] == true
				offered = offered || option["id"] == "allow_workspace_secret_refresh" && option["allow"] == true
			}
			need(offered == (env != "") && sessionOnly == offered, "wrong refresh scope for command, session=%v workspace=%v", sessionOnly, offered)
			s.respond(session, runtime, p, decision)
		}))
		need(finished["success"] == true && (prompts == 1) == (decision != ""), "refresh prompt count=%d", prompts)
		result := toolResult(s.fake.since(start), call)
		need(result != nil && strings.Contains(messageText(result), expected), "unexpected command result for %s", expected)
	}
	run(`[IO.File]::WriteAllText((Join-Path $env:DEERFLOW_SECRET_OUT 'SMOKE_TOKEN'), [guid]::NewGuid().ToString())`, "", "allow_once", "created")
	run(`Write-Output 'first-command'`, "APP_KEY", "allow_workspace_secret_refresh", "first-command")
	run(`Write-Output 'second-command'`, "APP_KEY", "", "second-command")
	if restart {
		s.waku.rpc(obj{"type": "closeSession"}, session, runtime)
		session = uuid()
		runtime, _ = s.startApproval(session, nil)
		run(`Write-Output 'another-chat'`, "APP_KEY", "", "another-chat")
		s.waku.rpc(obj{"type": "closeSession"}, session, runtime)
		s.waku.deerflow("stop")
		need(s.waku.deerflow("status")["running"] != true, "test daemon did not stop")
		s.waku.deerflow("start")
		s.settled()
		session = uuid()
		runtime, _ = s.startApproval(session, nil)
		run(`Write-Output 'after-restart'`, "APP_KEY", "", "after-restart")
		s.log("Full Access workspace permission survives new chats and a daemon restart", obj{"sessions": 3, "matching_commands": 4, "matching_prompts": 1})
	}
	run(`Write-Output 'different-binding'`, "OTHER_KEY", "reject_once", "denied")
	rules := array(s.waku.deerflow("manage", obj{"operation": "permissions.remembered.list"})["rules"])
	need(len(rules) == 1 && object(rules[0])["scope"] == "secret_refresh" && strings.EqualFold(str(object(rules[0])["workspace"]), s.workspace), "missing remembered workspace refresh grant")
	removed := s.waku.deerflow("manage", obj{"operation": "permissions.remembered.delete", "id": object(rules[0])["id"]})
	need(removed["removed"] == true, "failed to revoke remembered grant")
	run(`Write-Output 'after-revoke'`, "APP_KEY", "reject_once", "denied")
	s.log("Full Access bound secret refresh, changed script, different bindings and revocation", obj{"matching_prompts": 1})
	return session, runtime
}
