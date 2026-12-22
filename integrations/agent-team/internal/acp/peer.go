// Package acp is a minimal ACP v2 client for the DeerFlow Rust Bridge
// (`deerflow-acp --protocol v2`). It speaks newline-delimited JSON-RPC on the
// Bridge's stdio and only implements what the team coordinator needs.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

// RPCError is a JSON-RPC error answer. Receiving one means the request was
// delivered and definitively rejected.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Kind returns the daemon's machine-readable error kind, if any.
func (e *RPCError) Kind() string {
	var d struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(e.Data, &d)
	return d.Kind
}

func (e *RPCError) Error() string {
	if len(e.Data) > 0 && len(e.Data) <= 512 {
		return fmt.Sprintf("ACP error %d: %s (%s)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("ACP error %d: %s", e.Code, e.Message)
}

// ErrClosed is returned once the connection is gone.
var ErrClosed = errors.New("ACP connection closed")

type envelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type reply struct {
	result json.RawMessage
	err    error
}

// Handler receives requests and notifications sent by the agent. Requests
// must be answered exactly once through respond, from any goroutine.
type Handler interface {
	Notification(method string, params json.RawMessage)
	Request(method string, params json.RawMessage, respond func(result any, err *RPCError))
}

type peer struct {
	reader  io.ReadCloser
	writer  io.WriteCloser
	handler Handler

	mu      sync.Mutex
	writeMu sync.Mutex
	next    uint64
	pending map[string]chan reply
	done    chan struct{}
	err     error
	once    sync.Once
}

func newPeer(r io.ReadCloser, w io.WriteCloser, h Handler) *peer {
	p := &peer{reader: r, writer: w, handler: h, pending: map[string]chan reply{}, done: make(chan struct{})}
	go p.read()
	return p
}

func (p *peer) close(err error) {
	p.once.Do(func() {
		if err == nil {
			err = io.EOF
		}
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
		close(p.done)
		// Signal EOF first. On Windows closing a pipe reader can wait for a
		// synchronous read whose writer is still waiting for our input.
		_ = p.writer.Close()
		_ = p.reader.Close()
	})
}

func (p *peer) closeErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fmt.Errorf("%w: %v", ErrClosed, p.err)
}

func (p *peer) write(m envelope) error {
	m.JSONRPC = "2.0"
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	select {
	case <-p.done:
		return p.closeErr()
	default:
	}
	if _, err = p.writer.Write(append(data, '\n')); err != nil {
		p.close(err)
		return p.closeErr()
	}
	return nil
}

func (p *peer) call(ctx context.Context, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.next++
	id := strconv.FormatUint(p.next, 10)
	ch := make(chan reply, 1)
	p.pending[id] = ch
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.pending, id); p.mu.Unlock() }()
	if err = p.write(envelope{ID: json.RawMessage(id), Method: method, Params: raw}); err != nil {
		return err
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if result != nil && len(r.result) > 0 {
			return json.Unmarshal(r.result, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return p.closeErr()
	}
}

func (p *peer) notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return p.write(envelope{Method: method, Params: raw})
}

func (p *peer) read() {
	scanner := bufio.NewScanner(p.reader)
	scanner.Buffer(make([]byte, 64<<10), 64<<20)
	for scanner.Scan() {
		var m envelope
		if json.Unmarshal(scanner.Bytes(), &m) != nil || m.JSONRPC != "2.0" {
			p.close(errors.New("invalid ACP JSON-RPC frame"))
			return
		}
		switch {
		case m.Method == "" && len(m.ID) > 0:
			p.mu.Lock()
			ch := p.pending[string(m.ID)]
			p.mu.Unlock()
			if ch == nil {
				continue
			}
			var err error
			if m.Error != nil {
				err = m.Error
			}
			select {
			case ch <- reply{result: m.Result, err: err}:
			default:
				p.close(errors.New("duplicate ACP response"))
				return
			}
		case m.Method != "" && len(m.ID) == 0:
			if p.handler != nil {
				p.handler.Notification(m.Method, m.Params)
			}
		case m.Method != "":
			id := append(json.RawMessage(nil), m.ID...)
			var answered sync.Once
			respond := func(result any, rpcErr *RPCError) {
				answered.Do(func() {
					out := envelope{ID: id, Error: rpcErr}
					if rpcErr == nil {
						out.Result, _ = json.Marshal(result)
					}
					_ = p.write(out)
				})
			}
			if p.handler == nil {
				respond(nil, &RPCError{Code: -32601, Message: "Method not supported by agent-team"})
				continue
			}
			p.handler.Request(m.Method, m.Params, respond)
		}
	}
	err := scanner.Err()
	if err == nil {
		err = io.EOF
	}
	p.close(err)
}
