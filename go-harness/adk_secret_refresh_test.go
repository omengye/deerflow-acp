package deerflow

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

// TestADKRefreshFixtureChild runs only as an allowlisted test process.
// Both candidate writes are synthetic. Only the bound name can be updated.
func TestADKRefreshFixtureChild(t *testing.T) {
	if os.Getenv("DEERFLOW_ADK_REFRESH_FIXTURE") != "1" {
		return
	}
	out, token := os.Getenv(harness.SecretOutEnv), os.Getenv("FIXTURE_TOKEN")
	if out == "" || token == "" {
		t.Fatal("missing temporary command grant")
	}
	for _, name := range []string{"ADK_TOKEN", "UNBOUND_TOKEN"} {
		if err := os.WriteFile(filepath.Join(out, name), []byte(refreshedSecret(token)), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSDKADKSecretRefreshInitialAndCached(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	step := secretToolStep{"execute", map[string]any{
		"executable": exe, "args": []string{"-test.run=^TestADKRefreshFixtureChild$"},
		"secrets": map[string]string{"FIXTURE_TOKEN": "ADK_TOKEN"}, "secret_out": true,
	}}
	server, seen := secretProvider(t, []secretToolStep{step, step})
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	c, err := Open(ctx, Config{
		NewSessionEngine: EngineADK, DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture-only", BaseURL: server.URL + "/v1",
		PermissionMode: harness.PermissionModeAuto, DisableSubagents: true,
		Sandbox: harness.SandboxConfig{Enabled: true, Provider: harness.SandboxLocal, AllowedExecutables: []string{exe},
			Environment: map[string]string{"DEERFLOW_ADK_REFRESH_FIXTURE": "1"}, Limits: harness.CommandLimits{Timeout: 30 * time.Second}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	initial := randomTestSecret(t, "adk-refresh-")
	if _, err = c.secrets.Set(ctx, secrets.SetRequest{Name: "ADK_TOKEN", Kind: secrets.KindString, Value: []byte(initial)}); err != nil {
		t.Fatal(err)
	}
	x, err := c.NewSession(ctx, testutil.CanonicalTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.SetConfigOption(ctx, x.ID, "approval", harness.ApprovalAsk); err != nil {
		t.Fatal(err)
	}
	approvals, executions := 0, 0
	_, err = c.Run(ctx, x.ID, []harness.Content{{Type: "text", Text: "Refresh the bound fixture twice."}}, func(_ context.Context, e harness.RunEvent) error {
		if e.Kind == "tool_execute" && e.ToolName == "execute" {
			executions++
		}
		return nil
	}, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		approvals++
		if p.ToolName != "execute" || !p.CanRefreshSecrets || !p.TrustedBuiltin {
			return "", harness.ErrPermissionDenied
		}
		return harness.AllowSecretRefresh, nil
	})
	if err != nil || approvals != 1 || executions != 2 {
		t.Fatalf("approvals=%d executions=%d err=%v", approvals, executions, err)
	}
	first := refreshedSecret(initial)
	second := refreshedSecret(first)
	bound, err := c.secrets.Resolve(ctx, []string{"ADK_TOKEN"})
	if err != nil || string(bound["ADK_TOKEN"].Value) != second {
		t.Fatalf("bound secret did not rotate twice: %v", err)
	}
	if _, err := c.secrets.Get(ctx, "UNBOUND_TOKEN", false); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("unexpected unbound write: %v", err)
	}
	var consumed int
	if err = c.store.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM harness_execution_grants WHERE state='consumed' AND decision='allow_secret_refresh'").Scan(&consumed); err != nil || consumed != 2 {
		t.Fatalf("consumed grants=%d err=%v", consumed, err)
	}
	bodies, _ := seen()
	for _, raw := range bodies {
		for _, value := range []string{initial, first, second} {
			if bytes.Contains(raw, []byte(value)) {
				t.Fatal("secret appeared in model request")
			}
		}
	}
}
