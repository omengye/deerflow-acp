package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
)

func TestUnsettledBudgetReturnsPublicExecutionRecovery(t *testing.T) {
	err := errors.Join(budget.ErrUnknown, &budget.PersistenceError{Operation: "settle", Err: errors.New("fixture-secret in private/workspace")})
	rpc := executionUpdateError(err)
	encoded, marshalErr := json.Marshal(rpc)
	if marshalErr != nil || rpc.Code != executionUnresumableCode || rpc.Data == nil || !strings.Contains(rpc.Message, "execution records were preserved") || strings.Contains(rpc.Message, "review") {
		t.Fatalf("missing public recovery guidance: %s %v", encoded, marshalErr)
	}
	if strings.Contains(string(encoded), "fixture-secret") || strings.Contains(string(encoded), "private/workspace") {
		t.Fatalf("private settlement diagnostic exposed: %s", encoded)
	}
}

func TestSubagentLeaseAndCleanupRecoveryRespectDurableOutcome(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		kind string
	}{
		{harness.ErrSubagentLeaseLost, subagentLeaseLostCode, "subagent_lease_lost"},
		{errors.Join(harness.ErrSubagentLeaseLost, budget.ErrUnknown), executionUnresumableCode, "execution_unresumable"},
		{errors.Join(harness.ErrSubagentLeaseLost, harness.ErrExecutionCleanupPending), executionCleanupCode, "execution_cleanup_pending"},
	} {
		err := &executionResultError{cause: errors.Join(tc.err, errors.New("private diagnostic")), state: &harness.ExecutionState{
			SessionID: "chat", RunID: "run", Status: harness.ExecutionSuspending, Version: 8, BlockedReason: "private diagnostic",
		}}
		rpc := executionUpdateError(err)
		data := rpc.Data.(map[string]any)
		encoded, _ := json.Marshal(rpc)
		if rpc.Code != tc.code || data["kind"] != tc.kind || data["getMethod"] != getExecutionMethod || data["automaticReplay"] != false || strings.Contains(string(encoded), "private") {
			t.Fatalf("wrong recovery error: %s", encoded)
		}
		if summary := data["execution"].(map[string]any); summary["runId"] != "run" || summary["version"] != int64(8) || summary["resumable"] != false {
			t.Fatalf("wrong recovery summary: %+v", summary)
		}
	}
}
