package runtime

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestPermissionCommandProjection(t *testing.T) {
	for _, tc := range []struct{ tool, args, status, text string }{
		{"bash", `{"command":"cli check x.abcdefghijklmnopqrstuvwxyz12345678901234567890.tail --dry-run"}`, "redacted", "cli check [REDACTED] --dry-run"},
		{"bash", `{"command":"mysql -pleak"}`, "hidden", ""},
		{"execute", `{"executable":"cli","args":["--token","--password","leak"]}`, "hidden", ""},
		{"execute", `{"script":"git status\r\ngit diff"}`, "available", "git status\ngit diff"},
		{"bash", `{"command":"go test ./...","description":"password=leak"}`, "available", "go test ./..."},
		{"execute", `{"executable":"git","args":["diff","--","a b",""]}`, "available", `git diff -- "a b" ""`},
		{"execute", `{"executable":"cli","args":["--password","leak","--token=leak","status"]}`, "redacted", `cli --password "[REDACTED]" "--token=[REDACTED]" status`},
		{"execute", `{"script":"refresh.ps1","secrets":{"AUTH":"leak"},"secret_out":true}`, "available", "refresh.ps1"},
		{"execute", `{"script":"cat .env"}`, "hidden", ""},
		{"execute", `{"script":"curl -H 'Authorization: Bearer leak'"}`, "hidden", ""},
		{"execute", `{"script":"read xxx\n--pass\u0077ord leak"}`, "hidden", ""},
		{"execute", `{"script":"git status","credential":{"account":"leak"}}`, "hidden", ""},
		{"execute", `{"script":"git status","scrip\u0074":"leak"}`, "hidden", ""},
		{"execute", `{"executable":"curl","args":["https://user:leak@example.test/x"]}`, "hidden", ""},
		{"execute", `{"executable":"cli","args":["--token"]}`, "hidden", ""},
		{"execute", `{"script":"a","args":["leak"]}`, "hidden", ""},
		{"bash", `{"command":"echo \u202e leak"}`, "hidden", ""},
		{"bash", `{"command":"curl https://example.test/a?x=leak"}`, "redacted", "curl [REDACTED]"},
		{"execute", `{"script":"Get-Item 'https://example.test/path/@leak/file'"}`, "redacted", "Get-Item '[REDACTED]'"},
		{"execute", `{"script":"curl https://name:leak@example.test"}`, "hidden", ""},
		{"bash", `{"command":"echo $API_KEY"}`, "hidden", ""},
		{"bash", `{"command":"echo {{secret:leak}}"}`, "hidden", ""},
		{"execute", `{"script":"pwsh -EncodedCommand leak"}`, "hidden", ""},
	} {
		p := harness.PermissionRequest{ToolName: tc.tool, Arguments: json.RawMessage(tc.args), TrustedBuiltin: true}
		v := displayCommand(p)
		if v.Text != tc.text || v.Status != tc.status || strings.Contains(v.summary().Text, "leak") {
			t.Errorf("projection %s: %+v", tc.args, v)
		}
		p.MCPServer = "external"
		if displayCommand(p).Text != "" {
			t.Fatal("foreign command exposed")
		}
	}
	raw, _ := json.Marshal(map[string]string{"script": strings.Repeat("界", 150) + "\napi_key=leak"})
	v := displayCommand(harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: raw})
	if v.Status != "hidden" || v.summary().Text != "" {
		t.Fatal("must check before shortening")
	}
}

