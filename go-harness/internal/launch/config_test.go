package launch

import (
	"context"
	"encoding/json"
	"fmt"
	"go.yaml.in/yaml/v3"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	deerflow "github.com/omengye/deerflow-acp/go-harness"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/sandbox"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func TestPermissionReviewModelSelectionAndReload(t *testing.T) {
	dir := testutil.CanonicalTempDir(t)
	path := filepath.Join(dir, "config.yaml")
	var first ConfigSource
	for _, name := range []string{"", "judge", "missing"} {
		raw := fmt.Sprintf(`default_model: main
local_acp:
  model_name: task
  permission_review_model: %q
models:
  - {name: main, use: "langchain_openai:ChatOpenAI", model: shared, base_url: "https://main.test/v1"}
  - {name: task, use: "langchain_openai:ChatOpenAI", model: shared, base_url: "https://task.test/v1"}
  - {name: judge, use: "langchain_openai:ChatOpenAI", model: shared, base_url: "https://judge.test/v1"}
`, name)
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := deerflow.Config{}
		connections := 1
		got, err := ApplyConfig(path, &cfg, &connections, nil)
		if name == "missing" {
			if err == nil {
				t.Fatal("silently fell back from missing reviewer")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		want := "https://main.test/v1"
		if name == "" {
			first = got
		} else {
			want = "https://judge.test/v1"
			if first.HostRestartDigest != got.HostRestartDigest || first.ModelDigest == got.ModelDigest {
				t.Fatal("review model did not participate in model reload")
			}
		}
		if cfg.ModelRoutes[cfg.PermissionReviewChoice].BaseURL != want || cfg.BaseURL != "https://task.test/v1" {
			t.Fatal("lost configured model identity")
		}
	}
}

func TestPermissionAuditSettingsAndReload(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	var first ConfigSource
	for _, tc := range []struct {
		values    string
		days, max int
	}{
		{"", 7, 10000},
		{"  permission_audit_retention_days: 30\n  permission_audit_max_records: 100000\n", 30, 100000},
		{"  permission_audit_retention_days: 1\n  permission_audit_max_records: 1\n", 1, 1},
		{"  permission_audit_retention_days: 0\n", 0, 0},
		{"  permission_audit_retention_days: 31\n", 0, 0},
		{"  permission_audit_max_records: 0\n", 0, 0},
		{"  permission_audit_max_records: 100001\n", 0, 0},
	} {
		raw := "default_model: main\nlocal_acp:\n  permission_mode: auto\n" + tc.values + "models:\n  - {name: main, use: langchain_openai:ChatOpenAI, model: main, base_url: 'https://model.test/v1'}\n"
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := deerflow.Config{}
		connections := 1
		source, err := ApplyConfig(path, &cfg, &connections, nil)
		if tc.days == 0 {
			if err == nil {
				t.Fatalf("invalid policy accepted: %q", tc.values)
			}
			continue
		}
		if err != nil || cfg.PermissionAudit.Days != tc.days || cfg.PermissionAudit.MaxRecords != tc.max {
			t.Fatalf("policy %+v %v", cfg.PermissionAudit, err)
		}
		fields := source.Settings.Fields
		if fields["/runtime/permission_audit_retention_days"].Value != tc.days || fields["/runtime/permission_audit_max_records"].Value != tc.max {
			t.Fatal("missing effective audit policy")
		}
		if tc.values == "" {
			first = source
		} else if first.HostRestartDigest != source.HostRestartDigest || first.ModelDigest == source.ModelDigest {
			t.Fatal("audit policy not live reloadable")
		}
	}
}

func TestApplyConfigModelAndPortableSettings(t *testing.T) {
	t.Setenv("FIXTURE_MODEL_KEY", "from-environment")
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	raw := `default_model: other
api:
  model_name: other
local_acp:
  model_name: selected
  max_active_connections: 7
  run_timeout_seconds: 33
  subagent_enabled: false
  session_cleanup_enabled: false
  inactive_session_retention_days: 7
  closed_session_retention_days: 0
  session_cleanup_interval_seconds: 120
models:
  - name: other
    use: langchain_openai:ChatOpenAI
    model: other-id
  - name: selected
    display_name: Selected model
    use: langchain_openai:ChatOpenAI
    model: real-model-id
    api_key: $FIXTURE_MODEL_KEY
    base_url: https://example.test/v1
    supports_vision: true
    context_window: 131072
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	limits := harness.DefaultBudgetLimits()
	cfg := deerflow.Config{Budget: &limits}
	connections := 32
	result, err := ApplyConfig(path, &cfg, &connections, nil)
	if err != nil {
		t.Fatal(err)
	}
	if route := cfg.ModelRoutes[cfg.PermissionReviewChoice]; route.Model != "other-id" || cfg.PermissionReviewModel != "" {
		t.Fatal("reviewer did not inherit default_model independently of the ACP selection")
	}
	if result.Path != path || len(result.Revision) != 64 || cfg.Provider != "openai" || cfg.Model != "real-model-id" || cfg.APIKey != "from-environment" || cfg.BaseURL != "https://example.test/v1" || cfg.DataDir != filepath.Join(filepath.Dir(path), "go-harness-state") || !cfg.DisableSubagents || connections != 7 || cfg.Budget.Timeout != 33*time.Second {
		t.Fatalf("config=%+v connections=%d result=%+v", cfg, connections, result)
	}
	if len(cfg.Models) != 2 || cfg.Models[0].Value != "deerflow-config:other" || cfg.Models[1].Name != "Selected model" || cfg.Models[1].Value != "real-model-id" || len(cfg.Media.VisionModels) != 1 || cfg.Media.VisionModels[0] != "real-model-id" || cfg.ContextWindows["real-model-id"] != 131072 || cfg.ModelRoutes["deerflow-config:other"].Model != "other-id" {
		t.Fatalf("model capabilities: %+v %+v", cfg.Models, cfg.Media)
	}
	if cfg.Retention.Enabled || cfg.Retention.InactiveDays != 7 || cfg.Retention.ClosedDays != 0 || cfg.Retention.CheckInterval != 2*time.Minute {
		t.Fatalf("retention mapping: %+v", cfg.Retention)
	}
	cfg.Model, cfg.Provider, cfg.BaseURL, cfg.DataDir = "flag-model", "openai-compatible", "https://flag.test", "flag-state"
	connections = 2
	cfg.Retention = harness.RetentionPolicy{Enabled: true, InactiveDays: 90, ClosedDays: 60, CheckInterval: time.Hour}
	_, err = ApplyConfig(path, &cfg, &connections, map[string]bool{"model": true, "provider": true, "base-url": true, "data-dir": true, "max-connections": true, "disable-subagents": true, "session-cleanup-enabled": true, "inactive-session-retention-days": true, "closed-session-retention-days": true, "session-cleanup-interval": true})
	if err != nil || cfg.Model != "flag-model" || cfg.Provider != "openai-compatible" || cfg.BaseURL != "https://flag.test" || cfg.DataDir != "flag-state" || connections != 2 {
		t.Fatalf("explicit flags lost: %+v %d %v", cfg, connections, err)
	}
	if !cfg.Retention.Enabled || cfg.Retention.InactiveDays != 90 || cfg.Retention.ClosedDays != 60 || cfg.Retention.CheckInterval != time.Hour {
		t.Fatalf("explicit retention lost: %+v", cfg.Retention)
	}
	explicitWindow := deerflow.Config{Model: "real-model-id", ContextWindow: 2048}
	_, err = ApplyConfig(path, &explicitWindow, &connections, map[string]bool{"model": true, "context-window": true})
	if err != nil || explicitWindow.ContextWindow != 2048 || explicitWindow.ContextWindows["real-model-id"] != 0 {
		t.Fatalf("explicit context window lost: %+v err=%v", explicitWindow, err)
	}
}

func TestApplyConfigPatchedOpenAIAndDistinctBackendRoutes(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	raw := `default_model: deepseek
models:
  - name: deepseek
    display_name: DeepSeek
    use: deerflow.models.patched_openai:PatchedChatOpenAI
    model: deepseek-model
    api_key: first-fixture-key
    base_url: https://first.example/v1
  - name: openrouter
    display_name: OpenRouter
    use: deerflow.models.patched_openai:PatchedChatOpenAI
    model: routed-model
    api_key: second-fixture-key
    base_url: https://second.example/v1
    supports_vision: true
    context_window: 128000
  - name: relay
    provider: openai
    api: responses
    base_url: https://relay.example/v1
    model: claude-fixture
    api_key: third-fixture-key
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 0
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "openai" || cfg.Model != "deepseek-model" || len(cfg.Models) != 3 || cfg.Models[0].Value != "deepseek-model" {
		t.Fatal("PatchedChatOpenAI default was not selected")
	}
	choice := "deerflow-config:openrouter"
	route := cfg.ModelRoutes[choice]
	if cfg.Models[1].Value != choice || route.Provider != "openai" || route.Model != "routed-model" || route.BaseURL != "https://second.example/v1" || route.APIKey != "second-fixture-key" || cfg.ContextWindows[choice] != 128000 || cfg.Media.VisionModels[0] != choice {
		t.Fatal("different OpenAI-compatible endpoint was not routed by its own host configuration")
	}
	choice = "deerflow-config:relay"
	if cfg.Models[2].Value != choice || cfg.ModelRoutes[choice].API != harness.ModelAPIResponses || cfg.ModelRoutes[choice].Model != "claude-fixture" || cfg.ModelRoutes[choice].APIKey != "third-fixture-key" {
		t.Fatal("different provider was not routed by its own host configuration")
	}
	public, err := json.Marshal(cfg.Models)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"first-fixture-key", "second-fixture-key", "third-fixture-key", "https://first.example", "https://second.example"} {
		if strings.Contains(string(public), secret) {
			t.Fatal("ACP model choices exposed host backend configuration")
		}
	}
}

func TestApplyConfigRejectsUnsupportedHostBash(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	raw := "local_acp:\n  enable_bash: true\nmodels:\n  - name: one\n    use: langchain_openai:ChatOpenAI\n    model: one\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 0
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err == nil || !strings.Contains(err.Error(), "requires") {
		t.Fatalf("unsupported authority accepted: %v", err)
	}
}

func TestApplyConfigClientMCPWithoutGoAllowFlagsIsDenied(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	raw := "local_acp:\n  accept_client_mcp_servers: true\nmodels:\n  - name: one\n    use: langchain_openai:ChatOpenAI\n    model: one\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 0
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil {
		t.Fatal(err)
	}
	if len(cfg.MCP.AllowedCommands) != 0 || cfg.MCP.AllowHTTP || cfg.MCP.AllowSSE {
		t.Fatal("configuration switch granted Go MCP access without host allow flags")
	}
}

func TestApplyConfigDesktopHostCommandGates(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	config := func(enable, host bool, provider string) {
		t.Helper()
		raw := fmt.Sprintf(`local_acp:
  enable_bash: %t
sandbox:
  use: %s
  allow_host_bash: %t
models:
  - name: one
    use: langchain_openai:ChatOpenAI
    model: one
`, enable, provider, host)
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const local = "deerflow.sandbox.local:LocalSandboxProvider"
	apply := func(cfg *deerflow.Config, explicit map[string]bool) error {
		t.Helper()
		connections := 16
		_, err := ApplyConfig(path, cfg, &connections, explicit)
		return err
	}
	config(false, false, local)
	var cfg deerflow.Config
	if err := apply(&cfg, nil); err != nil || cfg.Sandbox.Enabled {
		t.Fatalf("default unexpectedly enabled host commands: %+v err=%v", cfg.Sandbox, err)
	}
	config(false, true, local)
	cfg = deerflow.Config{}
	if err := apply(&cfg, nil); err != nil || cfg.Sandbox.Enabled {
		t.Fatalf("host consent alone enabled command tool: %+v err=%v", cfg.Sandbox, err)
	}
	config(true, false, local)
	cfg = deerflow.Config{}
	if err := apply(&cfg, nil); err == nil || !strings.Contains(err.Error(), "sandbox.allow_host_bash") {
		t.Fatalf("ACP switch without host consent: %+v err=%v", cfg.Sandbox, err)
	}
	config(true, true, "third.party:Provider")
	cfg = deerflow.Config{}
	if err := apply(&cfg, nil); err == nil || !strings.Contains(err.Error(), "sandbox.provider=local") {
		t.Fatalf("unrecognized local provider enabled commands: %+v err=%v", cfg.Sandbox, err)
	}
	config(true, true, local)
	cfg = deerflow.Config{}
	err := apply(&cfg, nil)
	if runtime.GOOS == "windows" {
		if err != nil || !cfg.Sandbox.Enabled || cfg.Sandbox.Provider != harness.SandboxPowerShell || !cfg.Sandbox.AllowShell || !cfg.PermissionMode.RequiresPermission("execute") {
			t.Fatalf("two-switch Go desktop command mapping: %+v err=%v", cfg.Sandbox, err)
		}
	} else if err == nil || !strings.Contains(err.Error(), "requires Windows") {
		t.Fatalf("non-Windows implicit host shell accepted: %+v err=%v", cfg.Sandbox, err)
	}
	cfg = deerflow.Config{Sandbox: harness.SandboxConfig{Enabled: true, Provider: harness.SandboxPowerShell, AllowShell: true, Shell: "operator-shell"}}
	if err := apply(&cfg, map[string]bool{"sandbox-provider": true}); err != nil || cfg.Sandbox.Provider != harness.SandboxPowerShell || !cfg.Sandbox.AllowShell || cfg.Sandbox.Shell != "operator-shell" {
		t.Fatalf("Python config overrode explicit Go script provider: %+v err=%v", cfg.Sandbox, err)
	}
	cfg = deerflow.Config{Sandbox: harness.SandboxConfig{Enabled: true, Provider: harness.SandboxLocal, AllowedExecutables: []string{"/operator/git"}}}
	if err := apply(&cfg, map[string]bool{"sandbox-provider": true}); err == nil || !strings.Contains(err.Error(), "script-capable") {
		t.Fatalf("argv-only provider accepted Bash setting: %+v err=%v", cfg.Sandbox, err)
	}
	cfg = deerflow.Config{Sandbox: harness.SandboxConfig{Provider: harness.SandboxDisabled}}
	if err := apply(&cfg, map[string]bool{"sandbox-provider": true}); err == nil || !strings.Contains(err.Error(), "script-capable") || cfg.Sandbox.Enabled {
		t.Fatalf("explicit Go disabled provider accepted Bash setting: %+v err=%v", cfg.Sandbox, err)
	}
	cfg = deerflow.Config{Sandbox: harness.SandboxConfig{Enabled: true, Provider: harness.SandboxPowerShell}}
	if err := apply(&cfg, map[string]bool{"sandbox-provider": true}); err == nil || !strings.Contains(err.Error(), "sandbox-allow-shell") {
		t.Fatalf("explicit Go provider without shell consent accepted Bash: %+v err=%v", cfg.Sandbox, err)
	}
	if runtime.GOOS == "windows" {
		cfg = deerflow.Config{}
		if err := apply(&cfg, map[string]bool{"sandbox-allow-shell": true}); err == nil || !strings.Contains(err.Error(), "sandbox-allow-shell=false") {
			t.Fatalf("Python config overrode explicit shell denial: %+v err=%v", cfg.Sandbox, err)
		}
	}
}

func TestApplyConfigDesktopHostCommandRuns(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("desktop's implicit PowerShell mapping is Windows-only")
	}
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	raw := `local_acp:
  enable_bash: true
sandbox:
  use: deerflow.sandbox.local:LocalSandboxProvider
  allow_host_bash: true
models:
  - name: one
    use: langchain_openai:ChatOpenAI
    model: one
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 16
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil {
		t.Fatal(err)
	}
	backend, err := sandbox.New(context.Background(), cfg.Sandbox, t.TempDir())
	if err != nil {
		t.Fatalf("mapped desktop command backend: %v", err)
	}
	t.Cleanup(func() {
		if err := backend.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started, err := backend.Start(ctx, harness.CommandRequest{Script: `[Console]::Write('desktop-shell-ready')`})
	if err != nil {
		t.Fatal(err)
	}
	finished, err := backend.Wait(ctx, started.ID)
	if err != nil || finished.Stdout.Text != "desktop-shell-ready" || finished.ExitCode == nil || *finished.ExitCode != 0 || !finished.TerminationConfirmed {
		t.Fatalf("mapped desktop command result: %+v err=%v", finished, err)
	}
}

func TestApplyConfigToolPolicyIntersectsHostBoundary(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	raw := `local_acp:
  tool_allowlist: [" read_file ", "task", "read_file", ""]
  tool_denylist: ["task", " write_file ", "write_file"]
models:
  - name: one
    use: langchain_openai:ChatOpenAI
    model: one
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 32
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil {
		t.Fatal(err)
	}
	if cfg.ToolPolicy.Allowlist == nil || !cfg.ToolPolicy.Allows("read_file") || cfg.ToolPolicy.Allows("task") || cfg.ToolPolicy.Allows("write_file") || cfg.ToolPolicy.Allows("search_files") {
		t.Fatalf("Python tool policy=%+v", cfg.ToolPolicy)
	}
	cfg.ToolPolicy = harness.ToolPolicy{Allowlist: []string{"read_file", "search_files"}, Denylist: []string{"read_file"}}
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil {
		t.Fatal(err)
	}
	if cfg.ToolPolicy.Allowlist == nil || cfg.ToolPolicy.Allows("read_file") || cfg.ToolPolicy.Allows("search_files") || cfg.ToolPolicy.Allows("task") {
		t.Fatalf("Python config widened existing Go tool policy: %+v", cfg.ToolPolicy)
	}
	if err := os.WriteFile(path, []byte(`local_acp:
  tool_allowlist: []
models:
  - name: one
    use: langchain_openai:ChatOpenAI
    model: one
`), 0600); err != nil {
		t.Fatal(err)
	}
	var empty deerflow.Config
	if _, err := ApplyConfig(path, &empty, &connections, nil); err != nil || empty.ToolPolicy.Allowlist == nil || empty.ToolPolicy.Allows("read_file") {
		t.Fatalf("empty allowlist did not disable all tools: %+v err=%v", empty.ToolPolicy, err)
	}
}

func TestApplyConfigPermissionModes(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	for _, tc := range []struct {
		value string
		want  harness.PermissionMode
	}{
		{"", harness.PermissionModeAuto},
		{"full_access", harness.PermissionModeFullAccess},
		{"auto", harness.PermissionModeAuto},
		{"ask", harness.PermissionModeAsk},
	} {
		raw := "local_acp:\n  permission_mode: " + tc.value + "\nmodels:\n  - name: one\n    use: langchain_openai:ChatOpenAI\n    model: one\n"
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		var cfg deerflow.Config
		connections := 1
		if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil || cfg.PermissionMode != tc.want {
			t.Fatalf("mode=%q mapped=%q err=%v", tc.value, cfg.PermissionMode, err)
		}
	}
	if err := os.WriteFile(path, []byte("local_acp:\n  permission_mode: unknown\nmodels:\n  - name: one\n    use: langchain_openai:ChatOpenAI\n    model: one\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 1
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err == nil {
		t.Fatal("accepted an unknown Python permission mode")
	}
}

func TestApplyConfigDoesNotCarryCredentialsAcrossBackendOverride(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	raw := `local_acp:
  model_name: selected
models:
  - name: selected
    use: langchain_openai:ChatOpenAI
    model: python-model
    api_key: python-secret
    base_url: https://python.example/v1
    supports_vision: true
    context_window: 100000
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		provider string
		baseURL  string
	}{
		{"provider", "openai-compatible", "https://python.example/v1"},
		{"endpoint", "openai", "https://other.example/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := deerflow.Config{Provider: tc.provider, Model: "host-model", BaseURL: tc.baseURL, APIKey: "host-secret"}
			connections := 2
			_, err := ApplyConfig(path, &cfg, &connections, map[string]bool{"provider": true, "model": true, "base-url": true})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.APIKey != "host-secret" || len(cfg.Models) != 0 || len(cfg.Media.VisionModels) != 0 || len(cfg.ContextWindows) != 0 {
				t.Fatalf("Python backend metadata crossed %s override: %+v", tc.name, cfg)
			}
		})
	}
	cfg := deerflow.Config{Provider: "openai", Model: "host-model", BaseURL: "https://python.example/v1"}
	connections := 2
	_, err := ApplyConfig(path, &cfg, &connections, map[string]bool{"provider": true, "model": true, "base-url": true})
	if err != nil || cfg.APIKey != "python-secret" || len(cfg.Models) != 1 {
		t.Fatalf("same backend lost compatible Python options: %+v %v", cfg, err)
	}
	cfg = deerflow.Config{Provider: "openai", Model: "host-model", BaseURL: "https://python.example/v1", APIKey: "host-secret"}
	_, err = ApplyConfig(path, &cfg, &connections, map[string]bool{"provider": true, "model": true, "base-url": true})
	if err != nil || cfg.APIKey != "host-secret" || len(cfg.Models) != 0 || len(cfg.Media.VisionModels) != 0 || len(cfg.ContextWindows) != 0 {
		t.Fatalf("existing Go credential was replaced: %+v %v", cfg, err)
	}
}

func TestApplyConfigRejectsInvalidRetention(t *testing.T) {
	for _, field := range []string{
		"inactive_session_retention_days: 0",
		"closed_session_retention_days: -1",
		"session_cleanup_interval_seconds: 30",
	} {
		path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
		raw := "local_acp:\n  " + field + "\nmodels:\n  - name: one\n    use: langchain_openai:ChatOpenAI\n    model: one\n"
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		var cfg deerflow.Config
		connections := 32
		if _, err := ApplyConfig(path, &cfg, &connections, nil); err == nil {
			t.Fatalf("invalid retention accepted: %s", field)
		}
	}
}

func TestApplyCurrentExampleConfigSource(t *testing.T) {
	var cfg deerflow.Config
	connections := 32
	_, err := ApplyConfig(filepath.Join("..", "..", "..", "config.example.yaml"), &cfg, &connections, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "qwen3.6-plus" || cfg.Provider != "openai" || !cfg.DisableSubagents || connections != 16 || cfg.ContextWindows["qwen3.6-plus"] != 262144 {
		t.Fatalf("example config mapping: %+v connections=%d", cfg, connections)
	}
}

func TestApplyConfigDefaultsAndPromptOverlay(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(filepath.Join(root, "instructions.md"), []byte("  File-owned instruction.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	raw := `api:
  chat_request_timeout: 7.5
local_acp:
  prompt_overlay: Inline instruction.
  prompt_overlay_file: instructions.md
models:
  - name: one
    use: langchain_openai:ChatOpenAI
    model: one
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := deerflow.Config{Instruction: "Base instruction."}
	connections := 32
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil {
		t.Fatal(err)
	}
	if connections != 16 || !cfg.DisableSubagents || cfg.Budget == nil || cfg.Budget.Timeout != 7500*time.Millisecond {
		t.Fatalf("Python defaults not mapped: connections=%d subagents=%v budget=%+v", connections, cfg.DisableSubagents, cfg.Budget)
	}
	if cfg.Instruction != "Base instruction.\n<deployment_instructions>\nFile-owned instruction.\n</deployment_instructions>" {
		t.Fatalf("prompt overlay not applied with file precedence: %q", cfg.Instruction)
	}
	budget := harness.DefaultBudgetLimits()
	budget.Timeout = 12 * time.Second
	cfg = deerflow.Config{Instruction: "Base instruction.", Budget: &budget}
	connections = 5
	_, err := ApplyConfig(path, &cfg, &connections, map[string]bool{"run-timeout": true, "max-connections": true, "disable-subagents": true})
	if err != nil || cfg.Budget.Timeout != 12*time.Second || connections != 5 || cfg.DisableSubagents {
		t.Fatalf("explicit Go flags lost: connections=%d subagents=%v budget=%+v err=%v", connections, cfg.DisableSubagents, cfg.Budget, err)
	}
}

func TestApplyConfigRejectsInvalidPortableBounds(t *testing.T) {
	for _, local := range []string{
		"run_timeout_seconds: -1", "run_timeout_seconds: .nan", "run_timeout_seconds: 315360001",
		"max_active_connections: 0", "max_active_connections: 129",
		"max_active_runs: 0", "max_active_runs: 129",
		"queue_timeout_seconds: -1", "queue_timeout_seconds: 315360001", "queue_timeout_seconds: .nan",
		"prompt_overlay_file: missing.md",
	} {
		path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
		raw := "local_acp:\n  " + local + "\nmodels:\n  - name: one\n    use: langchain_openai:ChatOpenAI\n    model: one\n"
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		var cfg deerflow.Config
		connections := 32
		if _, err := ApplyConfig(path, &cfg, &connections, nil); err == nil {
			t.Fatalf("accepted invalid Python setting %q", local)
		}
	}
}

func TestApplyConfigDesktopHarnessFeatures(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	public := filepath.Join(root, "skills", "public", "research")
	custom := filepath.Join(root, "skills", "custom", "writer")
	for _, dir := range []string{configDir, public, custom, filepath.Join(root, "skills", "public", "alias")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, name := range map[string]string{
		filepath.Join(public, "SKILL.md"):                            "research",
		filepath.Join(custom, "SKILL.md"):                            "writer",
		filepath.Join(root, "skills", "public", "alias", "SKILL.md"): "different-name",
	} {
		content := "---\nname: " + name + "\ndescription: A test skill\n---\n\nInstructions.\n"
		if name == "research" {
			content = strings.ReplaceAll(content, "\n", "\r\n")
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(configDir, "extensions.json"), []byte(`{"skills":{"writer":{"enabled":false},"research":{"enabled":true}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(configDir, "config.yaml")
	raw := `api:
  extensions_config_path: extensions.json
local_acp:
  max_active_runs: 3
  queue_timeout_seconds: 2.5
skills:
  enabled: true
  path: ../skills
memory:
  enabled: true
summarization:
  enabled: true
  trigger:
    - {type: messages, value: 80}
    - {type: tokens, value: 30000}
  keep: {type: messages, value: 20}
models:
  - name: one
    use: langchain_openai:ChatOpenAI
    model: one
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 0
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil {
		t.Fatal(err)
	}
	if cfg.MaxActiveRuns != 3 || cfg.QueueTimeout != 2500*time.Millisecond || cfg.MemoryEnabled == nil || !*cfg.MemoryEnabled || !cfg.MemoryExtraction || !cfg.Compaction.Enabled || cfg.Compaction.ContextMessages != 80 || cfg.Compaction.ContextTokens != 30000 || cfg.Compaction.KeepRecentMessages != 20 {
		t.Fatalf("runtime features were not mapped: %+v", cfg)
	}
	if len(cfg.Skills.Sources) != 2 || len(cfg.Skills.Install) != 2 || !cfg.SkillSelection.IncludeGlobal {
		t.Fatalf("Skills source/installation mapping: %+v selection=%+v", cfg.Skills, cfg.SkillSelection)
	}
	installed := make(map[string]bool)
	for _, skill := range cfg.Skills.Install {
		installed[skill.Directory] = skill.Enabled
	}
	if !installed["research"] || installed["writer"] || len(installed) != 2 {
		t.Fatalf("Skills extension state or incompatible package handling: %+v", cfg.Skills.Install)
	}
	// An explicit Go profile remains authoritative over every mapped knob.
	cfg.MaxActiveRuns = 5
	cfg.QueueTimeout = 9 * time.Second
	cfg.MemoryExtraction = false
	cfg.Compaction = harness.CompactionConfig{Enabled: false, ContextMessages: 40, ContextTokens: 40000, KeepRecentMessages: 8}
	cfg.Skills = harness.SkillsConfig{Sources: []harness.SkillSource{{ID: "host", Root: root, Scope: harness.SkillScopeGlobal}}}
	cfg.SkillSelection = harness.SkillSelection{IncludeGlobal: false, Names: []string{}}
	_, err := ApplyConfig(path, &cfg, &connections, map[string]bool{
		"max-active-runs": true, "queue-timeout": true, "memory-extraction": true,
		"context-compaction": true, "compact-after-messages": true, "compact-after-tokens": true,
		"compact-keep-messages": true, "skills-config": true,
	})
	if err != nil || cfg.MaxActiveRuns != 5 || cfg.QueueTimeout != 9*time.Second || cfg.MemoryExtraction || cfg.Compaction.Enabled || cfg.Compaction.ContextMessages != 40 || cfg.Compaction.ContextTokens != 40000 || cfg.Compaction.KeepRecentMessages != 8 || len(cfg.Skills.Sources) != 2 || cfg.Skills.Sources[0].ID != "host" || cfg.Skills.Sources[1].ID != "managed-evolution" || cfg.SkillSelection.IncludeGlobal {
		t.Fatalf("explicit Go settings or automatic managed source changed: %v", err)
	}
}

func TestApplyConfigDisabledMemoryAndExplicitExtraction(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	if err := os.WriteFile(path, []byte("memory:\n  enabled: false\nmodels:\n  - name: one\n    use: langchain_openai:ChatOpenAI\n    model: one\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 0
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil || cfg.MemoryEnabled == nil || *cfg.MemoryEnabled || cfg.MemoryExtraction {
		t.Fatalf("disabled memory mapping: %+v err=%v", cfg, err)
	}
	cfg.MemoryExtraction = true
	if _, err := ApplyConfig(path, &cfg, &connections, map[string]bool{"memory-extraction": true}); err != nil || cfg.MemoryEnabled == nil || !*cfg.MemoryEnabled || !cfg.MemoryExtraction {
		t.Fatalf("explicit Go extraction override: %+v err=%v", cfg, err)
	}
}

func TestApplyConfigMapsDesktopMemoryPolicy(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	raw := `local_acp:
  memory_scope: session
memory:
  enabled: true
  mode: middleware
  injection_enabled: false
  retrieval_enabled: true
  backend_config:
    retrieval_enabled: false
models:
  - name: one
    use: langchain_openai:ChatOpenAI
    model: one
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 0
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil {
		t.Fatal(err)
	}
	if cfg.MemoryScope != harness.MemorySession || cfg.MemoryMode != "middleware" || cfg.MemoryInjectionEnabled == nil || *cfg.MemoryInjectionEnabled || cfg.MemoryRetrievalEnabled == nil || *cfg.MemoryRetrievalEnabled || !cfg.MemoryExtraction {
		t.Fatalf("desktop memory policy was not mapped: %+v", cfg)
	}
}

func TestApplyConfigRejectsUnsupportedMemoryPolicy(t *testing.T) {
	const model = "models:\n  - name: one\n    use: langchain_openai:ChatOpenAI\n    model: one\n"
	for _, tc := range []struct{ name, body, message string }{
		{"global without sharing", "local_acp:\n  memory_scope: global\nmemory:\n  include_global: false\n", "memory_scope=global"},
		{"invalid scope", "local_acp:\n  memory_scope: unknown\n", "local_acp.memory_scope:"},
		{"invalid mode", "memory:\n  mode: unknown\n", "memory.mode:"},
		{"tool without retrieval", "memory:\n  mode: tool\n  backend_config:\n    retrieval_enabled: false\n", "requires memory.retrieval_enabled=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.body+model), 0600); err != nil {
				t.Fatal(err)
			}
			var cfg deerflow.Config
			connections := 0
			if _, err := ApplyConfig(path, &cfg, &connections, nil); err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("memory policy error=%v", err)
			}
		})
	}
}

func TestApplyConfigPreservesGlobalScopeWhenMemoryDisabled(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	raw := "local_acp:\n  memory_scope: global\nmemory:\n  enabled: false\nmodels:\n  - name: one\n    use: langchain_openai:ChatOpenAI\n    model: one\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 0
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil || cfg.MemoryScope != harness.MemoryGlobal || cfg.MemoryEnabled == nil || *cfg.MemoryEnabled {
		t.Fatalf("disabled global memory policy: %+v err=%v", cfg, err)
	}
}

func TestApplyConfigRejectsUnsupportedSummarization(t *testing.T) {
	for _, yamlBody := range []string{
		"  enabled: true\n  model_name: another\n  trigger: {type: messages, value: 80}\n",
		"  enabled: true\n  trigger: {type: fraction, value: 0.8}\n",
		"  enabled: true\n  trigger: {type: messages, value: 12}\n  keep: {type: messages, value: 20}\n",
		"  enabled: true\n  trigger: {type: messages, value: 80}\n  keep: {type: tokens, value: 1000}\n",
	} {
		path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
		raw := "summarization:\n" + yamlBody + "models:\n  - name: one\n    use: langchain_openai:ChatOpenAI\n    model: one\n"
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		var cfg deerflow.Config
		connections := 0
		if _, err := ApplyConfig(path, &cfg, &connections, nil); err == nil || !strings.Contains(err.Error(), "summarization") {
			t.Fatalf("unsupported summarization accepted: %q err=%v", yamlBody, err)
		}
	}
}

func TestApplyCurrentExampleSkillsStartGoHarness(t *testing.T) {
	var cfg deerflow.Config
	connections := 0
	path := filepath.Join("..", "..", "..", "config.example.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(filepath.Join("..", "..", "..", "skills"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err = yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	settings, ok := doc["skills"].(map[string]any)
	if !ok {
		t.Fatal("missing skills")
	}
	settings["path"] = filepath.ToSlash(root)
	raw, err = yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyConfig(writeRoleConfig(t, string(raw)), &cfg, &connections, nil); err != nil {
		t.Fatal(err)
	}

	// Validate distribution skills independently of developer-owned packages in
	// skills/custom. Local packages must not change the installer fixture count.
	var bundled []harness.SkillInstall
	for _, install := range cfg.Skills.Install {
		for _, source := range cfg.Skills.BuiltinSources {
			if install.SourceID == source {
				bundled = append(bundled, install)
				break
			}
		}
	}
	cfg.Skills.Install = bundled
	expected := []string{"academic-paper-review", "bootstrap", "chart-visualization", "claude-to-deerflow", "code-documentation", "consulting-analysis", "deep-research", "find-skills", "frontend-design", "github-deep-research", "newsletter-generation", "skill-creator", "surprise-me", "systematic-literature-review", "vercel-deploy", "weather-cma", "web-design-guidelines"}
	assertSkills := func(names map[string]bool) {
		t.Helper()
		if len(names) != len(expected) {
			t.Fatalf("expected the 17 supported bundled Skills, got %v", names)
		}
		for _, name := range expected {
			if !names[name] {
				t.Fatalf("bundled Skill is missing or disabled: %s", name)
			}
		}
	}
	configured := map[string]bool{}
	for _, install := range cfg.Skills.Install {
		if _, duplicate := configured[install.Directory]; duplicate {
			t.Fatalf("duplicate bundled Skill: %s", install.Directory)
		}
		configured[install.Directory] = install.Enabled
	}
	assertSkills(configured)
	cfg.DataDir = t.TempDir()
	cfg.APIKey = "fixture"
	client, err := deerflow.Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("bundled Skills prevent Go startup: %v", err)
	}
	listed, err := client.ListSkills(context.Background(), cfg.SkillSelection)
	if err != nil {
		t.Fatalf("bundled Skills were not installed: %v", err)
	}
	installed := map[string]bool{}
	for _, record := range listed {
		if _, duplicate := installed[record.Ref.Name]; duplicate {
			t.Fatalf("duplicate installed bundled Skill: %s", record.Ref.Name)
		}
		installed[record.Ref.Name] = record.Enabled
	}
	assertSkills(installed)
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHostRestartDigestDistinguishesModelAndHostEdits(t *testing.T) {
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	write := func(body string) ConfigSource {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		var cfg deerflow.Config
		connections := 8
		source, err := ApplyConfig(path, &cfg, &connections, nil)
		if err != nil {
			t.Fatalf("ApplyConfig failed: %v", err)
		}
		return source
	}

	base := write(`config_version: eino-harness-v1
default_model: alpha
local_acp:
  model_name: alpha
  max_active_runs: 2
model_providers:
  - id: p1
    name: ProviderOne
    provider: openai
    api: chat_completions
    base_url: http://127.0.0.1:1/v1
    api_key: k1
models:
  - name: alpha
    provider_id: p1
    model: alpha-wire
`)

	onlyModelChanged := write(`config_version: eino-harness-v1
default_model: beta
local_acp:
  model_name: beta
  max_active_runs: 2
model_providers:
  - id: p1
    name: ProviderOne
    provider: openai
    api: responses
    base_url: http://127.0.0.1:2/v1
    api_key: k2
models:
  - name: alpha
    provider_id: p1
    model: alpha-wire
  - name: beta
    provider_id: p1
    model: beta-wire
    supports_vision: true
`)
	if base.Revision == onlyModelChanged.Revision {
		t.Fatal("expected Revision to change when models changed")
	}
	if base.HostRestartDigest != onlyModelChanged.HostRestartDigest {
		t.Fatalf("expected HostRestartDigest to match for model-only edit: %s vs %s", base.HostRestartDigest, onlyModelChanged.HostRestartDigest)
	}

	nonModelChanged := write(`config_version: eino-harness-v1
default_model: beta
local_acp:
  model_name: beta
  max_active_runs: 4
model_providers:
  - id: p1
    name: ProviderOne
    provider: openai
    api: responses
    base_url: http://127.0.0.1:2/v1
    api_key: k2
models:
  - name: alpha
    provider_id: p1
    model: alpha-wire
  - name: beta
    provider_id: p1
    model: beta-wire
    supports_vision: true
`)
	if nonModelChanged.HostRestartDigest == onlyModelChanged.HostRestartDigest {
		t.Fatal("expected HostRestartDigest to change when local_acp.max_active_runs changed")
	}
}
