package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSmokeADKToolResultEnvelope(t *testing.T) {
	text := `{"written":true}`
	wrapped := string(jsonBytes(obj{"result": text}))
	m := obj{"role": "tool", "tool_call_id": "call", "content": wrapped}
	if messageText(m) != wrapped {
		t.Fatal("model wire content changed")
	}
	if adkToolText(m, "result") != text {
		t.Fatal("ADK receipt did not preserve the exact tool result")
	}
	failure := obj{"role": "tool", "tool_call_id": "failure", "content": `{"error":"missing fixture"}`}
	if adkToolText(failure, "error") != "missing fixture" || safe(func() { adkToolText(m, "error") }) == nil {
		t.Fatal("ADK failed receipt must be distinct from a successful result")
	}
	for _, invalid := range []obj{
		failure,
		{"role": "user", "tool_call_id": "call", "content": wrapped},
		{"role": "tool", "content": wrapped},
		{"role": "tool", "tool_call_id": "call", "content": text},
		{"role": "tool", "tool_call_id": "call", "content": `{"result":true}`},
		{"role": "tool", "tool_call_id": "call", "content": `{"result":"ok","error":"failed"}`},
	} {
		if safe(func() { adkToolText(invalid, "result") }) == nil {
			t.Errorf("invalid model tool receipt accepted: %v", invalid)
		}
	}
}

func TestSmokeMissingFileRequiresBoundReadError(t *testing.T) {
	const id, name = "missing-call", "missing-fixture.txt"
	_, err := os.OpenInRoot(t.TempDir(), name)
	if !os.IsNotExist(err) {
		t.Fatalf("unexpected test read error: %v", err)
	}
	fixture := func() []obj {
		call := obj{"type": "function", "id": id, "function": obj{"name": "read_file", "arguments": string(jsonBytes(obj{"path": name}))}}
		request := obj{"role": "assistant", "tool_calls": []any{call}}
		response := obj{"role": "tool", "tool_call_id": id, "content": string(jsonBytes(obj{"error": err.Error()}))}
		return []obj{{"messages": []any{request, response}}}
	}
	requireMissingRead(fixture(), id, name)
	for _, mode := range []string{"tool", "call", "response", "argument", "path", "category", "envelope", "batch", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			requests := fixture()
			messages := array(requests[0]["messages"])
			call := object(array(object(messages[0])["tool_calls"])[0])
			function := object(call["function"])
			response := object(messages[1])
			switch mode {
			case "tool":
				function["name"] = "other"
			case "call":
				call["id"] = "other"
			case "response":
				response["tool_call_id"] = "other"
			case "argument":
				function["arguments"] = `{"path":"other"}`
			case "path":
				response["content"] = string(jsonBytes(obj{"error": strings.ReplaceAll(err.Error(), name, "other")}))
			case "category":
				response["content"] = string(jsonBytes(obj{"error": "read_file " + name + ": permission denied"}))
			case "envelope":
				response["content"] = string(jsonBytes(obj{"result": err.Error()}))
			case "batch":
				requests = []obj{{"messages": messages[:1]}, {"messages": messages[1:]}}
			case "duplicate":
				requests = append(requests, fixture()...)
			}
			if safe(func() { requireMissingRead(requests, id, name) }) == nil {
				t.Fatalf("invalid %s receipt accepted", mode)
			}
		})
	}
}

func TestSmokeStructuredHostToolReceipts(t *testing.T) {
	for name, body := range map[string]string{
		"read_file":       `{"content":"fixture","version":"v1"}`,
		"write_file":      `{"written":true}`,
		"execute":         `{"state":"completed","stdout":{"text":"fixture"}}`,
		"skill_run":       `{"execution_checked":false}`,
		"schedule_manage": `{"spec":{"id":"fixture"}}`,
	} {
		m := obj{"role": "tool", "tool_call_id": "fixture", "content": body}
		if got := hostToolResult(m, name); got != body {
			t.Errorf("changed %s result %q", name, got)
		}
	}
	for _, bad := range []obj{
		{"role": "user", "tool_call_id": "call", "content": `{"written":true}`},
		{"role": "tool", "content": `{"written":true}`},
		{"role": "tool", "tool_call_id": "call", "content": `{"written":false}`},
		{"role": "tool", "tool_call_id": "call", "content": `{"written":true,"error":"failed"}`},
		{"role": "tool", "tool_call_id": "call", "content": `{"written":true,"result":"ok"}`},
		{"role": "tool", "tool_call_id": "call", "content": `{"content":"fixture"}`},
	} {
		if safe(func() { hostToolResult(bad, "write_file") }) == nil {
			t.Fatalf("invalid write receipt accepted: %v", bad)
		}
	}
}

