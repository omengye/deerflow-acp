package eino

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/tidwall/gjson"
)

// The SDKs discard SSE comments. Observe framing on the original HTTP
// connection without a second reader, prefetching or changing the SSE bytes.
type modelTransport struct{ base http.RoundTripper }

func (t modelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s := streamFrom(req.Context())
	if s == nil {
		return t.base.RoundTrip(req)
	}
	work, cancel := context.WithCancelCause(req.Context())
	s.start(cancel)
	resp, err := t.base.RoundTrip(req.WithContext(work))
	if err != nil {
		if cause := context.Cause(work); cause != nil {
			err = cause
		}
		s.finish(err)
		return nil, err
	}
	resp.Body = &modelBody{ReadCloser: resp.Body, work: work, stream: s, status: resp.StatusCode}
	return resp, nil
}

const maxControlBytes = 64 << 10

type modelBody struct {
	io.ReadCloser
	work                            context.Context
	stream                          *modelStream
	status                          int
	buf                             []byte
	oversized, sawEvent, errorEvent bool
}

func (b *modelBody) Close() error {
	b.stream.finish(nil)
	return b.ReadCloser.Close()
}

func (b *modelBody) Read(dst []byte) (int, error) {
	n, err := b.ReadCloser.Read(dst)
	if cause := context.Cause(b.work); cause != nil {
		if b.status != http.StatusOK {
			_ = b.ReadCloser.Close()
		}
		b.stream.finish(cause)
		return 0, cause
	}
	data := dst[:n]
	if b.status == http.StatusOK {
		if n > 0 {
			b.stream.traffic(false)
		}
		if b.frames(data) {
			err = errCacheControlRejected
			n = 0
		}
	} else if b.stream.attempt.marked && (b.status == http.StatusBadRequest || b.status == http.StatusUnprocessableEntity) {
		b.collect(data)
		if errors.Is(err, io.EOF) && !b.oversized && rejectsCacheControl(b.buf) {
			err = errCacheControlRejected
			n = 0
		}
	}
	if err != nil {
		// The Chat SDK consumes failed response bodies with ReadAll and may omit
		// Close. Finish on EOF/error as well as on an explicit early close.
		b.stream.finish(err)
		if b.status != http.StatusOK {
			_ = b.ReadCloser.Close()
		}
	}
	return n, err
}

func (b *modelBody) collect(fragment []byte) {
	if len(b.buf)+len(fragment) > maxControlBytes {
		b.oversized = true
	}
	if !b.oversized {
		b.buf = append(b.buf, fragment...)
	}
}

func (b *modelBody) frames(data []byte) bool {
	for len(data) > 0 {
		line, tail, complete := bytes.Cut(data, []byte{'\n'})
		if !complete {
			b.collect(line)
			break
		}
		if len(b.buf) > 0 || b.oversized {
			b.collect(line)
			line = b.buf
		}
		if b.oversized || len(line) > maxControlBytes {
			// Large events still reach the SDK and the semantic guards in full.
			b.sawEvent = true
			b.stream.attempt.output.Store(true)
		} else if b.control(bytes.TrimSpace(line)) {
			return true
		}
		b.buf = b.buf[:0]
		b.oversized = false
		data = tail
	}
	return false
}

func (b *modelBody) control(line []byte) bool {
	if len(line) == 0 {
		b.errorEvent = false
		return false
	}
	if line[0] == ':' {
		b.stream.traffic(true)
		return false
	}
	if event, ok := bytes.CutPrefix(line, []byte("event:")); ok {
		event = bytes.TrimSpace(event)
		b.errorEvent = bytes.Equal(event, []byte("error"))
		if bytes.Equal(event, []byte("ping")) || bytes.Equal(event, []byte("keepalive")) {
			b.stream.traffic(true)
		}
		return false
	}
	payload, ok := bytes.CutPrefix(line, []byte("data:"))
	payload = bytes.TrimSpace(payload)
	if !ok || len(payload) == 0 {
		return false
	}
	a := b.stream.attempt
	if bytes.Contains(payload, []byte("ping")) || bytes.Contains(payload, []byte("keepalive")) {
		if typ := gjson.GetBytes(payload, "type").Str; typ == "ping" || typ == "keepalive" {
			b.stream.traffic(true)
			return false
		}
	}
	if !b.sawEvent && a.marked && (b.errorEvent || gjson.GetBytes(payload, "error").IsObject() || gjson.GetBytes(payload, "type").Str == "error") && rejectsCacheControl(payload) {
		return true
	}
	b.sawEvent = true
	// The Chat SDK can buffer usage-only frames and discards the distinction
	// between an explicit zero and an absent cache counter.
	if bytes.Contains(payload, []byte(`"usage"`)) {
		if usage := gjson.GetBytes(payload, "usage"); usage.IsObject() {
			a.output.Store(true)
			cached := usage.Get("prompt_tokens_details.cached_tokens")
			if !cached.Exists() {
				cached = usage.Get("prompt_cache_hit_tokens")
			}
			if cached.Type == gjson.Number && cached.Float() == float64(cached.Int()) {
				a.reportCache(cached.Int())
			}
		}
	}
	return false
}
