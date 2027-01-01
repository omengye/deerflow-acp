package googleadk

import (
	"context"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func TestModelDrainInputBinding(t *testing.T) {
	req := &model.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("original", genai.RoleUser)}}
	d := &modelDrain{draining: func() bool { return true }}
	if err := d.before(req); err != nil {
		t.Fatal(err)
	}
	d.canceled("invocation")
	if !d.interrupted || d.input == "" {
		t.Fatal("missing interrupted request")
	}
	d.wanted = d.input
	req.Contents = append(req.Contents, req.Contents[0])
	if err := d.before(req); !errors.Is(err, harness.ErrExecutionUnresumable) || d.interrupted {
		t.Fatalf("duplicated prompt admitted: %v", err)
	}
	req.Contents = req.Contents[:1]
	if err := d.before(req); err != nil || d.wanted != "" {
		t.Fatalf("unchanged request rejected: %v", err)
	}
	d.draining = func() bool { return false }
	d.canceled("invocation")
	if d.interrupted || onlyModelCancellation(errors.Join(context.Canceled, harness.ErrReceiptConflict)) {
		t.Fatal("ordinary cancellation or joined failure treated as a drain")
	}
}
