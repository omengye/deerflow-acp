package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestWebFetchInheritsUnifiedProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "page.invalid" {
			t.Errorf("wrong target %s", r.URL.Host)
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "fetched through shared proxy")
	}))
	defer proxy.Close()
	policy := harness.NetworkConfig{Proxy: harness.ProxyConfig{Enabled: true, URL: proxy.URL}}
	service, err := newWebService(harness.BuiltinToolConfig{Name: "web_fetch"}, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer service.client.CloseIdleConnections()
	content, err := service.fetch(context.Background(), webFetchInput{URL: "http://page.invalid"})
	if err != nil || !strings.Contains(content, "fetched through shared proxy") {
		t.Fatal(content, err)
	}
}

func TestWebFetchReadablePages(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<article><a href="/large-navigation-url">北京</a><p>通州晴转多云</p></article>`)
	}))
	defer origin.Close()
	s, err := newWebService(harness.BuiltinToolConfig{Name: "web_fetch", MaxOutputChars: 6})
	if err != nil {
		t.Fatal(err)
	}
	defer s.client.CloseIdleConnections()
	in := webFetchInput{URL: origin.URL, TextOnly: true}
	body, err := s.fetch(t.Context(), in)
	if err != nil || !strings.Contains(body, "北京\n\n通州\n\n[truncated] next_offset=6") {
		t.Fatalf("first page %q, %v", body, err)
	}
	in.Offset = 6
	body, err = s.fetch(t.Context(), in)
	if err != nil || !strings.HasSuffix(body, "晴转多云") {
		t.Fatalf("second page %q, %v", body, err)
	}
	in.Offset = 100
	if body, err = s.fetch(t.Context(), in); err != nil || !strings.HasSuffix(body, "[end of page]") {
		t.Fatalf("end %q, %v", body, err)
	}
	in.Offset = -1
	if _, err = s.fetch(t.Context(), in); err == nil {
		t.Fatal("negative offset accepted")
	}
}
