package eino

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	openaiapi "github.com/cloudwego/eino-ext/components/model/openai"
	openaisdk "github.com/meguminnnnnnnnn/go-openai"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type windowObservation struct {
	store harness.WindowStore
	key   string
	high  atomic.Int64
}

func (e *Engine) effectiveWindow(ctx context.Context, snap ModelCatalog, model string) (int, *windowObservation) {
	declared := snap.ContextWindows[model]
	if e.config.WindowStore == nil || snap.ChatModelInjected || envDisabled("DEERFLOW_MODEL_WINDOW_LEARNING") {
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

var maximumContextSize = regexp.MustCompile(`(?i)maximum context length (?:is |of )?([0-9][0-9,]*)\s*tokens?\b`)
var rejectedInputSize = regexp.MustCompile(`(?i)(?:prompt is too long:\s*|(?:requested|input(?: token count)?|resulted in)[:= ]+)([0-9][0-9,]*)\s*tokens?\b`)

func rejectedWindowSize(err error, estimate int64) int64 {
	if !providerContextOverflow(err) {
		return 0
	}
	var api *openaiapi.APIError
	var req *openaisdk.RequestError
	var msg string
	if errors.As(err, &api) {
		msg = api.Message
	} else if errors.As(err, &req) {
		msg = string(req.Body)
	}
	if found := maximumContextSize.FindStringSubmatch(msg); found != nil {
		if n, err := strconv.ParseInt(strings.ReplaceAll(found[1], ",", ""), 10, 64); err == nil && n >= 4096 && n <= 16_000_000 {
			return n
		}
	}
	if found := rejectedInputSize.FindStringSubmatch(msg); found != nil {
		n, parseErr := strconv.ParseInt(strings.ReplaceAll(found[1], ",", ""), 10, 64)
		if parseErr == nil && n >= 4096 && n <= 16_000_000 {
			return n
		}
	}
	// Do not turn a tiny request with an invalid output reservation into a
	// permanent input cap. Opaque rejections need a substantial input.
	if estimate >= 32000 && estimate <= 16_000_000 {
		return estimate
	}
	return 0
}

func (w *windowObservation) record(ctx context.Context, r *modelReservation, complete bool, cause error) {
	accepted := complete && cause == nil && r.known
	var n int64
	if accepted {
		n = r.usage.InputTokens
		if n <= w.high.Load() {
			return
		}
	} else {
		n = rejectedWindowSize(cause, r.input)
		if n == 0 {
			return
		}
	}
	bounded, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if w.store.ObserveWindow(bounded, w.key, n, accepted) == nil && accepted {
		for old := w.high.Load(); old < n; old = w.high.Load() {
			if w.high.CompareAndSwap(old, n) {
				break
			}
		}
	}
}
