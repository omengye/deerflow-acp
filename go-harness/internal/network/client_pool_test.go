package network

import (
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestNewClientReusesTransportPerPolicy(t *testing.T) {
	cfg := harness.NetworkConfig{}
	c1, err := NewClient(cfg, "", true)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := NewClient(cfg, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if c1.Transport != c2.Transport {
		t.Fatal("expected identical *http.Transport for identical network policy")
	}
	c3, err := NewClient(cfg, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if c1.Transport == c3.Transport {
		t.Fatal("expected distinct *http.Transport for distinct inheritEnvironment setting")
	}
}
