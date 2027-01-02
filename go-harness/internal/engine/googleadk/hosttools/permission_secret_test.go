package hosttools

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestPrepareAndDispatchRejectEscapedSecretPlaceholder(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	vault, err := secrets.Open(ctx, db.DB(), filepath.Join(dir, "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vault.Close() })
	if _, err := vault.Set(ctx, secrets.SetRequest{
		Name:  "API_KEY",
		Kind:  secrets.KindString,
		Value: []byte("super-secret-value-123"),
	}); err != nil {
		t.Fatal(err)
	}

	s := &Set{cfg: Config{Secrets: vault}}

	for _, tc := range []struct {
		name string
		tool string
		args string
	}{
		{"plain_execute", "execute", `{"command":"echo {{secret:API_KEY}}"}`},
		{"escaped_execute", "execute", `{"command":"echo \u007b\u007bsecret:API_KEY}}"}`},
		{"escaped_bash", "bash", `{"command":"echo \u007b\u007bsecret:API_KEY}}"}`},
		{"escaped_skill_run", "skill_run", `{"name":"demo","command":"\u007b\u007bsecret:API_KEY}}"}`},
		{"escaped_opencli", "host_opencli", `{"command":"\u007b\u007bsecret:API_KEY}}"}`},
		{"malformed_webfetch", "web_fetch", `{"url":"https://example.com/\u007b\u007bsecret:BAD!!}}"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := harness.PermissionRequest{
				ToolName:       tc.tool,
				TrustedBuiltin: true,
				Arguments:      json.RawMessage(tc.args),
			}
			if err := s.validateSecretPlaceholders(ctx, p); err == nil {
				t.Fatalf("validateSecretPlaceholders(%s) expected error, got nil", tc.args)
			}
			if _, derr := s.dispatchArguments(ctx, p); derr == nil {
				t.Fatalf("dispatchArguments(%s) expected error, got nil", tc.args)
			}
		})
	}

	validReq := harness.PermissionRequest{
		ToolName:       "web_fetch",
		TrustedBuiltin: true,
		Arguments:      json.RawMessage(`{"url":"https://example.com","headers":{"Authorization":"Bearer \u007b\u007bsecret:API_KEY}}"}}`),
	}
	if err := s.validateSecretPlaceholders(ctx, validReq); err != nil {
		t.Fatalf("validateSecretPlaceholders valid web_fetch: %v", err)
	}
	got, err := s.dispatchArguments(ctx, validReq)
	if err != nil {
		t.Fatalf("dispatchArguments valid web_fetch: %v", err)
	}
	if !strings.Contains(got, "super-secret-value-123") {
		t.Fatalf("expected substituted secret in %q", got)
	}

	marked := harness.MarkToolNotExecuted(errors.New("secret placeholders cannot be used in command lines"))
	var notExec *harness.ToolNotExecutedError
	if !errors.As(marked, &notExec) {
		t.Fatal("expected *harness.ToolNotExecutedError")
	}
}
