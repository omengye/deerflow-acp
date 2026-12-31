package permissionreview

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestStrictReview(t *testing.T) {
	for _, invalid := range []string{
		`text`, `[]`, `[{"id":"1","decision":"allow","reason":"in_scope"}]`,
		`[{"id":"1","decision":"ALLOW","reason":"missing_evidence"}]`,
		`[{"id":"1","decision":"ALLOW","reason":"in_scope","other":"1"}]`,
		`[{"id":"1","decision":"DENY","decision":"ALLOW","reason":"in_scope"}]`,
		`[{"id":"1","decision":"ALLOW","reason":"in_scope"}] null`,
		`[{"id":"2","decision":"ALLOW","reason":"in_scope"}]`,
	} {
		if _, err := parse(invalid, 1); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
	got, err := parse(`[{"reason":"injection","decision":"DENY","id":"2"},{"id":"1","decision":"ALLOW","reason":"in_scope"}]`, 2)
	if err != nil || got[0].Decision != Allow || got[1].Decision != Deny {
		t.Fatal(got, err)
	}
	for _, fenced := range []string{
		"```json\n[{\"id\":\"1\",\"decision\":\"ALLOW\",\"reason\":\"in_scope\"}]\n```",
		"```\n[{\"id\":\"1\",\"decision\":\"ALLOW\",\"reason\":\"in_scope\"}]\n```",
		"  ```JSON\r\n[{\"id\":\"1\",\"decision\":\"ALLOW\",\"reason\":\"in_scope\"}]\r\n```  ",
	} {
		got, err := parse(fenced, 1)
		if err != nil || got[0].Decision != Allow || got[0].Reason != "in_scope" {
			t.Fatalf("rejected valid fenced JSON %q: %v %+v", fenced, err, got)
		}
	}
	for _, badFence := range []string{
		"```json\n[{\"id\":\"1\",\"decision\":\"ALLOW\",\"reason\":\"in_scope\"}]\n``` trailing",
		"```json extra prose\n[{\"id\":\"1\",\"decision\":\"ALLOW\",\"reason\":\"in_scope\"}]\n```",
		"```json\n[{\"id\":\"1\",\"decision\":\"ALLOW\",\"reason\":\"in_scope\"}]```",
		"Here is the answer:\n```json\n[{\"id\":\"1\",\"decision\":\"ALLOW\",\"reason\":\"in_scope\"}]\n```",
	} {
		if _, err := parse(badFence, 1); err == nil {
			t.Errorf("accepted invalid fenced response %q", badFence)
		}
	}
}

func TestReviewerDetailCodesAndBenignSensitiveValues(t *testing.T) {
	if MaxBytes != 128<<10 {
		t.Fatalf("MaxBytes = %d, want %d", MaxBytes, 128<<10)
	}
	for _, okJSON := range []string{
		`{"pattern":"token"}`,
		`{"query":"cookie"}`,
		`{"pattern":"secret"}`,
		`{"script":"if token == None:\n  pass"}`,
		`{"script":"token: str = \"\""}`,
		`{"script":"token = item.get('token')\nauth = headers['authorization']"}`,
	} {
		if Sensitive([]byte(okJSON)) {
			t.Errorf("benign input falsely flagged sensitive: %s", okJSON)
		}
	}
	for _, badJSON := range []string{
		`{"password":"private"}`,
		`{"my_token":"private"}`,
		`{"script":"$password='fixture-only'"}`,
		`{"script":"token = \"real-secret-value\""}`,
		`{"script":"os.environ['API_KEY']"}`,
	} {
		if !Sensitive([]byte(badJSON)) {
			t.Errorf("sensitive input missed: %s", badJSON)
		}
	}
	ev := Evidence{Goal: "Check cache", Operations: []Operation{{Tool: "execute", Arguments: json.RawMessage(`{"script":"echo ok"}`)}}}
	if v, _, called := (*Reviewer)(nil).Review(t.Context(), ev); called || v[0].Reason != "unavailable" || v[0].Detail != "reviewer_unconfigured" {
		t.Fatalf("nil reviewer: %+v", v)
	}
	r := Reviewer{Generate: func(context.Context, []byte) (string, harness.Usage, error) {
		return "", harness.Usage{}, ErrReviewTruncated
	}}
	if v, _, called := r.Review(t.Context(), ev); !called || v[0].Reason != "unavailable" || v[0].Detail != "finish_reason_length" {
		t.Fatalf("truncated review: %+v", v)
	}
	r.Generate = func(context.Context, []byte) (string, harness.Usage, error) {
		return "", harness.Usage{}, ErrReviewIncomplete
	}
	if v, _, called := r.Review(t.Context(), ev); !called || v[0].Reason != "unavailable" || v[0].Detail != "incomplete_response" {
		t.Fatalf("incomplete review: %+v", v)
	}
	r.Generate = func(context.Context, []byte) (string, harness.Usage, error) {
		return "not json", harness.Usage{}, nil
	}
	if v, _, called := r.Review(t.Context(), ev); !called || v[0].Reason != "invalid_response" || v[0].Detail != "invalid_json" {
		t.Fatalf("invalid json: %+v", v)
	}
	if v, _, called := r.Review(t.Context(), Evidence{Goal: strings.Repeat("a", MaxBytes), Operations: ev.Operations}); called || v[0].Reason != "incomplete_or_sensitive" || v[0].Detail != "payload_too_large" {
		t.Fatalf("oversized payload: %+v", v)
	}
	if v, _, called := r.Review(t.Context(), Evidence{Goal: "my token=private", Operations: ev.Operations}); called || v[0].Reason != "incomplete_or_sensitive" || v[0].Detail != "payload_sensitive" {
		t.Fatalf("sensitive payload: %+v", v)
	}
}

func TestReadVersionRequiresAllOriginalBytes(t *testing.T) {
	const body = "Write-Output 'ok'\r\n"
	version := Digest(body)
	for _, tc := range []struct {
		name   string
		fields map[string]any
		want   string
	}{
		{"complete", nil, version},
		{"truncated", map[string]any{"truncated": true}, ""},
		{"offset", map[string]any{"offset": 1}, ""},
		{"more_pages", map[string]any{"next_offset": 20}, ""},
		{"masked", map[string]any{"content": "[REDACTED]"}, ""},
		{"no_version", map[string]any{"version": ""}, ""},
		{"oversized", map[string]any{"content": strings.Repeat("x", 24577), "version": Digest(strings.Repeat("x", 24577))}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := map[string]any{"version": version, "content": body}
			for k, v := range tc.fields {
				read[k] = v
			}
			b, err := json.Marshal(read)
			if err != nil {
				t.Fatal(err)
			}
			result := []harness.Content{{Type: "text", Text: string(b)}}
			if v := ReadVersion(result); v != tc.want {
				t.Fatalf("got version %q, want %q", v, tc.want)
			}
		})
	}
}