func TestBudgetReadOnlyAllowsBackgroundExtraction(t *testing.T) {
	const memory = "Extract only durable facts from the real user's accepted message."
	const skill = "Extract reusable procedural experiences from this one host-defined task episode."
	for _, tc := range []struct {
		name, role, instruction string
		tools                   []any
		want                    bool
	}{
		{"memory", "system", memory, nil, true},
		{"skill", "system", skill, nil, true},
		{"chat", "system", "You are DeerFlow.", nil, false},
		{"quoted instruction", "user", skill, nil, false},
		{"tool-enabled turn", "system", memory, []any{obj{"type": "function"}}, false},
	} {
		request := obj{"messages": []any{obj{"role": tc.role, "content": tc.instruction}, obj{"role": "user", "content": "{}"}}, "tools": tc.tools}
		if got := isBackgroundExtraction(request); got != tc.want {
			t.Errorf("%s: background extraction = %t, want %t", tc.name, got, tc.want)
		}
	}
	if isBackgroundExtraction(obj{}) {
		t.Error("an unknown model request must fail the budget check")
	}
}

func TestFakeModelUsesActualToolResultAndCredentialRoute(t *testing.T) {
	f := newFakeModel("", "fixture-only")
	defer f.server.Close()
	marker, id := f.plan("write_file", obj{"path": "test.txt", "content": "synthetic"})
	body := obj{"model": "fixture", "messages": []any{obj{"role": "user", "content": marker}}, "tools": []any{obj{"type": "function", "function": obj{"name": "write_file"}}}}
	request := func(key string) (int, obj) {
		req, e := http.NewRequest("POST", f.server.URL+"/v1/chat/completions", bytes.NewReader(jsonBytes(body)))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		res, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		var result obj
		if res.StatusCode == 200 {
			if e = json.NewDecoder(res.Body).Decode(&result); e != nil {
				t.Fatal(e)
			}
		}
		return res.StatusCode, result
	}
	if status, _ := request("wrong"); status != 401 {
		t.Fatalf("wrong credential: %d", status)
	}
	_, result := request("fixture-only")
	msg := object(object(array(result["choices"])[0])["message"])
	if object(array(msg["tool_calls"])[0])["id"] != id {
		t.Fatal("planned call missing")
	}
	body["messages"] = append(array(body["messages"]), msg, obj{"role": "tool", "tool_call_id": id, "content": "Denied by user"})
	_, result = request("fixture-only")
	choice := object(array(result["choices"])[0])
	if choice["finish_reason"] != "stop" || object(choice["message"])["content"] != reply {
		t.Fatal("denied tool result reissued")
	}
	if f.count() != 2 {
		t.Fatal("unauthorized request should not be recorded")
	}
}

func TestMCPFixtureRejectsMissingCredentialAndWritesAfterAuthorization(t *testing.T) {
	effect := filepath.Join(t.TempDir(), "effect.txt")
	t.Setenv("ACP_MCP_EFFECT", effect)
	t.Setenv("ACP_MCP_SECRET", "")
	input := obj{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": obj{"name": "record", "arguments": obj{"value": "isolated fixture"}}}
	var out bytes.Buffer
	if err := serveMCP(bytes.NewReader(append(jsonBytes(input), '\n')), &out); err != nil {
		t.Fatal(err)
	}
	if exists(effect) || !strings.Contains(out.String(), `"isError":true`) {
		t.Fatal("unauthorized fixture produced an effect")
	}
	t.Setenv("ACP_MCP_SECRET", "fixture-only-secret")
	out.Reset()
	if err := serveMCP(bytes.NewReader(append(jsonBytes(input), '\n')), &out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(effect)
	if err != nil || string(data) != "isolated fixture" || strings.Contains(out.String(), "fixture-only-secret") {
		t.Fatalf("authorized fixture: %q %v", data, err)
	}
}

func TestFakeModelStreamAndMemoryExtraction(t *testing.T) {
	f := newFakeModel("", "")
	defer f.server.Close()
	body := obj{"stream": true, "messages": []any{obj{"role": "system", "content": "Extract only durable facts"}}}
	r, e := http.Post(f.server.URL+"/v1/chat/completions", "application/json", bytes.NewReader(jsonBytes(body)))
	if e != nil {
		t.Fatal(e)
	}
	defer r.Body.Close()
	b, e := io.ReadAll(r.Body)
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Contains(b, []byte(`\"facts\":[]`)) || !bytes.Contains(b, []byte("data: [DONE]")) {
		t.Fatalf("invalid extraction stream %s", b)
	}
}

func TestImmutableCopyRejectsLinkedInputs(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	if err := os.WriteFile(source, []byte("input"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(source, link); err != nil {
		t.Skipf("symlink privilege unavailable: %v", err)
	}
	if err := safe(func() { copyFile(link, filepath.Join(dir, "copied")) }); err == nil {
		t.Fatal("linked input accepted")
	}
}
