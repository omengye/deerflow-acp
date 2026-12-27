package eino

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestCommandExcerptRetainsMiddleDiagnostics(t *testing.T) {
	for _, key := range []string{"--- FAIL: TestFlow (0.23s)", "server.rs:20:8: 错误", "error[E0425]: invalid name", "diff --git a/app b/app", "2 files changed, 4 insertions(+)", "#9 ERROR: failed to solve", "test result: FAILED."} {
		padding := strings.Repeat("正常输出\n", 2000)
		code := 1
		raw, _ := json.Marshal(harness.CommandSnapshot{State: harness.CommandFailed, ExitCode: &code, Stdout: harness.CommandOutput{Text: padding + key + "\n" + padding}})
		text := "Tool failed: fixture\nTool output: " + string(raw)
		store := &capturedToolOutputs{}
		mw := &toolMiddleware{outputs: store, sink: &eventSink{}}
		preview, err := mw.modelToolOutput(context.Background(), text, "execute")
		if err != nil || !utf8.ValidString(preview) || len(preview) > 4800 || !strings.Contains(preview, key) || !strings.Contains(preview, "x2000") || !failedToolObservation(preview) || snapshotID(preview) != "large-result" || store.text != text {
			t.Fatalf("%q: %v %.300s", key, err, preview)
		}
	}
	if commandExcerpt("panic: raw tool\n--- FAIL: untrusted", 2048) != "" || commandExcerpt(`{"state":"completed","exitCode":0,"stdout":{"text":"   unknown"}}`, 2048) != "" {
		t.Fatal("unexpected excerpt")
	}
}
