package acp

import (
	"io"
	"testing"
	"time"
)

// Model a blocking synchronous stdout pipe. Closing its read side can only
// finish after the child has received EOF on stdin.
type eofPair struct{ stdin, abort chan struct{} }

func (p eofPair) Read([]byte) (int, error) { <-p.stdin; return 0, io.EOF }
func (p eofPair) Close() error {
	select {
	case <-p.stdin:
	case <-p.abort:
	}
	return nil
}

type stdinCloser struct {
	io.Writer
	closed chan struct{}
}

func (w stdinCloser) Close() error { close(w.closed); return nil }

func TestCloseSignalsBridgeEOFBeforeWaitingForOutput(t *testing.T) {
	pipes := eofPair{make(chan struct{}), make(chan struct{})}
	defer close(pipes.abort)
	p := newPeer(pipes, stdinCloser{io.Discard, pipes.stdin}, nil)
	done := make(chan struct{})
	go func() { p.close(io.EOF); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reader close preceded input EOF")
	}
}
