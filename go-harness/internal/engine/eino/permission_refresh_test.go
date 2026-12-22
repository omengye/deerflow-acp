package eino

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	htools "github.com/omengye/deerflow-acp/go-harness/internal/tools"
)

// Simulate a command trying to write two files, only one of which is bound.
type refreshBackend struct{ permissionBackend }

func (b *refreshBackend) Start(ctx context.Context, r harness.CommandRequest) (harness.CommandSnapshot, error) {
	if r.Secrets == nil || r.Secrets.OutDir == "" {
		return harness.CommandSnapshot{}, errors.New("missing isolated write-back directory")
	}
	for _, name := range []string{"TOKEN", "UNRELATED"} {
		if err := os.WriteFile(filepath.Join(r.Secrets.OutDir, name), []byte("refreshed-"+r.Script), 0600); err != nil {
			return harness.CommandSnapshot{}, err
		}
	}
	return b.permissionBackend.Start(ctx, r)
}

func TestPermissionRefreshRestrictsInitialAndCachedCommand(t *testing.T) {
	ctx := t.Context()
	args := []string{
		`{"script":"one","secrets":{"AUTH":"TOKEN"},"secret_out":true}`,
		`{"script":"two","secrets":{"AUTH":"TOKEN"},"secret_out":true,"timeout_seconds":5}`,
		`{"script":"three","secrets":{"AUTH":"TOKEN"},"secret_out":true}`,
	}
	s, x, db := runtimeWithDurableInteractionMode(t, permissionScript("execute", args), &receiptEffectTool{}, false, harness.PermissionModeDangerous)
	vault, err := secrets.Open(ctx, db.DB(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vault.Close() })
	if _, err = vault.Set(ctx, secrets.SetRequest{Name: "TOKEN", Kind: secrets.KindString, Value: []byte("fixture-original")}); err != nil {
		t.Fatal(err)
	}
	backend := &refreshBackend{}
	command, err := htools.CommandTool(backend, harness.SandboxPowerShell, htools.WithSecretVault(vault))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &s.Engine.(*Engine).config
	cfg.Secrets = vault
	cfg.Tools[0] = command
	if _, err = s.SetConfigOption(ctx, "owner", x.ID, "approval", harness.ApprovalAllowAlways); err != nil {
		t.Fatal(err)
	}
	for i, script := range []string{"one", "two"} {
		if n := runPermissionTurn(t, s, "owner", x.ID, harness.AllowSecretRefresh); n != int32(1-i) || backend.observed != script {
			t.Fatalf("turn %d prompts=%d command=%q", i, n, backend.observed)
		}
		got, err := vault.Resolve(ctx, []string{"TOKEN"})
		if err != nil || string(got["TOKEN"].Value) != "refreshed-"+script {
			t.Fatalf("bound secret not updated in turn %d: %v", i, err)
		}
		if _, err = vault.Get(ctx, "UNRELATED", false); !errors.Is(err, secrets.ErrNotFound) {
			t.Fatalf("out-of-scope write in turn %d: %v", i, err)
		}
	}
	var consumed int
	if err = db.DB().QueryRow("SELECT COUNT(*) FROM harness_execution_grants WHERE state='consumed' AND decision='allow_secret_refresh'").Scan(&consumed); err != nil || consumed != 2 {
		t.Fatalf("durable grants=%d err=%v", consumed, err)
	}
	if removed, err := s.RevokePermissions(ctx, ""); err != nil || !removed || runPermissionTurn(t, s, "owner", x.ID, harness.RejectOnce) != 1 || backend.observed != "two" {
		t.Fatal("revoked grant still authorized a command")
	}
}
