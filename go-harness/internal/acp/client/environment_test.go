package client

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func TestChildProxyEnvironmentPlatforms(t *testing.T) {
	host := map[string]string{"HTTP_PROXY": "http://unrelated.invalid", "NO_PROXY": "host-only", "PATH": "/bin", "PATHEXT": ".EXE", "ComSpec": "cmd.exe"}
	lookup := func(key string) (string, bool) { value, ok := host[key]; return value, ok }
	proxy := harness.ProxyConfig{Enabled: true, URL: "socks5h://user:pass@127.0.0.1:9000", NoProxy: []string{"localhost", ".office", "10.0.0.0/8"}}
	for _, platform := range []string{"windows", "linux"} {
		t.Run(platform, func(t *testing.T) {
			read := func(extra map[string]string, p harness.ProxyConfig) map[string]string {
				result := map[string]string{}
				for _, line := range environmentFor(platform, lookup, extra, p) {
					key, value, _ := strings.Cut(line, "=")
					if _, ok := result[key]; ok {
						t.Fatal("duplicate key", key)
					}
					result[key] = value
				}
				return result
			}
			all := read(nil, proxy)
			if all["HTTPS_PROXY"] != proxy.URL || all["HTTP_PROXY"] != proxy.URL || all["ALL_PROXY"] != proxy.URL || all["NO_PROXY"] != "localhost,.office,10.0.0.0/8" {
				t.Fatal("configured proxies or bypass not inherited")
			}
			mixed := read(map[string]string{"HTTP_PROXY": "upper", "http_proxy": "lower", "NO_PROXY": "", "All_Proxy": "general"}, proxy)
			if mixed["HTTPS_PROXY"] != "general" || mixed["NO_PROXY"] != "" {
				t.Fatal("agent overrides lost")
			}
			if platform == "windows" {
				if _, dup := mixed["http_proxy"]; dup || mixed["HTTP_PROXY"] != "upper" || mixed["PATHEXT"] != ".EXE" || mixed["COMSPEC"] != "cmd.exe" {
					t.Fatal("Windows lookup/overrides not canonical")
				}
			} else if mixed["HTTP_PROXY"] != "lower" || mixed["http_proxy"] != "lower" || all["all_proxy"] != proxy.URL {
				t.Fatal("Unix proxy aliases diverged")
			}
			off := proxy
			off.Enabled = false
			for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY"} {
				if _, ok := read(nil, off)[key]; ok {
					t.Fatalf("disabled setting inherited %s", key)
				}
			}
			http := proxy
			http.URL = "https://example.invalid:8443"
			if _, ok := read(nil, http)["ALL_PROXY"]; ok {
				t.Fatal("HTTP proxy leaked a SOCKS fallback")
			}
		})
	}
}

func TestExternalRunAndProbeUseSameProxy(t *testing.T) {
	const proxyURL = "http://proxy-user:fixture-password@example.invalid:9000"
	if os.Getenv("DEERFLOW_PROXY_TEST") == "1" {
		if os.Getenv("https_proxy") != proxyURL || os.Getenv("NO_PROXY") != "localhost,corp.test" {
			os.Exit(11)
		}
		helperAgent()
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	policy := harness.NetworkConfig{Proxy: harness.ProxyConfig{Enabled: true, URL: proxyURL, NoProxy: []string{"localhost", "corp.test"}}}
	cfg := Config{Command: executable, Args: []string{"-test.run=^TestExternalRunAndProbeUseSameProxy$"}, Env: map[string]string{"DEERFLOW_PROXY_TEST": "1"}, Network: policy}
	persisted, _ := json.Marshal(cfg)
	if strings.Contains(string(persisted), "fixture-password") {
		t.Fatal("serialized proxy credentials")
	}
	workspace := testutil.CanonicalTempDir(t)
	if _, err = Probe(context.Background(), cfg, workspace); err != nil {
		t.Fatal(err)
	}
	tool, err := ToolForContext(context.Background(), t.TempDir(), harness.Session{ID: "parent", CWD: workspace}, map[string]harness.ACPAgentConfig{"agy": {Command: executable, Args: cfg.Args, Env: cfg.Env, WorkspaceMode: "session"}}, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tool.InvokableRun(context.Background(), `{"agent":"agy","prompt":"inspect"}`); err != nil {
		t.Fatal(err)
	}
}