func TestScriptEvidenceBoundToExactTaskWrites(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "step1.mjs")
	uri := filepath.ToSlash(file)
	if !strings.HasPrefix(uri, "/") {
		uri = "/" + uri
	}
	script := `await page.goto("https://example.test"); await page.snapshot()`
	if err := os.WriteFile(file, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	name := (&url.URL{Scheme: "file", Path: uri}).String()
	cmd := `$exe = Join-Path $env:LOCALAPPDATA 'ego-browser.exe'; & $exe nodejs -e "await import('` + name + `')"`
	raw, _ := json.Marshal(map[string]string{"script": cmd})
	p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: raw}
	x := harness.Session{CWD: dir, ApprovalMode: "auto"}
	if !Eligible(x, "", p, "") {
		t.Fatalf("expected independent review, risk=%s", harness.ToolRisk(p, dir, ""))
	}
	if _, ok := OperationFor(x, p, nil); ok {
		t.Fatal("read a file not generated by this task")
	}
	writes := map[string]string{"step1.mjs": Digest(script)}
	if op, ok := OperationFor(x, p, writes); !ok || op.Scripts["step1.mjs"] != script {
		t.Fatalf("missing script: %+v", op)
	}
	if err := os.WriteFile(file, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := OperationFor(x, p, writes); ok {
		t.Fatal("stale script was accepted")
	}
	if _, ok := Relative(dir, "../step1.mjs"); ok {
		t.Fatal("accepted traversal")
	}
}

