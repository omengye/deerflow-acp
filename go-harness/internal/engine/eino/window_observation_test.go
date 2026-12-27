package eino

import (
	"context"
	"errors"
	"testing"

	openaiapi "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type windowFixture struct {
	key                string
	accepted, rejected int64
}

func (s *windowFixture) WindowBounds(_ context.Context, k string) (int64, int64, error) {
	if k != s.key {
		return 0, 0, nil
	}
	return s.accepted, s.rejected, nil
}
func (s *windowFixture) ObserveWindow(_ context.Context, k string, n int64, ok bool) error {
	s.key = k
	if ok {
		s.accepted = n
	} else {
		s.rejected = n
	}
	return nil
}
func TestLearnedWindowObservation(t *testing.T) {
	ctx := context.Background()
	store := &windowFixture{}
	e := Engine{config: Config{WindowStore: store}}
	snap := ModelCatalog{Provider: "vendor", BaseURL: "https://one.invalid", ContextWindows: map[string]int{"main": 262144}}
	initial, w := e.effectiveWindow(ctx, snap, "main")
	if initial != 262144 {
		t.Fatal(initial)
	}
	r := &modelReservation{input: 90000, known: true, usage: harness.Usage{InputTokens: 112000}}
	for _, err := range []error{errors.New("prompt is too long: 100000 tokens"), &openaiapi.APIError{HTTPStatusCode: 429, Message: "context_length_exceeded"}, &openaiapi.APIError{HTTPStatusCode: 400, Message: "bad schema"}} {
		w.record(ctx, r, false, err)
	}
	if store.key != "" {
		t.Fatal(store)
	}
	w.record(ctx, r, true, nil)
	w.record(ctx, r, false, &openaiapi.APIError{HTTPStatusCode: 400, Message: "prompt is too long: 130,000 tokens > 128000 maximum"})
	if store.rejected != 130000 || len(store.key) != 64 {
		t.Fatal(store)
	}
	if n, _ := e.effectiveWindow(ctx, snap, "main"); n != 112000 {
		t.Fatal(n)
	}
	for i := 0; i < 3; i++ {
		other := snap
		switch i {
		case 0:
			other.BaseURL += "/v2"
		case 1:
			other.API = harness.ModelAPIResponses
		case 2:
			other.Provider = "second"
		}
		if n, _ := e.effectiveWindow(ctx, other, "main"); n != initial {
			t.Fatal(n)
		}
	}
}
