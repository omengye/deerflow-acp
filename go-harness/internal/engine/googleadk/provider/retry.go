package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/openai/openai-go/v3/option"
	"github.com/tidwall/sjson"
)

// The SDK has retries disabled. We may repeat a rejected request only
// before exposing any HTTP success body to ADK. In particular an error
// reading a 200 stream is always terminal, even before its first delta.
func (g *guard) dispatch(a *attempt, r *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	m := g.metrics
	if m == nil || m.Retry == nil {
		return a.dispatch(r, next, g.policy)
	}
	if r.GetBody == nil {
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return nil, err
		}
		setBody(r, body)
	}
	for retry := 0; ; retry++ {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		resp, err := a.dispatch(r, next, g.policy)
		var status int
		if resp != nil {
			status = resp.StatusCode
		}
		limit := 6
		delay := min(2*time.Second<<retry, time.Minute)
		switch {
		case err != nil:
			if resp != nil || !errors.Is(modelError(err), harness.ErrModelUnavailable) {
				return resp, err
			}
		case status == http.StatusTooManyRequests:
			limit = 3
			delay = time.Second << retry
		case status == 500 || status == 502 || status == 503 || status == 504 || status == 529:
		default:
			return resp, err
		}
		if retry >= limit || r.Context().Err() != nil || a.raw.Len() != 0 {
			return resp, err
		}
		if resp != nil {
			resp.Body.Close()
		}
		cap, err := m.Retry(r.Context(), status, retry+1, limit, delay)
		if err != nil {
			return nil, err
		}
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		// A previous rejection may have consumed part of the remaining
		// allowance. Respect the new cap on this physical request as well.
		r = r.Clone(r.Context())
		body, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		if cap <= 0 {
			r.Body = body
			continue
		}
		raw, err := io.ReadAll(body)
		body.Close()
		if err != nil {
			return nil, err
		}
		field := "max_completion_tokens"
		if g.responses {
			field = "max_output_tokens"
		} else if g.legacy {
			field = "max_tokens"
		}
		raw, err = sjson.SetBytes(raw, field, cap)
		if err != nil {
			return nil, err
		}
		setBody(r, raw)
	}
}

func (g *guard) recordFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if g.metrics != nil && g.metrics.Failure != nil {
		g.metrics.Failure(err)
	}
	return err
}
