package harness

import (
	"encoding/json"
	"testing"
)

func TestRememberedOperationOnlyUsesFixedLabels(t *testing.T) {
	for _, tc := range []struct{ args, want string }{
		{`{"executable":"C:\\Program Files\\Git\\git.exe","args":["status","-s"]}`, "git_status"},
		{`{"command":"git diff --stat"}`, "git_diff_stat"},
		{`{"script":"git log --oneline"}`, "git_log"},
		{`{"executable":"go","args":["test","./..."]}`, "go_test"},
		{`{"command":"git diff -- private.txt"}`, "git_diff"},
		{`{"command":"git status && echo private"}`, ""},
		{`{"script":"git status\necho private"}`, ""},
		{`{"executable":"git","args":["status --short"]}`, ""},
		{`{"executable":"git","args":["status"],"command":"git log"}`, ""},
		{`{"executable":"private","args":["status"]}`, ""},
		{`{"executable":"git","args":["status"],"args":["diff"]}`, ""},
		{`{"command":"custom private"}`, ""},
	} {
		req := PermissionRequest{TrustedBuiltin: true, ToolName: "execute", Arguments: json.RawMessage(tc.args)}
		if got := RememberedOperation(req); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.args, got, tc.want)
		}
		req.MCPServer = "external"
		if RememberedOperation(req) != "" {
			t.Error("MCP call classified as built-in")
		}
	}
}
