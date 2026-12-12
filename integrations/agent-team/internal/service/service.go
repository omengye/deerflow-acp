// Package service runs team jobs on member DeerFlow daemons. It holds one ACP
// v2 Bridge connection per member profile, runs every request in its own
// isolated, team-controlled conversation, serializes jobs per conversation and
// returns each result to its requester as a receipt job.
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/tools"
)

// Dialer opens an initialized ACP v2 connection to a member profile.
type Dialer func(ctx context.Context, p config.Profile) (*acp.Client, error)

type Service struct {
	cfg   *config.Config
	store *store.Store
	dial  Dialer
	log   *slog.Logger

	// Timings; tests shorten them.
	Tick         time.Duration // reading the change feed for new work and decisions
	PlanEvery    time.Duration // a full scheduling pass even without changes
	Poll         time.Duration // a worker rereads its job even without changes
	ExecPoll     time.Duration // a worker checks a run it does not observe
	RetryBackoff time.Duration // after a failed connection or attach
	PurgeEvery   time.Duration // how often finished history is checked against retention
	ExpireEvery  time.Duration // how often overdue handoffs are checked

	mu        sync.Mutex
	conns     map[string]*conn
	dialing   map[string]*sync.Mutex
	inflight  map[queueKey]string // a worker owns its conversation until session cleanup finishes
	backoff   map[queueKey]time.Time
	slots     map[string]string                 // job ID -> profile, shared by submissions and approval resumes
	slotFreed chan struct{}                     // closed when capacity is returned
	retryAt   time.Time                         // the earliest held conversation to plan again
	wake      chan struct{}                     // a worker ended: plan at once
	watchers  map[string]map[chan struct{}]bool // job or task ID -> workers to wake

	workers      sync.WaitGroup
	stopping     atomic.Bool // serve stopped: runs waiting for an approval are left for the next start
	mcpSecret    []byte
	mcpURL       string
	mcpServer    *http.Server
	broker       *eventBroker
	eventsAddr   string
	eventsToken  string
	eventsServer *http.Server
}

type conn struct {
	client *acp.Client
	mu     sync.Mutex
	open   map[string]bool // sessions attached on this connection
}

func New(cfg *config.Config, st *store.Store, dial Dialer, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Service{cfg: cfg, store: st, dial: dial, log: log,
		Tick: time.Second, PlanEvery: 30 * time.Second, Poll: 15 * time.Second, ExecPoll: 5 * time.Second, RetryBackoff: 15 * time.Second, PurgeEvery: time.Hour, ExpireEvery: 30 * time.Second,
		conns: map[string]*conn{}, dialing: map[string]*sync.Mutex{}, inflight: map[queueKey]string{}, backoff: map[queueKey]time.Time{},
		slots: map[string]string{}, slotFreed: make(chan struct{}),
		wake: make(chan struct{}, 1), watchers: map[string]map[chan struct{}]bool{},
		broker: newEventBroker()}
	if s.dial == nil {
		s.dial = s.bridgeDialer()
	}
	return s
}

var errHTTPMCPDisabled = errors.New("member daemon does not support streamable HTTP MCP")

// teamServer names the team tool server in member sessions.
const teamServer = "agent-team"

// The origin comes from the daemon's bound MCP tool.
func isTeamTool(req *acp.PermissionRequest) bool {
	origin := req.Meta.DeerFlow
	return origin.MCPServer == teamServer && slices.Contains(tools.Names, origin.MCPTool)
}

// BridgeDialer starts `deerflow-acp --protocol v2` for a profile.
func BridgeDialer(cfg *config.Config) Dialer {
	return bridgeDial(cfg, nil)
}

func (s *Service) bridgeDialer() Dialer {
	return bridgeDial(s.cfg, s.effectiveMCPURL)
}

func bridgeDial(cfg *config.Config, resolveMCPURL func(config.Profile) string) Dialer {
	return func(ctx context.Context, p config.Profile) (*acp.Client, error) {
		var stderr io.Writer = io.Discard
		if p.BridgeLog != "" {
			if err := os.MkdirAll(filepath.Dir(p.BridgeLog), 0o700); err != nil {
				return nil, err
			}
			f, err := os.OpenFile(p.BridgeLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return nil, err
			}
			stderr = f
		}
		dir := p.Workspace
		if p.Config != "" {
			dir = filepath.Dir(p.Config)
		}
		if dir == "" && cfg.Path != "" {
			dir = filepath.Dir(cfg.Path)
		}
		mcpURLPrefix := ""
		if !p.IsRemote() && p.UsesHTTPMCP(cfg) {
			if resolveMCPURL != nil {
				mcpURLPrefix = resolveMCPURL(p)
			} else {
				mcpURLPrefix = p.EffectiveMCPURL(cfg)
			}
		}
		ctx, cancel := context.WithTimeout(ctx, p.StartTimeout())
		defer cancel()
		return acp.Start(ctx, acp.Spec{Command: p.Bridge, Args: p.BridgeArgs(cfg.MCPCommand, mcpURLPrefix), Dir: dir, Env: p.Env, Stderr: stderr})
	}
}

