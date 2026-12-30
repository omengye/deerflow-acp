package main

import (
	"path/filepath"
	"strings"
	"time"
)

// A child waiting for an explicit file approval cannot finish early and
// accidentally make a blocking parent look like a successful handoff.
func (s *smoke) botBackground() {
	w := s.waku
	home := w.deerflow("manage-envelope", obj{"operation": "personal.home.get"})
	need(home["ok"] == true, "missing Bot home")
	bound := w.deerflow("manage-envelope", obj{"operation": "personal.topic.new", "cwd": s.workspace, "approval_mode": "ask", "expected_instance_id": object(home["runtime"])["instance_id"], "expected_revision": object(home["data"])["revision"]})
	need(bound["ok"] == true, "Bot creation failed")
	session, runtime := uuid(), uuid()
	need(w.rpc(obj{"type": "start", "options": s.options("ask", "smoke-local", obj{"provider": "deerFlow", "sessionId": object(bound["data"])["main_session_id"]})}, session, runtime)["type"] == "started", "Bot runtime did not start")
	native := str(object(w.event(runtime, "connected", nil, nil))["sessionId"])
	ready := object(w.event(runtime, "deerflowTasks", nil, nil))
	need(native != "" && ready["sessionId"] == native && ready["kind"] == "ready", "Bot task connection mismatch")
	need(object(bound["data"])["main_session_id"] == native, "Bot native ID changed")
	name := "bot-" + uuid() + ".txt"
	path := filepath.Join(s.workspace, name)
	child, _ := s.fake.plan("write_file", obj{"path": name, "content": "approved child"})
	parent, call := s.fake.plan("background_agent", obj{"description": "Bot approval test", "instruction": child + ": Write the isolated file."})
	events := []obj{}
	start := s.fake.count()
	firstPrompt := time.Now().Unix()
	s.prompt(session, runtime, parent+": Delegate to background_agent. Return the task ID and end this turn without waiting.")
	done := w.event(runtime, "turnFinished", &events, func(p obj) { s.respond(session, runtime, p, "allow_once") })
	need(object(done)["success"] == true, "Bot dispatch did not end its turn")
	need(toolResult(s.fake.since(start), call) != nil, "background_agent was not dispatched")
	task := func(action obj) obj {
		return object(w.task(session, runtime, ready, action, nil)["data"])
	}
	waitFor := func(state string) obj {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			page := task(obj{"kind": "list", "limit": 40})
			for _, v := range array(page["nodes"]) {
				n := object(v)
				if n["originToolCallId"] == call && n["status"] == state {
					need(n["rootSessionId"] == native && n["depth"] == float64(1) && n["mode"] == "background", "wrong Bot task owner")
					return n
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		panic("Bot child did not reach " + state)
	}
	node := waitFor("waiting_input")
	id := str(node["taskId"])
	receipt := false
	for _, e := range events {
		if e["kind"] == "richActivity" {
			item := object(e["payload"])
			receipt = receipt || item["source_id"] == call && item["complete"] == true && strings.Contains(str(item["output"]), id)
		}
	}
	need(id != "" && receipt && !exists(path), "Bot dispatch missing receipt or child wrote before approval")
	question := "Answer this independent question while the child waits."
	start = s.fake.count()
	events = nil
	s.prompt(session, runtime, question)
	second := object(w.event(runtime, "turnFinished", &events, func(obj) { panic("child permission leaked into foreground") }))
	need(second["success"] == true && !exists(path), "second foreground turn blocked or implicitly approved child")
	history(s.fake.since(start), question, true)
	var answer strings.Builder
	for _, e := range events {
		if e["kind"] == "textDelta" {
			answer.WriteString(str(e["payload"]))
		}
	}
	need(strings.Contains(answer.String(), reply), "Bot did not return the second answer while the child waited")
	// A visible foreground approval must not dismiss the independent child.
	overview := func(foreground, background int) obj {
		view := w.deerflow("manage-envelope", obj{"operation": "personal.today", "expected_instance_id": object(home["runtime"])["instance_id"], "expected_revision": object(bound["data"])["revision"]})
		data := object(view["data"])
		need(view["ok"] == true && data["partial"] == false, "incomplete Bot overview")
		count := map[string]int{}
		for _, raw := range array(data["items"]) {
			row := object(raw)
			if row["source_session_id"] == native && row["group"] == "attention" && row["status"] == "approval" {
				count[str(row["kind"])]++
			}
		}
		need(count["foreground"] == foreground && count["background"] == background, "unexpected pending approvals: %v", count)
		return data
	}
	childKey := str(overview(0, 1)["reminder_key"])
	need(childKey != "", "missing child reminder")
	front := "foreground-" + uuid() + ".txt"
	marker, _ := s.fake.plan("write_file", obj{"path": front, "content": "must not be written"})
	s.prompt(session, runtime, marker+": Attempt this isolated foreground write.")
	seen := false
	result := object(w.event(runtime, "turnFinished", nil, func(p obj) {
		need(!seen, "duplicate foreground approval")
		seen = true
		mixed := overview(1, 1)
		need(str(mixed["other_reminder_key"]) == childKey && str(mixed["reminder_key"]) != childKey, "foreground approval changed the child reminder identity")
		s.respond(session, runtime, p, "reject_once")
	}))
	need(seen && result["success"] == true && !exists(filepath.Join(s.workspace, front)), "failed to reject foreground write")
	need(str(overview(0, 1)["reminder_key"]) == childKey, "resolved foreground approval lingered")
	detail := task(obj{"kind": "backgroundGet", "taskId": id})
	interaction := object(detail["interaction"])
	inputs := array(interaction["waitingInputs"])
	need(detail["status"] == "waiting_input" && len(inputs) == 1, "child no longer awaiting the original approval")
	intent := object(inputs[0])
	need(intent["toolName"] == "write_file", "unexpected child operation")
	task(obj{"kind": "approve", "taskId": id, "interactionId": interaction["id"], "taskVersion": interaction["taskVersion"], "decisions": []any{obj{"intentId": intent["id"], "version": intent["version"], "decision": "allow_once"}}})
	final := waitFor("completed")
	need(final["taskId"] == id && final["rootId"] == node["rootId"] && read(path) == "approved child", "Bot result no longer belongs to dispatch")

	overview(0, 0)
	s.log("Bot foreground resolution preserves independent child approval and clears resolved requests", obj{})
	w.rpc(obj{"type": "closeSession"}, session, runtime)
	s.log("Bot dispatch releases foreground before independent child approval", obj{"second_turn": true, "same_task": true})

	// Import via the packaged bridge, including its replay reset before the first chunk.
	lastReply := time.Now().Unix()
	cursor := obj{"provider": "deerFlow", "sessionId": native}
	replayed := object(w.rpc(obj{"type": "loadProviderSession", "cursor": cursor, "cwd": s.workspace})["history"])
	turns := array(replayed["turns"])
	need(len(turns) == 3, "expected three Bot turns after import, got %d", len(turns))
	for i, raw := range turns {
		turn := object(raw)
		started, _ := turn["started_at"].(float64)
		completed, _ := turn["completed_at"].(float64)
		need(started >= float64(firstPrompt) && completed >= started && completed <= float64(lastReply), "invalid Bot replay times at turn %d: %v to %v", i+1, started, completed)
	}
	s.log("Bot replay preserves foreground turn times across tool calls", obj{"turns": len(turns)})
}
