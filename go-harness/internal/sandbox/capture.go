package sandbox

import (
	"strings"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

type capture struct {
	mu           sync.Mutex
	credential   *secrets.CredentialOutput
	limit        int
	kept         []byte
	total        int64
	progressMask *secrets.Stream
	tail         string
	lastOutput   time.Time
}

func newCapture(limit int) *capture { return &capture{limit: limit} }
func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if n > 0 && c.progressMask != nil {
		c.appendTail(c.progressMask.Push(string(p)))
		c.lastOutput = time.Now().UTC()
	}
	c.total += int64(n)
	keep := c.limit - len(c.kept)
	if keep > n {
		keep = n
	}
	if keep > 0 {
		c.kept = append(c.kept, p[:keep]...)
	}
	return n, nil
}

func (c *capture) appendTail(text string) {
	const maxBytes = 768
	if len(text) >= maxBytes {
		c.tail = strings.Clone(text[len(text)-maxBytes:])
		return
	}
	if excess := len(c.tail) + len(text) - maxBytes; excess > 0 {
		c.tail = c.tail[excess:]
	}
	c.tail += text
}

func (c *capture) finishProgress() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.progressMask != nil {
		c.appendTail(c.progressMask.Flush())
		c.progressMask = nil
	}
}

func (c *capture) progress() (time.Time, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastOutput, strings.TrimSpace(strings.ToValidUTF8(secrets.MaskTruncated(c.tail, true), "�"))
}

// snapshot masks known secret values. An open tail (a running command) may
// end inside a value that is still being written, so it is masked like a
// truncated capture.
func (c *capture) snapshot(openTail bool) harness.CommandOutput {
	c.mu.Lock()
	defer c.mu.Unlock()
	truncated := c.total > int64(len(c.kept))
	text := secrets.MaskTruncated(string(c.kept), truncated || openTail)
	text = strings.ToValidUTF8(c.credential.Mask(text), "\uFFFD")
	return harness.CommandOutput{Text: text, TotalBytes: c.total, Truncated: truncated}
}
