package desktopconfig

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestModelsDevUsesSavedProxyForFixedHTTPSDestination(t *testing.T) {
	options := setup(t)
	doc := run(t, options, "snapshot", nil)
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodConnect || r.Host != "models.dev:443" || r.Header.Get("Proxy-Authorization") == "" || r.Header.Get("Authorization") != "" {
			t.Error("catalog must use the authenticated proxy tunnel to models.dev")
		}
		http.Error(w, "private proxy diagnostic", http.StatusForbidden)
	}))
	defer proxy.Close()
	t.Setenv("CATALOG_TEST_PROXY", strings.Replace(proxy.URL, "://", "://fixture:secret@", 1))
	networkProxy(doc)["enabled"], networkProxy(doc)["url"] = true, "$CATALOG_TEST_PROXY"
	run(t, options, "save", doc)
	// Neither a caller URL nor a draft network override can change the route.
	input := mustJSON(t, map[string]any{"url": proxy.URL, "network": map[string]any{"proxy": map[string]any{"enabled": false}}})
	_, err := Run(options, "download-models-dev", input)
	if err == nil || calls.Load() != 1 || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private proxy diagnostic") {
		t.Fatalf("proxy failure was not propagated safely (calls=%d, err=%v)", calls.Load(), err)
	}
}

func TestModelsDevProxyBypassAndRevalidation(t *testing.T) {
	const endpoint = "http://catalog.fixture/api.json"
	const etag = `"snapshot"`
	const modified = "Wed, 21 Oct 2015 07:28:00 GMT"
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, _ = writer.Write([]byte(`{"vendor":{"models":{"sample":{}}}}`))
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var atOrigin, atProxy atomic.Int32
	serve := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api.json" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Accept-Encoding") != "gzip" {
			t.Error("unexpected public catalog request")
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", modified)
		if r.Header.Get("If-None-Match") == etag && r.Header.Get("If-Modified-Since") == modified {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atOrigin.Add(1)
		serve(w, r)
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atProxy.Add(1)
		if r.URL.String() != endpoint {
			t.Error("unexpected proxy destination")
		}
		serve(w, r)
	}))
	defer proxy.Close()
	for _, bypass := range []bool{false, true} {
		policy := harness.NetworkConfig{Proxy: harness.ProxyConfig{Enabled: true, URL: proxy.URL}}
		if bypass {
			policy.Proxy.NoProxy = []string{"catalog.fixture"}
		}
		client, err := modelsDevClient(policy)
		if err != nil {
			t.Fatal(err)
		}
		// Resolve the fixture hostname locally while keeping the real proxy selector.
		transport := client.Transport.(*http.Transport)
		dial := transport.DialContext
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address == "catalog.fixture:80" {
				address = origin.Listener.Addr().String()
			}
			return dial(ctx, network, address)
		}
		first, err := fetchModelsDev(t.Context(), client, endpoint, catalogValidators{})
		if err != nil || first.Unchanged || !first.Gzip || !bytes.Equal(first.Body, compressed.Bytes()) {
			t.Fatalf("full catalog: %v", err)
		}
		next, err := fetchModelsDev(t.Context(), client, endpoint, first.Validators)
		client.CloseIdleConnections()
		if err != nil || !next.Unchanged || len(next.Body) != 0 {
			t.Fatalf("conditional catalog: %v", err)
		}
		if !bypass && (atOrigin.Load() != 0 || atProxy.Load() != 2) {
			t.Fatal("catalog bypassed the configured proxy")
		}
	}
	if atProxy.Load() != 2 || atOrigin.Load() != 2 {
		t.Fatal("catalog ignored no_proxy")
	}
}

func TestModelsDevRejectsBadResponsesAndHonorsDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		case "/large":
			w.Header().Set("Content-Length", fmt.Sprint(modelsDevMaxBytes+1))
		case "/304":
			w.WriteHeader(http.StatusNotModified)
		case "/timeout":
			<-r.Context().Done()
		default:
			t.Error("followed catalog redirect")
		}
	}))
	defer server.Close()
	client, err := modelsDevClient(harness.NetworkConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	for _, tc := range []struct{ path, want string }{{"/redirect", "302"}, {"/large", "20 MiB"}, {"/304", "304"}, {"/timeout", "超时"}} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		_, err := fetchModelsDev(ctx, client, server.URL+tc.path, catalogValidators{})
		cancel()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.path, err)
		}
	}
}
