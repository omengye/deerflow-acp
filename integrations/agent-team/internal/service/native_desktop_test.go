//go:build desktop_integration

package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
)

func TestNativeDesktopWorkflow(t *testing.T) {
	for _, permission := range []string{config.PermissionAsk, config.PermissionAuto, config.PermissionFull} {
		t.Run(permission, func(t *testing.T) { desktopWorkflow(t, "", permission) })
	}
}

func TestDesktopKeyboard(t *testing.T) {
	if os.Getenv("DEERFLOW_TEST_WAKU_DAEMON") == "" {
		t.Skip("set DEERFLOW_TEST_WAKU_DAEMON to the waku-daemon executable")
	}
	for _, lang := range []string{"en", "zh-CN"} {
		t.Run(lang, func(t *testing.T) { desktopWorkflow(t, lang, config.PermissionAsk) })
	}
}

func desktopWorkflow(t *testing.T, lang, permission string) {
	desktop := os.Getenv("DEERFLOW_TEST_DESKTOP")
	if desktop == "" {
		t.Skip("set DEERFLOW_TEST_DESKTOP to the waku --lib test executable")
	}
	bridge, daemon, cli, cfgbin := os.Getenv("DEERFLOW_TEST_BRIDGE"), os.Getenv("DEERFLOW_TEST_GO_DAEMON"), os.Getenv("DEERFLOW_TEST_TEAM_MCP"), os.Getenv("DEERFLOW_TEST_CONFIG")
	for _, bin := range []string{desktop, bridge, daemon, cli, cfgbin} {
		if !filepath.IsAbs(bin) {
			t.Fatal("absolute fixture binary required")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Minute)
	defer cancel()
	root := t.TempDir()
	for _, d := range []string{"runtime", "data", "resources", "profile", "project/docs"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("isolated.fixture", "test only")
	write("project/docs/report.md", "total 41")
	write("project/docs/private.md", "untouched")
	model := nativeModel(t, "ok")
	defer model.Close()
	var searches, fetches atomic.Int32
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/tools/fetch" {
			fetches.Add(1)
			var req struct{ URL string }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL != citation {
				t.Error("unexpected fetch target")
			}
			fmt.Fprint(w, `{"title":"Test","content":"Fetch proof"}`)
			return
		}
		searches.Add(1)
		fmt.Fprint(w, `{"results":[{"url":"https://research.example/source","title":"Verified report","content":"Sample evidence"}]}`)
	}))
	defer search.Close()
	configName, dataDir, profile := "config.yaml", filepath.Join(root, "data"), filepath.Join(root, "profile")
	if lang != "" {
		// The native desktop and its Bridge must select the same portable store.
		profile = filepath.Join(root, "user-data")
		configName = "user-data/config/config.yaml"
		dataDir = filepath.Join(profile, "config/go-harness-state")
		if err := os.MkdirAll(dataDir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	yaml, toml := filepath.Join(root, configName), filepath.Join(root, "agent-team.toml")
	write(configName, `config_version: eino-harness-v1
local_acp:
  permission_mode: auto
  session_cleanup_enabled: false
models:
  - name: fixture
    provider: openai
    model: fixture
    api_key: fixture
    base_url: `+model.URL+`/v1
    context_window: 131072
default_model: fixture
subagents:
  enabled: false
  custom_agents:
    architect:
      usage: team_only
      description: Local architect
      system_prompt: Design and inspect the project
      tools: null
    keyboard-role:
      usage: team_only
      description: Inherit host tools
      system_prompt: Work on the requested task
      tools: null
tools:
  - name: web_search
  - name: web_fetch
  - name: read_file
  - name: str_replace
  - name: write_file
  - name: glob
  - name: grep
  - name: ls
search:
  default_provider: searxng
  fetch_provider: deepseek
  providers:
    deepseek:
      api_key: test-only
      base_url: `+search.URL+`
    searxng:
      base_url: `+search.URL+`
skills:
  enabled: false
summarization:
  enabled: false
memory:
  enabled: false
`)
	write("agent-team.toml", fmt.Sprintf(`database = %q
mcp_command = %q
[profiles.desktop]
bridge = %q
daemon = %q
config = %q
runtime_dir = %q
data_dir = %q
workspace = %q
permission = %q
start_timeout_seconds = 45
`, filepath.Join(root, "team.db"), cli, bridge, daemon, yaml, filepath.Join(root, "runtime"), dataDir, filepath.Join(root, "project"), permission))
	defer func() {
		_ = exec.Command(bridge, "--stop-daemon", "--config", yaml, "--runtime-dir", filepath.Join(root, "runtime")).Run()
	}()
	// Canonicalize the fresh fixture once, before launching its daemon.
	configRequest := func(op string, input []byte) []byte {
		cmd := exec.CommandContext(ctx, cfgbin, "--config", yaml, "--user-data", profile, "--resources", filepath.Join(root, "resources"), op)
		cmd.Stdin = bytes.NewReader(input)
		data, err := cmd.Output()
		var envelope struct {
			OK    bool
			Data  json.RawMessage
			Error string
		}
		if json.Unmarshal(data, &envelope) != nil || err != nil || !envelope.OK {
			t.Fatalf("%s: %v %s", op, err, envelope.Error)
		}
		return envelope.Data
	}
	configRequest("save", configRequest("snapshot", nil))
	cfg, err := config.Load(toml)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serviceCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- service.New(cfg, st, nil, nil).Run(serviceCtx) }()
	defer func() { stop(); <-done }()
	if lang != "" {
		cmd := exec.CommandContext(ctx, desktop, "--ignored", "--nocapture", "team_keyboard_native")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "DEERFLOW_DESKTOP_FIXTURE="+root, "DEER_FLOW_PORTABLE_ROOT="+root,
			"DEERFLOW_USER_DATA="+filepath.Join(root, "user-data"), "AGENT_TEAM_CONFIG="+toml,
			"AGENT_TEAM_BIN="+cli, "DEERFLOW_ACP_BIN="+bridge, "DEERFLOW_TEST_LANG="+lang)
		out, err := cmd.CombinedOutput()
		t.Logf("desktop controls: %.5000s", out)
		if err != nil || !bytes.Contains(out, []byte("1 passed")) || !bytes.Contains(out, []byte("keyboard complete")) {
			t.Fatalf("keyboard workflow failed: %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(root, "project/docs/private.md")); err != nil || string(b) != "untouched" {
			t.Fatal("ungranted file changed")
		}
		return
	}
	cmd := exec.CommandContext(ctx, desktop, "--ignored", "--nocapture", "desktop_preset_native_workflow")
	cmd.Env = append(os.Environ(), "DEERFLOW_DESKTOP_FIXTURE="+root)
	out, err := cmd.CombinedOutput()
	t.Logf("desktop client: %.3000s", out)
	if err != nil || !bytes.Contains(out, []byte("1 passed")) || searches.Load() != 2 || fetches.Load() != 1 {
		t.Fatalf("desktop workflow %v, searches %d, fetches %d", err, searches.Load(), fetches.Load())
	}
	t.Logf("verified desktop searches=%d fetches=%d (including research workflow)", searches.Load(), fetches.Load())
	db := readOnlyDatabase(t, cfg.Database)
	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM team_approvals WHERE state='waiting'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("pending approvals %d: %v", n, err)
	}
	wantAuto := 0
	if permission != config.PermissionAsk {
		// Two edits, a report, two web searches and a fetch.
		wantAuto = 6
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE kind='auto_approved' AND status IN ('str_replace','web_search','web_fetch','write_file')").Scan(&n); err != nil || n != wantAuto {
		t.Fatalf("automatic tool approvals %d, want %d: %v", n, wantAuto, err)
	}
	t.Logf("verified %d automatic tool approvals, no pending prompts", n)
	host := readOnlyDatabase(t, filepath.Join(root, "data", "harness.db"))
	if err := host.QueryRowContext(ctx, "SELECT count(*) FROM harness_executions WHERE status='waiting_input'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("pending executions %d: %v", n, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "project/docs/private.md")); err != nil || string(data) != "untouched" {
		t.Fatal("ungranted file changed")
	}
	if data, err := os.ReadFile(filepath.Join(root, "project/docs/research.md")); err != nil || string(data) != reportText() {
		t.Fatal("report content mismatch")
	}
}