// Run schedules jobs until ctx ends, then stops at once. Closing the member
// connections interrupts active member runs; the next start reconciles them
// with the daemon, which resumes a run only if it can do so safely.
func (s *Service) Run(ctx context.Context) error { return s.Serve(ctx, ctx) }

// Serve schedules jobs until stop ends, then starts nothing new and waits for
// started jobs to end, so their member runs are not interrupted. A run that
// waits for the user's approval is stopped at once instead: it is at a tool
// boundary, so the daemon keeps its checkpoint and the next start resumes it
// and asks again. Ending halt interrupts every run; one interrupted during a
// model call has no checkpoint and fails.
func (s *Service) Serve(stop, halt context.Context) error {
	if err := s.startMCP(halt); err != nil {
		return err
	}
	defer s.stopMCP()
	if err := s.startEventServer(halt); err != nil {
		return err
	}
	defer s.stopEventServer()
	if n, err := s.store.Recheck(halt); err != nil {
		return err
	} else if n > 0 {
		s.log.Info("rechecking blocked jobs", "count", n)
	}
	// Every change is written with an event, by this process, the CLI or a
	// team tool process. Reading only new events finds new work, decisions
	// and cancellations without rereading every unfinished job; a periodic
	// full pass covers anything else.
	cursor, err := s.store.LastEvent(halt)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(s.Tick)
	defer ticker.Stop()
	var purged, planned, expired time.Time
	plan := true
	for stop.Err() == nil && halt.Err() == nil {
		if time.Since(expired) >= s.ExpireEvery {
			expired = time.Now()
			if n, err := s.store.ExpireHandoffs(halt, s.cfg.HandoffTimeout()); err != nil && halt.Err() == nil {
				s.log.Error("handoff timeout pass failed", "error", err)
			} else if n > 0 {
				s.log.Info("handoffs timed out", "requests", n)
			}
		}
		more, changed, err := s.dispatch(halt, &cursor)
		if err != nil && halt.Err() == nil {
			s.log.Error("reading the change feed failed", "error", err)
		}
		s.mu.Lock()
		retry := !s.retryAt.IsZero() && !time.Now().Before(s.retryAt)
		s.mu.Unlock()
		if plan || changed || retry || time.Since(planned) >= s.PlanEvery {
			plan, planned = false, time.Now()
			if err := s.Plan(halt); err != nil && halt.Err() == nil {
				s.log.Error("scheduling pass failed", "error", err)
			}
		}
		if keep := s.cfg.Retention(); keep > 0 && time.Since(purged) >= s.PurgeEvery {
			purged = time.Now()
			if n, err := s.store.Purge(halt, purged.Add(-keep)); err != nil && halt.Err() == nil {
				s.log.Error("history retention pass failed", "error", err)
			} else if n > 0 {
				s.log.Info("removed finished task history", "chains", n, "older_than", keep)
			}
		}
		if more {
			continue
		}
		select {
		case <-stop.Done():
		case <-halt.Done():
		case <-ticker.C:
		case <-s.wake:
			plan = true
		}
	}
	s.stopping.Store(true)
	s.wakeAll()
	done := make(chan struct{})
	go func() { s.workers.Wait(); close(done) }()
	select {
	case <-done:
	default:
		s.mu.Lock()
		n := len(s.inflight)
		s.mu.Unlock()
		if halt.Err() == nil && n > 0 {
			s.log.Info("waiting for started jobs to finish", "jobs", n)
		}
		select {
		case <-done:
		case <-halt.Done():
			<-done
		}
	}
	s.closeAll()
	s.stopMCP()
	return nil
}

// MCPURL returns the HTTP MCP base URL served by this coordinator, if enabled.
func (s *Service) MCPURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mcpURL
}

func (s *Service) effectiveMCPURL(p config.Profile) string {
	if p.MCPURL != "" {
		return p.MCPURL
	}
	s.mu.Lock()
	u := s.mcpURL
	s.mu.Unlock()
	if u != "" {
		return u
	}
	return p.EffectiveMCPURL(s.cfg)
}