func TestNeverReviewCredentialsOrForcedPrompts(t *testing.T) {
	x := harness.Session{CWD: t.TempDir(), ApprovalMode: "auto"}
	p := harness.PermissionRequest{ToolName: "send", MCPServer: "example", MCPTool: "send", Arguments: json.RawMessage(`{"message":"hi"}`)}
	if !Eligible(x, "", p, "") {
		t.Fatal("unreviewed external operation")
	}
	for _, mode := range []string{"ask", "full_access"} {
		x.ApprovalMode = mode
		if Eligible(x, "", p, "") {
			t.Fatal(mode)
		}
	}
	x.ApprovalMode = "auto"
	if Eligible(x, "", p, "ask") || Eligible(x, "", p, "deny") {
		t.Fatal("bypassed rules")
	}
	p.RequiresHuman = true
	if Eligible(x, "", p, "") {
		t.Fatal("bypassed mandatory review")
	}
	p.RequiresHuman = false
	for _, raw := range []string{`{"password":"private"}`, `{"value":"Bearer secret"}`, `{"value":"\u0073k-12345678901234"}`, `{"path":".env.local"}`, `{"script":"Get-Content private.key"}`, `{"script":"Get-ChildItem -Include '*.key','*.p12'"}`} {
		p.Arguments = json.RawMessage(raw)
		if Eligible(x, "", p, "") {
			t.Fatalf("sensitive input %s", raw)
		}
	}
	if Sensitive([]byte(`{"script":"$_.Key -match 'DEMO'"}`)) || Sensitive([]byte(`{"script":"$entry.Key"}`)) {
		t.Fatal("PowerShell member access .Key misclassified as private key file")
	}
	for _, raw := range []string{`{"script":"Get-Content private.key"}`, `{"script":"Get-Content /etc/ssl/a.b.key"}`, `{"script":"Get-ChildItem -Include '*.key'"}`, `{"script":"cert.p12"}`, `{"script":"cert.pfx"}`, `{"script":"Get-Content ~/.ssh/id_ed25519"}`, `{"script":"Get-Content ~/.ssh/config"}`, `{"script":"Get-ChildItem ~/.ssh"}`, `{"script":"echo key >> ~/.ssh/known_hosts"}`, `{"script":"Set-Content ~/.ssh/known_hosts 'k'"}`} {
		if !Sensitive([]byte(raw)) {
			t.Fatalf("missed key/certificate/ssh access %s", raw)
		}
	}
	if Sensitive([]byte(`{"script":"ssh -o UserKnownHostsFile=C:\\Users\\demo\\.ssh\\known_hosts root@192.0.2.1 ls"}`)) {
		t.Fatal("read-only .ssh\\known_hosts wrongly flagged sensitive")
	}
	// File mutation tools targeting .ssh/known_hosts MUST remain ineligible.
	for _, tool := range []string{"write_file", "edit_file", "str_replace", "delete_path"} {
		mut := harness.PermissionRequest{ToolName: tool, TrustedBuiltin: true, Arguments: json.RawMessage(`{"path":"C:\\Users\\demo\\.ssh\\known_hosts"}`)}
		if Eligible(harness.Session{CWD: x.CWD, ApprovalMode: "auto", DesktopAuto: true}, "", mut, "") {
			t.Fatalf("%s targeting .ssh/known_hosts unexpectedly eligible", tool)
		}
	}
	// Desktop Auto workspace delete_path eligibility boundaries.
	deployDir := filepath.Join(x.CWD, ".blog-deploy")
	if err := os.MkdirAll(deployDir, 0700); err != nil {
		t.Fatal(err)
	}
	desktopSess := harness.Session{CWD: x.CWD, ApprovalMode: "auto", DesktopAuto: true}
	for _, path := range []string{".blog-deploy/up.py", ".blog-deploy/bf.git", "temp.log"} {
		delReq := harness.PermissionRequest{ToolName: "delete_path", TrustedBuiltin: true, Arguments: json.RawMessage(`{"path":"` + path + `","recursive":true}`)}
		if !Eligible(desktopSess, "", delReq, "") {
			t.Fatalf("desktop workspace delete_path %q unexpectedly ineligible", path)
		}
		if _, ok := OperationFor(desktopSess, delReq, nil); !ok {
			t.Fatalf("desktop workspace delete_path %q failed OperationFor", path)
		}
	}
	// Non-desktop, channel, background, root, outside, protected dirs MUST stay ineligible.
	nonDesktop := harness.Session{CWD: x.CWD, ApprovalMode: "auto", DesktopAuto: false}
	if Eligible(nonDesktop, "", harness.PermissionRequest{ToolName: "delete_path", TrustedBuiltin: true, Arguments: json.RawMessage(`{"path":".blog-deploy/up.py"}`)}, "") {
		t.Fatal("non-desktop delete_path unexpectedly eligible")
	}
	for _, badPath := range []string{".", "../outside.txt", ".git/HEAD", ".deerflow/outputs/a.txt", ".env", ".env.local", ".ssh/known_hosts"} {
		delReq := harness.PermissionRequest{ToolName: "delete_path", TrustedBuiltin: true, Arguments: json.RawMessage(`{"path":"` + badPath + `"}`)}
		if Eligible(desktopSess, "", delReq, "") {
			t.Fatalf("protected/escaping delete_path %q unexpectedly eligible", badPath)
		}
	}
	for _, goal := range []string{"my token=private", "", strings.Repeat("a", MaxBytes)} {
		r := Reviewer{Generate: func(context.Context, []byte) (string, harness.Usage, error) {
			t.Fatal("sensitive or incomplete evidence was sent")
			return "", harness.Usage{}, nil
		}}
		verdict, _, called := r.Review(t.Context(), Evidence{Goal: goal, Operations: []Operation{{Tool: "x"}}})
		if called || verdict[0].Decision != Ask {
			t.Fatal(verdict)
		}
	}
}

func TestOnlyStructuredTrustedBrowserToolsBypassReview(t *testing.T) {
	cwd := t.TempDir()
	for _, tool := range []string{"host_opencli", "web_fetch"} {
		p := harness.PermissionRequest{ToolName: tool, Arguments: json.RawMessage(`{"site":"docs","command":"submit"}`), TrustedBuiltin: true}
		if harness.ToolRisk(p, cwd, "") != harness.RiskLow || harness.ToolRisk(p, cwd, "ask") != harness.RiskHigh {
			t.Fatal(tool)
		}
		p.TrustedBuiltin, p.MCPServer, p.MCPTool = false, "remote", tool
		if harness.ToolRisk(p, cwd, "") != harness.RiskHigh {
			t.Fatal("untrusted browser alias")
		}
	}
}
