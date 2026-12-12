package service

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// JobToolSnapshot carries an active job's current tool calls in an initial SSE snapshot.
type JobToolSnapshot struct {
	TeamID    string          `json:"teamId"`
	Root      string          `json:"root"`
	JobID     string          `json:"jobId"`
	ToolCalls []team.ToolCall `json:"toolCalls"`
}

// StreamEvent is pushed over the local loopback SSE endpoint (/events).
type StreamEvent struct {
	Seq       uint64            `json:"seq"`
	Type      string            `json:"type"` // "snapshot", "tool_calls", "state_changed"
	TeamID    string            `json:"teamId,omitempty"`
	Root      string            `json:"root,omitempty"`
	JobID     string            `json:"jobId,omitempty"`
	Status    string            `json:"status,omitempty"`
	ToolCalls []team.ToolCall   `json:"toolCalls,omitempty"`
	Jobs      []JobToolSnapshot `json:"jobs,omitempty"`
	At        time.Time         `json:"at"`
}

type eventsEndpointFile struct {
	Version int    `json:"version"`
	Addr    string `json:"addr"`
	Token   string `json:"token"`
	PID     int    `json:"pid"`
}

const (
	eventSubBuffer   = 256
	ssePingInterval  = 15 * time.Second
	eventsFileSuffix = ".events.json"
)

type eventBroker struct {
	mu        sync.Mutex
	seq       uint64
	subs      map[chan StreamEvent]struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func newEventBroker() *eventBroker {
	return &eventBroker{
		subs:   map[chan StreamEvent]struct{}{},
		closed: make(chan struct{}),
	}
}

func (b *eventBroker) subscribe() (chan StreamEvent, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan StreamEvent, eventSubBuffer)
	select {
	case <-b.closed:
		close(ch)
		return ch, func() {}
	default:
	}
	b.subs[ch] = struct{}{}
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

func (b *eventBroker) publish(ev StreamEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case <-b.closed:
		return
	default:
	}
	b.seq++
	ev.Seq = b.seq
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
			// Slow subscriber: close and drop so the client reconnects and re-syncs.
			delete(b.subs, ch)
			close(ch)
		}
	}
}

func (b *eventBroker) close() {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		close(b.closed)
		for ch := range b.subs {
			delete(b.subs, ch)
			close(ch)
		}
		b.mu.Unlock()
	})
}

func (s *Service) publishEvent(ev StreamEvent) {
	if s.broker != nil {
		s.broker.publish(ev)
	}
}

// EventsEndpoint returns the loopback address and bearer token of the running
// SSE event server, or empty strings if it is not running.
func (s *Service) EventsEndpoint() (addr, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eventsAddr, s.eventsToken
}

func (s *Service) startEventServer(ctx context.Context) error {
	if s.broker == nil {
		s.broker = newEventBroker()
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Errorf("generate event stream token: %w", err)
	}
	token := hex.EncodeToString(buf)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen for local event stream: %w", err)
	}
	addr := ln.Addr().String()

	mux := http.NewServeMux()
	mux.HandleFunc("/events", s.handleEventsSSE(token))
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	s.mu.Lock()
	s.eventsAddr = addr
	s.eventsToken = token
	s.eventsServer = srv
	s.mu.Unlock()

	if s.cfg.Database != "" {
		if err := writeEventsEndpointFile(s.cfg.Database+eventsFileSuffix, eventsEndpointFile{
			Version: 1,
			Addr:    addr,
			Token:   token,
			PID:     os.Getpid(),
		}); err != nil {
			_ = ln.Close()
			s.mu.Lock()
			s.eventsAddr = ""
			s.eventsToken = ""
			s.eventsServer = nil
			s.mu.Unlock()
			return fmt.Errorf("write event endpoint file: %w", err)
		}
	}

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("local SSE event server stopped", "error", err)
		}
	}()
	s.log.Info("local SSE event server listening", "addr", addr)
	return nil
}

func (s *Service) stopEventServer() {
	s.mu.Lock()
	srv := s.eventsServer
	token := s.eventsToken
	s.eventsServer = nil
	s.eventsAddr = ""
	s.eventsToken = ""
	broker := s.broker
	s.mu.Unlock()

	// Close all SSE subscribers first so HTTP handlers return immediately before Shutdown.
	if broker != nil {
		broker.close()
	}
	if s.cfg.Database != "" && token != "" {
		removeEventsEndpointFileIfOwned(s.cfg.Database+eventsFileSuffix, token)
	}
	if srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

func (s *Service) handleEventsSSE(expectedToken string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Origin") != "" {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		const prefix = "Bearer "
		if !strings.HasPrefix(auth, prefix) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		provided := auth[len(prefix):]
		if subtle.ConstantTimeCompare([]byte(provided), []byte(expectedToken)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		rootFilter := strings.TrimSpace(r.URL.Query().Get("root"))

		// Register subscriber BEFORE reading snapshot so no event is missed in between.
		subCh, cancelSub := s.broker.subscribe()
		defer cancelSub()

		active, err := s.store.ActiveJobToolCalls(r.Context())
		if err != nil {
			http.Error(w, "failed to load snapshot", http.StatusInternalServerError)
			return
		}
		jobs := make([]JobToolSnapshot, 0, len(active))
		for _, rec := range active {
			if rootFilter != "" && rec.Root != rootFilter {
				continue
			}
			jobs = append(jobs, JobToolSnapshot{
				TeamID:    rec.TeamID,
				Root:      rec.Root,
				JobID:     rec.JobID,
				ToolCalls: rec.ToolCalls,
			})
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")

		snapshotEv := StreamEvent{
			Type: "snapshot",
			Jobs: jobs,
			At:   time.Now().UTC(),
		}
		if err := writeSSEEvent(w, snapshotEv); err != nil {
			return
		}
		flusher.Flush()

		ping := time.NewTicker(ssePingInterval)
		defer ping.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-s.broker.closed:
				return
			case ev, ok := <-subCh:
				if !ok {
					return
				}
				if rootFilter != "" && ev.Root != "" && ev.Root != rootFilter {
					continue
				}
				if err := writeSSEEvent(w, ev); err != nil {
					return
				}
				flusher.Flush()
			case <-ping.C:
				if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, ev StreamEvent) error {
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data)
	return err
}

func writeEventsEndpointFile(path string, info eventsEndpointFile) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(info)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".events-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chmod(tmpPath, 0o600)
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func removeEventsEndpointFileIfOwned(path, token string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var info eventsEndpointFile
	if json.Unmarshal(data, &info) != nil || info.Token != token {
		return
	}
	_ = os.Remove(path)
}