func (s *Service) startMCP(ctx context.Context) error {
	needHTTP := s.cfg.MCPListen != ""
	if !needHTTP {
		for _, p := range s.cfg.Profiles {
			if p.UsesHTTPMCP(s.cfg) {
				needHTTP = true
				break
			}
		}
	}
	if !needHTTP {
		return nil
	}
	if s.cfg.MCPListen == "" {
		return errors.New("mcp_listen is required when a profile uses HTTP MCP")
	}
	secret, err := s.store.MCPSecret(ctx)
	if err != nil {
		return fmt.Errorf("load MCP secret: %w", err)
	}
	basePath := "/mcp"
	if s.cfg.MCPURL != "" {
		if u, parseErr := url.Parse(s.cfg.MCPURL); parseErr == nil && u.Path != "" {
			basePath = u.Path
		}
	}
	ln, err := net.Listen("tcp", s.cfg.MCPListen)
	if err != nil {
		return fmt.Errorf("listen for HTTP MCP on %s: %w", s.cfg.MCPListen, err)
	}
	baseURL := s.cfg.MCPURL
	if baseURL == "" {
		baseURL = "http://" + ln.Addr().String() + basePath
	}
	srv := &http.Server{
		Handler:           tools.HTTPHandler(s.store, secret, basePath),
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.mu.Lock()
	s.mcpSecret = secret
	s.mcpURL = baseURL
	s.mcpServer = srv
	s.mu.Unlock()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("team HTTP MCP server stopped", "error", err)
		}
	}()
	s.log.Info("team HTTP MCP server listening", "addr", ln.Addr().String(), "url", baseURL)
	return nil
}

func (s *Service) stopMCP() {
	s.mu.Lock()
	srv := s.mcpServer
	s.mcpServer = nil
	s.mu.Unlock()
	if srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

// Wait blocks until started workers return; tests use it with Plan.
func (s *Service) Wait() { s.workers.Wait() }

func (s *Service) closeAll() {
	s.mu.Lock()
	conns := s.conns
	s.conns = map[string]*conn{}
	s.mu.Unlock()
	for _, c := range conns {
		c.client.Close()
	}
}

// queueKey names a task conversation: a member's request and the receipts
// that return to it run there one at a time.
type queueKey struct{ team, member, scope string }

func conversation(j team.Job) queueKey { return queueKey{j.TeamID, j.MemberID, j.ScopeID} }

// reserveSlotLocked returns nil when the worker owns capacity, or a
// notification it can select alongside cancellation and connection loss.
func (s *Service) reserveSlotLocked(j team.Job) <-chan struct{} {
	if _, reserved := s.slots[j.ID]; reserved {
		return nil
	}
	if len(s.slots) >= s.cfg.MaxActive {
		return s.slotFreed
	}
	if limit := s.cfg.Profiles[j.Profile].MaxActive; limit > 0 {
		used := 0
		for _, profile := range s.slots {
			if profile == j.Profile {
				used++
			}
		}
		if used >= limit {
			return s.slotFreed
		}
	}
	s.slots[j.ID] = j.Profile
	return nil
}

func (s *Service) reserveSlot(j team.Job) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reserveSlotLocked(j)
}

func (s *Service) freeSlot(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.slots[id]; ok {
		delete(s.slots, id)
		close(s.slotFreed)
		s.slotFreed = make(chan struct{})
		s.signal()
	}
}

