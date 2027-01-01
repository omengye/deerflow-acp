package host

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type windowObservation struct {
	store harness.WindowStore
	key   string
	high  atomic.Int64
}

func (e *Engine) effectiveWindow(ctx context.Context, snap ModelCatalog, model string) (int, *windowObservation) {
	declared := snap.ContextWindows[model]
	if e.config.WindowStore == nil || envDisabled("DEERFLOW_MODEL_WINDOW_LEARNING") {
		return declared, nil
	}
	api := snap.API
	if route, ok := snap.ModelRoutes[model]; ok {
		api = route.API
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", providerCircuitKey(snap, model), api, declared))))
	w := &windowObservation{store: e.config.WindowStore, key: key}
	bounded, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	success, failed, err := w.store.WindowBounds(bounded, key)
	if err != nil {
		return declared, w
	}
	w.high.Store(success)
	if failed < 4096 || failed > 16_000_000 || success >= failed {
		return declared, w
	}
	limit := int(max(success, failed*85/100))
	if declared > 0 {
		limit = min(declared, limit)
	}
	return limit, w
}
