package desktopconfig

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	deerflow "github.com/omengye/deerflow-acp/go-harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/launch"
)

func TestDesktopACPProbeUsesSavedProxyAndBypass(t *testing.T) {
	const endpoint = "socks5://proxy-user:probe-only@127.0.0.1:9000"
	const rotated = "socks5://proxy-user:rotated-fixture@127.0.0.1:9000"
	if os.Getenv("DEERFLOW_TEST_ACP_PROBE") == "1" {
		// The fixture sends no private value back through the ACP connection.
		proxy, bypass := os.Getenv("HTTPS_PROXY"), os.Getenv("NO_PROXY")
		version := ""
		switch {
		case proxy == endpoint && bypass == "localhost,internal.example":
			version = "initial"
		case proxy == rotated && bypass == "localhost,internal.example":
			version = "credential-update"
		case proxy == rotated && bypass == "localhost,changed.example":
			version = "bypass-update"
		}
		if version == "" || os.Getenv("ALL_PROXY") != proxy {
			os.Exit(21)
		}
		var request struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		line, err := bufio.NewReader(os.Stdin).ReadBytes('\n')
		if err != nil || json.Unmarshal(line, &request) != nil || request.Method != "initialize" {
			os.Exit(22)
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{"protocolVersion": 1, "agentInfo": map[string]string{"name": "fixture", "version": version}}})
		os.Exit(0)
	}
	o := setup(t)
	doc := run(t, o, "snapshot", nil)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestDesktopACPProbeUsesSavedProxyAndBypass$"}
	rows := doc["external_agents"].([]agentRow)
	rows[0].Enabled, rows[0].Command, rows[0].Args = true, exe, args
	doc["external_agents"] = rows
	proxy := networkProxy(doc)
	proxy["enabled"], proxy["url"], proxy["no_proxy"] = true, endpoint, []string{"localhost", "internal.example"}
	saved := run(t, o, "save", doc)
	s := service{config: o.Config, userData: o.UserData}
	entries, _, err := s.agentEntries()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries["agy"]
	entry.Env = map[string]string{"DEERFLOW_TEST_ACP_PROBE": "1"}
	entries["agy"] = entry
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err = writeAtomic(s.agentFile(), raw); err != nil {
		t.Fatal(err)
	}
	row, _ := json.Marshal(saved["external_agents"].([]agentRow)[0])
	saved = run(t, o, "snapshot", nil)
	var lastRevision any
	for _, step := range []struct{ name, url, bypass string }{
		{"initial", endpoint, "internal.example"},
		{"credential-update", rotated, "internal.example"},
		{"bypass-update", rotated, "changed.example"},
	} {
		proxy = networkProxy(saved)
		proxy["url"], proxy["no_proxy"] = step.url, []string{"localhost", step.bypass}
		saved = run(t, o, "save", saved)
		var cfg deerflow.Config
		var connections int
		source, err := launch.ApplyConfig(o.Config, &cfg, &connections, nil)
		if err != nil {
			t.Fatal(err)
		}
		if source.Revision != saved["config_revision"] || source.Revision == lastRevision || cfg.Network.Proxy.URL != step.url || strings.Join(cfg.Network.Proxy.NoProxy, ",") != "localhost,"+step.bypass {
			t.Fatalf("%s: daemon configuration did not load the updated revision", step.name)
		}
		lastRevision = source.Revision
		res, err := Run(o, "test-acp-agent", row)
		if err != nil {
			t.Fatal(err)
		}
		result := fmt.Sprint(res)
		if !strings.Contains(result, step.name) || strings.Contains(result, "probe-only") || strings.Contains(result, "rotated-fixture") {
			t.Fatalf("%s: proxy result mismatched or included credentials", step.name)
		}
	}
}

func TestDesktopACPAgentLifecycle(t *testing.T) {
	options := setup(t)
	doc := run(t, options, "snapshot", nil)
	rows := doc["external_agents"].([]agentRow)
	if len(rows) != 1 || rows[0].Name != "agy" || rows[0].Enabled || rows[0].Workspace != "session" || doc["external_agents_effective_revision"] != "disabled" {
		t.Fatalf("preset: %+v", rows)
	}
	command, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rows[0].Command, rows[0].Enabled = command, true
	doc["external_agents"] = rows
	saved := run(t, options, "save", doc)
	file := filepath.Join(options.UserData, "config", "acp-agents.json")
	entries, revision, err := launch.ReadACPAgentEntries(file)
	if err != nil {
		t.Fatal(err)
	}
	if !entries["agy"].Active() || entries["agy"].WorkspaceMode != "session" || revision != saved["external_agents_effective_revision"] {
		t.Fatal("saved state does not match launch state")
	}
	policy := run(t, options, "bridge-policy", nil)
	if policy["acp_agents_config"] != file {
		t.Fatalf("missing ACP launch policy: %v", policy)
	}
	rows[0].Enabled = false
	saved["external_agents"] = rows
	_ = run(t, options, "save", saved)
	if p := run(t, options, "bridge-policy", nil); p["acp_agents_config"] != nil {
		t.Fatal("disabled agent remained visible")
	}
	agents, err := launch.LoadACPAgentsConfig(file)
	if err != nil || len(agents) != 0 {
		t.Fatalf("disabled agent: %v %v", agents, err)
	}
	if e, _, err := launch.ReadACPAgentEntries(file); err != nil || e["agy"].Command != command {
		t.Fatal("disable lost the configured executable")
	}
}

func TestDesktopACPAgentRejectsStaleDraftAndUnsavedProbe(t *testing.T) {
	options := setup(t)
	doc := run(t, options, "snapshot", nil)
	file := filepath.Join(options.UserData, "config", "acp-agents.json")
	if err := os.WriteFile(file, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	doc["external_agents_revision"] = ""
	request, _ := json.Marshal(doc)
	if _, err := Run(options, "save", request); err == nil || !strings.Contains(err.Error(), "ACP 配置已变化") {
		t.Fatalf("stale draft error: %v", err)
	}
	command, _ := os.Executable()
	probe, _ := json.Marshal(agentRow{Name: "agy", Command: command, Workspace: "session", Args: []string{"unapproved"}})
	if _, err := Run(options, "test-acp-agent", probe); err == nil || !strings.Contains(err.Error(), "请先保存") {
		t.Fatalf("unexpected probe decision: %v", err)
	}
}
