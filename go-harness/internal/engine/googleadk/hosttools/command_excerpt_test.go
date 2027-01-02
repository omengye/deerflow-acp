package hosttools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCommandExcerptPreservesDiagnosticsAndSummary(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"state":    "completed",
		"exitCode": 1,
		"stdout": map[string]any{
			"text": strings.Repeat("ok noise line\n", 10) +
				"--- FAIL: TestBroken (0.01s)\n" +
				"    pkg/foo.go:42: expected 1 got 2\n" +
				"FAIL\tgithub.com/example/pkg\t0.100s\n",
		},
		"stderr": map[string]any{
			"text": "error: build failed\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := commandExcerpt(string(raw), 2048)
	if !strings.Contains(got, "stderr:1 error: build failed") ||
		!strings.Contains(got, "--- FAIL: TestBroken") ||
		!strings.Contains(got, "(x10) ok noise line") {
		t.Fatalf("unexpected excerpt:\n%s", got)
	}
}
