// Package service runs team jobs on member DeerFlow daemons. It holds one ACP
// v2 Bridge connection per member profile, runs every request in its own
// isolated, team-controlled conversation, serializes jobs per member and
// returns each result to its requester as a receipt job.
package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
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

	mu       sync.Mutex
	conns    map[string]*conn
	dialing  map[string]*sync.Mutex
	inflight map[queueKey]string // a worker owns its conversation until session cleanup finishes
	backoff  map[string]time.Time
	retryAt  time.Time                         // the earliest held member to plan again
	wake     chan struct{}                     // a worker ended: plan at once
	watchers map[string]map[chan struct{}]bool // job or task ID -> workers to wake

	workers  sync.WaitGroup
	stopping atomic.Bool // serve stopped: runs waiting for an approval are left for the next start
}

type conn struct {
	client *acp.Client
	mu     sync.Mutex
	open   map[string]bool // sessions attached on this connection
}

func New(cfg *config.Config, st *store.Store, dial Dialer, log *slog.Logger) *Service {
	if dial == nil {
		dial = BridgeDialer(cfg)
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Service{cfg: cfg, store: st, dial: dial, log: log,
		Tick: time.Second, PlanEvery: 30 * time.Second, Poll: 15 * time.Second, ExecPoll: 5 * time.Second, RetryBackoff: 15 * time.Second, PurgeEvery: time.Hour, ExpireEvery: 30 * time.Second,
		conns: map[string]*conn{}, dialing: map[string]*sync.Mutex{}, inflight: map[queueKey]string{}, backoff: map[string]time.Time{},
		wake: make(chan struct{}, 1), watchers: map[string]map[chan struct{}]bool{}}
}

// teamServer names the team tool server in member sessions.
const teamServer = "agent-team"

// teamTools holds the names the daemon gives the team tools: its MCP naming
// is "mcp_<server>_<tool>_" plus 8 bytes of SHA-256 over server NUL tool,
// each name part cut to 18 characters of [A-Za-z0-9_]. It is only used for
// daemons that do not report a tool's MCP origin; see isTeamTool.
var teamTools = func() map[string]bool {
	slug := func(s string) string {
		var b strings.Builder
		for _, c := range s {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
				b.WriteRune(c)
			} else {
				b.WriteByte('_')
			}
			if b.Len() >= 18 {
				break
			}
		}
		return b.String()
	}
	out := map[string]bool{}
	for _, name := range tools.Names {
		h := sha256.Sum256([]byte(teamServer + "\x00" + name))
		out["mcp_"+slug(teamServer)+"_"+slug(name)+"_"+hex.EncodeToString(h[:8])] = true
	}
	return out
}()

// isTeamTool tells whether a permission request is for one of the team
// tools. The daemon's MCP origin decides when present; older daemons only
// show the exposed name, which is matched against the daemon's naming rule.
func isTeamTool(req *acp.PermissionRequest) (team, byName bool) {
	origin := req.Meta.DeerFlow
	if origin.MCPServer != "" {
		return origin.MCPServer == teamServer && slices.Contains(tools.Names, origin.MCPTool), false
	}
	return teamTools[req.Title], teamTools[req.Title]
}

// BridgeDialer starts `deerflow-acp --protocol v2` for a profile.
func BridgeDialer(cfg *config.Config) Dialer {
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
		ctx, cancel := context.WithTimeout(ctx, p.StartTimeout())
		defer cancel()
		return acp.Start(ctx, acp.Spec{Command: p.Bridge, Args: p.BridgeArgs(cfg.MCPCommand), Dir: dir, Env: p.Env, Stderr: stderr})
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
	return nil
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

// Plan starts a worker for each conversation queue head that is not running
// yet. A queued job waits for a free slot, while an already submitted one is
// always resumed. Receipts take free slots before new requests: they finish
// work that is already under way.
func (s *Service) Plan(ctx context.Context) error {
	jobs, err := s.store.Unfinished(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A run waiting for the user's approval holds no model capacity.
	// Each job runs on the profile it was queued with.
	active, perProfile := 0, map[string]int{}
	for _, j := range jobs {
		if s.inflight[queueKey{j.TeamID, j.MemberID, j.ScopeID}] == j.ID && j.Status != team.StatusWaitingInput {
			active++
			perProfile[j.Profile]++
		}
	}
	seen := map[queueKey]bool{}
	var heads []team.Job
	now := time.Now()
	s.retryAt = time.Time{}
	for _, j := range jobs {
		k := queueKey{j.TeamID, j.MemberID, j.ScopeID}
		if seen[k] {
			continue
		}
		seen[k] = true
		if s.inflight[k] != "" || j.Status == team.StatusBlocked {
			continue
		}
		if until, ok := s.backoff[j.TeamID+"/"+j.MemberID]; ok && now.Before(until) {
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
		if j.Status == team.StatusQueued {
			// A submitted job already holds its daemon's capacity; only new
			// submissions wait for a slot.
			profile := j.Profile
			if active >= s.cfg.MaxActive || s.cfg.Profiles[profile].MaxActive > 0 && perProfile[profile] >= s.cfg.Profiles[profile].MaxActive {
				continue
			}
			active++
			perProfile[profile]++
		}
		k := queueKey{j.TeamID, j.MemberID, j.ScopeID}
		s.inflight[k] = j.ID
		s.workers.Add(1)
		go func(j team.Job) {
			defer s.workers.Done()
			defer func() {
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

func (s *Service) delay(teamID, memberID string) {
	s.mu.Lock()
	s.backoff[teamID+"/"+memberID] = time.Now().Add(s.RetryBackoff)
	s.mu.Unlock()
}

func (s *Service) clearDelay(teamID, memberID string) {
	s.mu.Lock()
	delete(s.backoff, teamID+"/"+memberID)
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

func (s *Service) mcpServers(m team.Member, scope string) []acp.MCPServer {
	args := []string{"mcp", "--db", s.cfg.Database, "--team", m.TeamID, "--member", m.ID, "--scope", scope}
	return []acp.MCPServer{{Name: teamServer, Command: s.cfg.MCPCommand, Args: args}}
}

// session attaches the conversation of a task scope on this connection. The
// scope's first job creates it in team-controlled approval mode; later jobs
// resume it and must find it still in that mode. A conversation that is gone
// is never replaced, since its earlier turns cannot be recovered.
func (s *Service) session(ctx context.Context, c *conn, m team.Member, p config.Profile, sessionID, scope string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sessionID != "" && c.open[sessionID] {
		return sessionID, nil
	}
	if info, err := os.Stat(p.Workspace); err != nil || !info.IsDir() {
		return "", fmt.Errorf("member workspace %s is not an existing directory", p.Workspace)
	}
	servers := s.mcpServers(m, scope)
	if sessionID != "" {
		err := c.client.ResumeSession(ctx, sessionID, p.Workspace, servers, true)
		if err == nil {
			c.open[sessionID] = true
			return sessionID, nil
		}
		if errors.Is(err, acp.ErrTeamMode) {
			_ = c.client.CloseSession(ctx, sessionID)
		}
		return "", err
	}
	id, err := c.client.NewSession(ctx, p.Workspace, servers)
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
