// Package service runs team jobs on member DeerFlow daemons. It holds one ACP
// v2 Bridge connection per member profile, serializes jobs per member
// conversation and returns each result to its requester as a receipt job.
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
	"strings"
	"sync"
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
	Tick         time.Duration // scheduling pass
	Poll         time.Duration // a worker rereads its job for cancel/decisions
	ExecPoll     time.Duration // a worker checks a run it does not observe
	RetryBackoff time.Duration // after a failed connection or attach
	PurgeEvery   time.Duration // how often finished history is checked against retention

	mu       sync.Mutex
	conns    map[string]*conn
	dialing  map[string]*sync.Mutex
	inflight map[queueKey]string // a worker owns its member until session cleanup finishes
	backoff  map[string]time.Time

	workers sync.WaitGroup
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
		Tick: time.Second, Poll: time.Second, ExecPoll: 5 * time.Second, RetryBackoff: 15 * time.Second, PurgeEvery: time.Hour,
		conns: map[string]*conn{}, dialing: map[string]*sync.Mutex{}, inflight: map[queueKey]string{}, backoff: map[string]time.Time{}}
}

// teamServer names the team tool server in member sessions.
const teamServer = "agent-team"

// teamTools holds the names the daemon gives the team tools: its MCP naming
// is "mcp_<server>_<tool>_" plus 8 bytes of SHA-256 over server NUL tool,
// each name part cut to 18 characters of [A-Za-z0-9_]. Should the daemon
// change it, team tool calls fall back to the profile's approval policy.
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
// started jobs to end, so their member runs are not interrupted. Ending halt
// interrupts them; the daemon does not resume a run whose session MCP
// connection ended, so such jobs fail and wait for the user's retry.
func (s *Service) Serve(stop, halt context.Context) error {
	if n, err := s.store.Recheck(halt); err != nil {
		return err
	} else if n > 0 {
		s.log.Info("rechecking blocked jobs", "count", n)
	}
	ticker := time.NewTicker(s.Tick)
	defer ticker.Stop()
	var purged time.Time
	for stop.Err() == nil {
		if err := s.Plan(halt); err != nil && halt.Err() == nil {
			s.log.Error("scheduling pass failed", "error", err)
		}
		if keep := s.cfg.Retention(); keep > 0 && time.Since(purged) >= s.PurgeEvery {
			purged = time.Now()
			if n, err := s.store.Purge(halt, purged.Add(-keep)); err != nil && halt.Err() == nil {
				s.log.Error("history retention pass failed", "error", err)
			} else if n > 0 {
				s.log.Info("removed finished task history", "chains", n, "older_than", keep)
			}
		}
		select {
		case <-stop.Done():
		case <-ticker.C:
		}
	}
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
			// The daemon cannot resume a member run once its connection
			// ends, so an approval is still best given before stopping.
			if jobs, err := s.store.Unfinished(context.WithoutCancel(halt)); err == nil {
				for _, j := range jobs {
					if j.Status == team.StatusWaitingInput {
						s.log.Info("job waits for approval; approve or reject it, or interrupt again and retry it later", "job", j.ID)
					}
				}
			}
		}
		<-done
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

type queueKey struct{ team, member string }

// Plan starts a worker for each member queue head that is not running yet.
// The first unfinished job of a member conversation owns it; a queued job
// waits for a free slot, while an already submitted one is always resumed.
func (s *Service) Plan(ctx context.Context) error {
	jobs, err := s.store.Unfinished(ctx)
	if err != nil {
		return err
	}
	profiles, err := s.store.MemberProfiles(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A run waiting for the user's approval holds no model capacity.
	active, perProfile := 0, map[string]int{}
	profileFor := func(j team.Job) string {
		if j.ScopeID != "" && j.Profile != "" {
			return j.Profile
		}
		return profiles[j.TeamID+"/"+j.MemberID]
	}
	for _, j := range jobs {
		if s.inflight[queueKey{j.TeamID, j.MemberID}] == j.ID && j.Status != team.StatusWaitingInput {
			active++
			perProfile[profileFor(j)]++
		}
	}
	heads := map[queueKey]bool{}
	now := time.Now()
	for _, j := range jobs {
		k := queueKey{j.TeamID, j.MemberID}
		if heads[k] {
			continue
		}
		heads[k] = true
		if s.inflight[k] != "" || j.Status == team.StatusBlocked {
			continue
		}
		if until, ok := s.backoff[j.TeamID+"/"+j.MemberID]; ok && now.Before(until) {
			continue
		}
		if j.Status == team.StatusQueued {
			// A submitted job already holds its daemon's capacity; only new
			// submissions wait for a slot.
			profile := profileFor(j)
			if active >= s.cfg.MaxActive || s.cfg.Profiles[profile].MaxActive > 0 && perProfile[profile] >= s.cfg.Profiles[profile].MaxActive {
				continue
			}
			active++
			perProfile[profile]++
		}
		s.inflight[k] = j.ID
		s.workers.Add(1)
		go func(j team.Job) {
			defer s.workers.Done()
			defer func() {
				s.mu.Lock()
				delete(s.inflight, k)
				s.mu.Unlock()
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
	args := []string{"mcp", "--db", s.cfg.Database, "--team", m.TeamID, "--member", m.ID}
	if scope != "" {
		args = append(args, "--scope", scope)
	}
	return []acp.MCPServer{{Name: teamServer, Command: s.cfg.MCPCommand, Args: args}}
}

// session attaches the member's conversation on this connection, creating
// it on first use. A session that no longer exists is replaced; its earlier
// conversation is gone, so the job starts in a new one.
func (s *Service) session(ctx context.Context, c *conn, m team.Member, p config.Profile, canCreate bool, scope string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m.SessionID != "" && c.open[m.SessionID] {
		return m.SessionID, nil
	}
	if info, err := os.Stat(p.Workspace); err != nil || !info.IsDir() {
		return "", fmt.Errorf("member workspace %s is not an existing directory", p.Workspace)
	}
	servers := s.mcpServers(m, scope)
	if m.SessionID != "" {
		err := c.client.ResumeSession(ctx, m.SessionID, p.Workspace, servers, scope != "")
		if err == nil {
			c.open[m.SessionID] = true
			return m.SessionID, nil
		}
		var rpc *acp.RPCError
		if errors.Is(err, acp.ErrTeamMode) {
			_ = c.client.CloseSession(ctx, m.SessionID)
		}
		if !canCreate || !errors.As(err, &rpc) || rpc.Code != acp.SessionNotFound {
			return "", err
		}
		s.log.Warn("member session is gone; creating a new one", "team", m.TeamID, "member", m.Name)
	}
	id, err := c.client.NewSession(ctx, p.Workspace, servers)
	if err != nil {
		return "", err
	}
	if scope == "" {
		if err = s.store.SetMemberSession(ctx, m.TeamID, m.ID, id); err != nil {
			return "", err
		}
	} else if err = c.client.SetTeamApproval(ctx, id); err != nil {
		_ = c.client.CloseSession(ctx, id)
		return "", fmt.Errorf("isolated session requires team-controlled approval: %w", err)
	}
	c.open[id] = true
	return id, nil
}

// release detaches an idle member session so the desktop can open it.
func (s *Service) release(c *conn, m team.Member, sessionID, scope string) {
	jobs, err := s.store.Unfinished(context.Background())
	if err != nil {
		return
	}
	for _, other := range jobs {
		if other.TeamID == m.TeamID && other.MemberID == m.ID && other.ScopeID == scope {
			return
		}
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
