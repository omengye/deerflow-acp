package provider

import (
	"errors"
	"fmt"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestContextRejectedRequiresOnlyHTTPRejection(t *testing.T) {
	rejected := &httpFailure{status: 400, cause: harness.ErrContextLimit}
	if !ContextRejected(fmt.Errorf("request: %w", rejected)) {
		t.Fatal("rejection lost")
	}
	for _, err := range []error{nil, harness.ErrContextLimit, errors.Join(rejected, errors.New("persistence failed")), &httpFailure{status: 400}, harness.ErrModelUnavailable} {
		if ContextRejected(err) {
			t.Fatalf("unsafe retry for %v", err)
		}
	}
}