// Plan starts a worker for each conversation queue head that is not running
// yet. Submitted work is reconciled first, then receipts take available
// capacity before new requests.
func (s *Service) Plan(ctx context.Context) error {
	if err := s.store.AdvancePlans(ctx, s.cfg.GrantKey); err != nil {
		s.log.Error("advancing desktop plans", "error", err)
	}
	jobs, err := s.store.Unfinished(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[queueKey]bool{}
	var heads []team.Job
	now := time.Now()
	for key, until := range s.backoff {
		if !now.Before(until) {
			delete(s.backoff, key)
		}
	}
	s.retryAt = time.Time{}
	for _, j := range jobs {
		k := conversation(j)
		if seen[k] {
			continue
		}
		seen[k] = true
		if s.inflight[k] != "" || j.Status == team.StatusBlocked {
			continue
		}
		if until, ok := s.backoff[k]; ok {
			if s.retryAt.IsZero() || until.Before(s.retryAt) {
				s.retryAt = until
			}
			continue
		}
		heads = append(heads, j)
	}
	rank := func(j team.Job) int {
		switch {
		case j.Status != team.StatusQueued:
			return 0
		case j.Kind == team.KindReceipt:
			return 1
		}
		return 2
	}
	sort.SliceStable(heads, func(a, b int) bool { return rank(heads[a]) < rank(heads[b]) })
	for _, j := range heads {
		if j.Status != team.StatusWaitingInput && j.Status != team.StatusCancelling && s.reserveSlotLocked(j) != nil {
			continue
		}
		k := conversation(j)
		s.inflight[k] = j.ID
		s.workers.Add(1)
		go func(j team.Job) {
			defer s.workers.Done()
			defer func() {
				s.freeSlot(j.ID)
				s.mu.Lock()
				delete(s.inflight, k)
				s.mu.Unlock()
				s.signal()
			}()
			s.work(ctx, j)
		}(j)
	}
	return nil
}

func (s *Service) delay(j team.Job) {
	s.mu.Lock()
	s.backoff[conversation(j)] = time.Now().Add(s.RetryBackoff)
	s.mu.Unlock()
}

func (s *Service) clearDelay(j team.Job) {
	s.mu.Lock()
	delete(s.backoff, conversation(j))
	s.mu.Unlock()
}

// connect returns the profile's live connection, dialing at most once at a time.
func (s *Service) connect(ctx context.Context, p config.Profile) (*conn, error) {
	s.mu.Lock()
	gate := s.dialing[p.Name]
	if gate == nil {
		gate = &sync.Mutex{}
		s.dialing[p.Name] = gate
	}
	s.mu.Unlock()
	gate.Lock()
	defer gate.Unlock()
	s.mu.Lock()
	c := s.conns[p.Name]
	s.mu.Unlock()
	if c != nil {
		select {
		case <-c.client.Done():
		default:
			return c, nil
		}
	}
	client, err := s.dial(ctx, p)
	if err != nil {
		return nil, err
	}
	c = &conn{client: client, open: map[string]bool{}}
	s.mu.Lock()
	s.conns[p.Name] = c
	s.mu.Unlock()
	s.log.Info("connected member daemon", "profile", p.Name)
	return c, nil
}

func (s *Service) mcpServers(m team.Member, p config.Profile, scope string) []acp.MCPServer {
	if p.UsesHTTPMCP(s.cfg) {
		s.mu.Lock()
		secret := s.mcpSecret
		s.mu.Unlock()
		base := s.effectiveMCPURL(p)
		return []acp.MCPServer{{
			Type:    "http",
			Name:    teamServer,
			URL:     tools.ScopeURL(base, m.TeamID, m.ID, scope),
			Headers: []acp.EnvVar{{Name: "Authorization", Value: "Bearer " + tools.ScopeToken(secret, m.TeamID, m.ID, scope)}},
		}}
	}
	args := []string{"mcp", "--db", s.cfg.Database, "--team", m.TeamID, "--member", m.ID, "--scope", scope}
	return []acp.MCPServer{{Type: "stdio", Name: teamServer, Command: s.cfg.MCPCommand, Args: args}}
}

// session attaches the conversation of a task scope on this connection. The
// scope's first job starts in team-controlled mode. Later jobs must find
// the mode frozen for that specific scope. A conversation that is gone
// is never replaced, since its earlier turns cannot be recovered.
func (s *Service) session(ctx context.Context, c *conn, m team.Member, p config.Profile, owner team.Job) (string, error) {
	sessionID, scope := owner.SessionID, owner.ID
	c.mu.Lock()
	defer c.mu.Unlock()
	if sessionID != "" && c.open[sessionID] {
		return sessionID, nil
	}
	if timeout := p.StartTimeout(); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if !p.IsRemote() {
		if info, err := os.Stat(p.Workspace); err != nil || !info.IsDir() {
			return "", team.Invalid("成员工作目录不可用，请检查路径 %s", p.Workspace)
		}
	}
	if p.UsesHTTPMCP(s.cfg) && !c.client.SupportsHTTPMCP() {
		return "", errHTTPMCPDisabled
	}
	cwd := p.Workspace
	if cwd == "" {
		cwd = "/remote"
	}
	servers := s.mcpServers(m, p, scope)
	if sessionID != "" {
		err := c.client.ResumeSession(ctx, sessionID, cwd, servers, owner.ToolMode)
		if err == nil {
			c.open[sessionID] = true
			return sessionID, nil
		}
		if errors.Is(err, acp.ErrTeamMode) {
			_ = c.client.CloseSession(ctx, sessionID)
		}
		return "", err
	}
	id, err := c.client.NewSession(ctx, cwd, servers)
	if err != nil {
		return "", err
	}
	if err = c.client.SetTeamApproval(ctx, id); err != nil {
		_ = c.client.CloseSession(ctx, id)
		return "", fmt.Errorf("isolated session requires team-controlled approval: %w", err)
	}
	c.open[id] = true
	return id, nil
}

// release detaches an idle task conversation so the desktop can open it.
func (s *Service) release(c *conn, m team.Member, sessionID, scope string) {
	if busy, err := s.store.ScopeBusy(context.Background(), m.TeamID, m.ID, scope); err != nil || busy {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.open[sessionID] {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.client.CloseSession(ctx, sessionID); err != nil {
		s.log.Warn("could not detach member session", "session", sessionID, "error", err)
		return
	}
	delete(c.open, sessionID)
}

func (s *Service) forget(c *conn, sessionID string) {
	c.mu.Lock()
	delete(c.open, sessionID)
	c.mu.Unlock()
}
