package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestModelStreamPublicStopReason(t *testing.T) {
	for _, reason := range []harness.ModelStreamStop{harness.StopToolInputLoop, harness.StopReasoningLoop, harness.StopFirstTokenTimeout, harness.StopHeartbeatTimeout, harness.StopProgressTimeout} {
		err := fmt.Errorf("private arguments: %w", reason)
		rpc := executionUpdateError(err)
		data, ok := rpc.Data.(map[string]any)
		raw, _ := json.Marshal(rpc)
		if !ok || rpc.Code != -32026 || data["kind"] != "model_stream_stopped" || data["reason"] != string(reason) || data["automaticReplay"] != false || strings.Contains(string(raw), "private") {
			t.Fatalf("unsafe public error: %s", raw)
		}
		expected := executionUpdateError(harness.ErrReconciliationRequired)
		if recovery := executionUpdateError(errors.Join(err, harness.ErrReconciliationRequired)); recovery.Code != expected.Code {
			t.Fatal("stream failure hid pending reconciliation")
		}
	}
}
