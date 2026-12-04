package client

import (
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func childEnvironment(extra map[string]string) []string {
	return agentEnvironment(extra, harness.NetworkConfig{})
}

func agentEnvironment(extra map[string]string, policy harness.NetworkConfig) []string {
	return environmentFor(runtime.GOOS, os.LookupEnv, extra, policy.Proxy)
}

// An agent receives a copy of the host's explicit network policy. Keep
// credentials out of its stored configuration, task state and process argv.
func environmentFor(platform string, lookup func(string) (string, bool), extra map[string]string, proxy harness.ProxyConfig) []string {
	windows := platform == "windows"
	allowed := []string{"PATH", "SystemRoot", "WINDIR", "TEMP", "TMP", "HOME", "USERPROFILE", "LANG", "LC_ALL"}
	if windows {
		allowed = append(allowed, "PATHEXT", "ComSpec", "LOCALAPPDATA", "APPDATA")
	}
	values := map[string]string{}
	set := func(key, value string) {
		if windows {
			key = strings.ToUpper(key)
		}
		values[key] = value
	}
	for _, key := range allowed {
		if value, present := lookup(key); present {
			set(key, value)
		}
	}
	proxies := map[string]string{}
	if proxy.Enabled {
		proxies["http_proxy"], proxies["https_proxy"] = proxy.URL, proxy.URL
		proxies["no_proxy"] = strings.Join(proxy.NoProxy, ",")
		if strings.HasPrefix(strings.ToLower(proxy.URL), "socks5") {
			proxies["all_proxy"] = proxy.URL
		}
	}
	// Resolve a case collision deterministically. Windows users typically
	// configure uppercase keys; Unix clients prefer their lowercase spelling.
	explicit := map[string]string{}
	for _, key := range slices.Sorted(maps.Keys(extra)) {
		lower := strings.ToLower(key)
		switch lower {
		case "http_proxy", "https_proxy", "all_proxy", "no_proxy":
			preferred := lower
			if windows {
				preferred = strings.ToUpper(lower)
			}
			if _, present := explicit[lower]; !present || key == preferred {
				explicit[lower] = extra[key]
			}
		default:
			set(key, extra[key])
		}
	}
	// Per-agent ALL_PROXY also replaces inherited per-scheme defaults;
	// explicit per-scheme entries, including empty values, win last.
	if all, ok := explicit["all_proxy"]; ok && proxy.Enabled {
		proxies["http_proxy"], proxies["https_proxy"] = all, all
	}
	maps.Copy(proxies, explicit)
	for key, value := range proxies {
		set(key, value)
		if !windows {
			set(strings.ToUpper(key), value)
		}
	}
	result := make([]string, 0, len(values))
	for _, key := range slices.Sorted(maps.Keys(values)) {
		result = append(result, key+"="+values[key])
	}
	return result
}