func TestPermissionCommandLegacyMatchAndAudit(t *testing.T) {
	ctx := WithWorkspaceApprovals(t.Context())
	f := newExecutionFixture(t)
	s := NewService(f.s, nil, "test")
	s.PermissionMode = harness.PermissionModeAuto
	x := f.req.Session
	script := "git status --short\ngit diff"
	raw, _ := json.Marshal(map[string]string{"script": script})
	p := harness.PermissionRequest{SessionID: x.ID, RunID: f.req.RunID, ConfigVersion: x.ConfigVersion, ToolCallID: "command", ToolName: "execute", TrustedBuiltin: true, Arguments: raw}
	if _, err := f.s.Append(ctx, harness.RunEvent{SessionID: x.ID, RunID: p.RunID, Kind: "tool_start", ToolCallID: p.ToolCallID, ToolName: p.ToolName, Status: "pending", Arguments: raw}); err != nil {
		t.Fatal(err)
	}
	mustExecutionTx(t, f, func(tx *sql.Tx) error {
		var err error
		f.intent, err = f.s.RecordPermissionIntentTx(ctx, tx, f.lease, p)
		return err
	})
	p.ID = f.intent.ID
	f.permission = p
	f.suspend(t)
	lease := f.resume(t, "owner")
	mustExecutionTx(t, f, func(tx *sql.Tx) error {
		g, err := f.s.RecordPermissionGrantTx(ctx, tx, lease, f.intent.ID, f.intent.Version, harness.AllowAlways)
		if err != nil {
			return err
		}
		_, err = f.s.ConsumePermissionGrantTx(ctx, tx, lease, g, p)
		return err
	})
	key, err := s.workspacePermission(ctx, x, p)
	if err != nil || key == nil {
		t.Fatal(err)
	}
	if _, err = f.s.db.ExecContext(ctx, `INSERT INTO harness_workspace_approvals(id,workspace,tool,scope,digest,created_at)
	VALUES('match',?,'execute','exact',?,?),('other',?,'execute','exact',X'AA',?),('refresh',?,'execute','secret_refresh',X'BB',?)`,
		x.CWD, key.digest[:], timestamp(), x.CWD, timestamp(), x.CWD, timestamp()); err != nil {
		t.Fatal(err)
	}
	legacy, err := s.RememberedPermissions(ctx)
	if err != nil || len(legacy) != 3 || legacy[0].Command != nil {
		t.Fatal(legacy, err)
	}
	rows, err := s.RememberedPermissionPreviews(ctx)
	if err != nil || len(rows) != 3 {
		t.Fatal(rows, err)
	}
	for _, r := range rows {
		v, err := s.RememberedCommand(ctx, r.ID)
		if err != nil || (r.ID == "match" && (v.Text != script || r.Command.Text != "git status --short…")) || (r.ID != "match" && v.Status != "unavailable") {
			t.Fatal(r, v, err)
		}
	}
	policy := harness.PermissionAuditPolicy{}.Defaults()
	page, err := f.s.PermissionAuditPage(ctx, AuditFilter{IncludeCommands: true}, policy)
	if err != nil || len(page.Tasks) != 1 {
		t.Fatal(page, err)
	}
	row := page.Tasks[0].Entries[0]
	if row.Command == nil || row.Command.Text != "git status --short…" {
		t.Fatal(row)
	}
	v, err := f.s.PermissionAuditCommand(ctx, row.Seq, policy)
	if err != nil || v.Text != script {
		t.Fatal(v, err)
	}
	if _, err = f.s.PrunePermissionAudit(ctx, time.Now(), policy, true); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.PermissionAuditCommand(ctx, row.Seq, policy); !errors.Is(err, harness.ErrNotFound) {
		t.Fatal("cleared audit was readable", err)
	}
	if v, err = s.RememberedCommand(ctx, "match"); err != nil || v.Text != script {
		t.Fatal("clear revoked approval", err)
	}
	if _, err = s.RevokePermissions(ctx, "match"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RememberedCommand(ctx, "match"); !errors.Is(err, harness.ErrNotFound) {
		t.Fatal("revoked approval was readable", err)
	}
}

func TestPermissionCommandGrantStorage(t *testing.T) {
	ctx := WithWorkspaceApprovals(t.Context())
	s := newSessionTestService(t)
	s.PermissionMode = harness.PermissionModeAuto
	x := harness.Session{ID: "chat", CWD: t.TempDir(), Mode: "default", ApprovalMode: harness.ApprovalAsk}
	p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: json.RawMessage(`{"executable":"cli","args":["--token","leak"]}`)}
	checkWorkspacePermission(t, s, ctx, x, p, harness.AllowWorkspace, harness.AllowAlways, true)
	p.Arguments = json.RawMessage(`{"script":"echo password=leak"}`)
	checkWorkspacePermission(t, s, ctx, x, p, harness.AllowAlways, harness.AllowAlways, true)
	var info string
	if err := s.Store.db.QueryRowContext(ctx, "SELECT command_info FROM harness_workspace_approvals").Scan(&info); err != nil || strings.Contains(info, "leak") {
		t.Fatal("raw value in approval snapshot", err)
	}
	rows, err := s.RememberedPermissionPreviews(ctx)
	if err != nil || len(rows) != 2 || rows[0].Command.Status != "redacted" || rows[1].Command.Status != "hidden" {
		t.Fatal(rows, err)
	}
	for _, row := range rows {
		v, err := s.RememberedCommand(ctx, row.ID)
		if err != nil || strings.Contains(v.Text, "leak") || v.Status != row.Command.Status {
			t.Fatal(v, err)
		}
	}
}
