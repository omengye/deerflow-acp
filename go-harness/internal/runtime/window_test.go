package runtime

import (
	"context"
	"strings"
	"sync"
	"testing"
)

func TestWindowBoundsConcurrentAndExpired(t *testing.T) {
	s, native := newSessionTestStore(t)
	ctx := context.Background()
	key := strings.Repeat("a", 64)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if err := s.ObserveWindow(ctx, key, int64(10000+i), true); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := s.ObserveWindow(ctx, key, 14000, false); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStore(ctx, native.DB())
	if err != nil {
		t.Fatal(err)
	}
	if a, r, err := reopened.WindowBounds(ctx, key); err != nil || a != 10007 || r != 14000 {
		t.Fatal(a, r, err)
	}
	if _, err = native.DB().Exec("UPDATE harness_window_bounds SET rejected_at=1"); err != nil {
		t.Fatal(err)
	}
	if a, r, err := s.WindowBounds(ctx, key); err != nil || a != 10007 || r != 0 {
		t.Fatal(a, r, err)
	}
	if err := s.ObserveWindow(ctx, key, 18000, false); err != nil {
		t.Fatal(err)
	}
	if err := s.ObserveWindow(ctx, key, 19000, true); err != nil {
		t.Fatal(err)
	}
	if a, r, err := s.WindowBounds(ctx, key); err != nil || a != 19000 || r != 0 {
		t.Fatal(a, r, err)
	}
}
