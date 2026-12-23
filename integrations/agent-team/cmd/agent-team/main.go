// Command agent-team coordinates a team of DeerFlow agents. Each member is a
// local DeerFlow daemon reached through the Rust Bridge in ACP v2 mode.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/tools"
)

const usage = `agent-team coordinates DeerFlow agents as a team.

Usage:
  agent-team serve                       run the scheduler (keep it running)
  agent-team profiles                    list configured member profiles
  agent-team profiles inspect [PROFILE] --json
  agent-team team create --name N [--goal G] [--request-id K] [--members-json -] [--json]
  agent-team member add TEAM --member-json - --expected-revision N --json
  agent-team member update TEAM MEMBER --patch-json - --expected-revision N --json
  agent-team team list
  agent-team team show TEAM [--all] [--json]
  agent-team team update TEAM [--name N] [--goal G]
  agent-team team delete TEAM
  agent-team member add TEAM NAME=PROFILE[:DESCRIPTION]
  agent-team member remove TEAM MEMBER   (the member must have no unfinished jobs)
  agent-team member update TEAM MEMBER [--profile P] [--description D]
  agent-team send TEAM MEMBER TEXT... [--request-id K] [--grant-json - | --edit ARTIFACT] [--wait [--timeout D]]
  agent-team task collaborate --request-id K [--thread ROOT] TEAM  (JSON on stdin)
  agent-team task timeline ROOT
  agent-team task restrict --run ID --expected-revision N --grant-json -
  agent-team task submit TEAM "@MEMBER task" --request-id K [--edit ARTIFACT]
  agent-team task show ROOT | task events ROOT [--after SEQ] [--limit N]
  agent-team task policy ROOT --revision N [--edit ARTIFACT]
  agent-team team clear-approvals TEAM
  agent-team task approve JOB --version N (--option ID | --reject)
  agent-team task cancel ROOT | task accept ROOT --revision N --evidence TEXT [--sha256 HASH]
  agent-team wait JOB [--timeout D]      wait for the task JOB belongs to
  agent-team watch [TEAM] [--from SEQ]   follow changes as they happen
  agent-team result JOB [--json]         one job and its full answer
  agent-team cancel JOB                  cancel the task JOB belongs to

Every request runs in a new, isolated member conversation. Each member uses
its own profile. Collaboration inherits tools from the role on that node.
Host rules and independent review still apply. For standalone send, use
--edit for one local file or --grant-json - for scoped capabilities.
--wait prints the task's answer: the root member's last answer once every
handoff has finished. Exit codes: 0 completed, 1 error, 3 failed,
4 cancelled, 5 needs approval, 6 blocked, 7 timed out.

Global flag: --config PATH (default $AGENT_TEAM_CONFIG or ./agent-team.toml).
TEAM is a team ID or name; MEMBER is a member name or ID; JOB accepts a
unique ID prefix of at least 6 characters.
`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		code := 1
		var exit exitError
		if errors.As(err, &exit) {
			code = exit.code
		}
		if err.Error() != "" {
			if slices.Contains(os.Args, "--json") || slices.Contains(os.Args, "collaborate") {
				kind := "invalid_request"
				for _, k := range []string{"revision_conflict", "request_conflict", "binding_mismatch", "node_unavailable"} {
					if strings.Contains(err.Error(), k) {
						kind = k
					}
				}
				var revision int64
				if _, s, ok := strings.Cut(err.Error(), "currentRevision="); ok {
					fmt.Sscan(s, &revision)
				}
				_ = json.NewEncoder(os.Stderr).Encode(map[string]any{"kind": kind, "field": "", "message": err.Error(), "retryable": kind == "node_unavailable", "currentRevision": revision})
			} else {
				fmt.Fprintln(os.Stderr, "agent-team:", err)
			}
		}
		os.Exit(code)
	}
}

func run(args []string, out io.Writer) error {
	var portableConfig string
	configPath := os.Getenv("AGENT_TEAM_CONFIG")
	if configPath == "" {
		configPath = "agent-team.toml"
		if _, err := os.Stat(configPath); errors.Is(err, os.ErrNotExist) {
			if exe, err := os.Executable(); err == nil {
				bundled := filepath.Join(filepath.Dir(exe), "resources", "agent-team-default.toml")
				if _, err := os.Stat(bundled); err == nil {
					configPath = bundled
					portableConfig = bundled
				}
			}
		}
	}
	for len(args) >= 2 && (args[0] == "--config" || args[0] == "-config") {
		configPath, args = args[1], args[2:]
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(out, usage)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "mcp":
		return runMCP(ctx, args[1:])
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if args[0] == "serve" && len(cfg.Profiles) == 0 {
		return errors.New("configure at least one [profiles.<name>] member daemon before starting the coordinator")
	}
	if args[0] == "serve" && configPath == portableConfig {
		workspace := filepath.Join(filepath.Dir(filepath.Dir(portableConfig)), "user-data", "agent-team", "workspace")
		if cfg.Profiles["desktop"].Workspace == workspace {
			if err = os.MkdirAll(workspace, 0700); err != nil {
				return err
			}
		}
	}
	if args[0] == "profiles" {
		if len(args) >= 2 && args[1] == "inspect" {
			names := cfg.ProfileNames()
			if len(args) == 4 && args[3] == "--json" {
				names = []string{args[2]}
			} else if len(args) != 3 || args[2] != "--json" {
				return errors.New("profiles inspect [PROFILE] --json")
			}
			profiles := map[string]any{}
			for _, name := range names {
				p, ok := cfg.Profiles[name]
				if !ok {
					return team.Invalid("unknown profile %s", name)
				}
				capabilities, err := service.InspectProfile(ctx, cfg, p)
				if err != nil {
					profiles[name] = map[string]any{"error": map[string]any{"kind": "node_unavailable", "message": err.Error(), "profile": name}}
					continue
				}
				capabilities["permission"] = p.Permission
				profiles[name] = capabilities
			}
			return json.NewEncoder(out).Encode(map[string]any{"profiles": profiles})
		}
		if len(args) == 2 && args[1] == "--json" {
			profiles := make([]map[string]string, 0, len(cfg.Profiles))
			for _, name := range cfg.ProfileNames() {
				p := cfg.Profiles[name]
				item := map[string]string{"name": name, "workspace": p.Workspace, "permission": p.Permission, "description": p.Description, "connectionRevision": p.ToolKey("")}
				if p.RemoteURL != "" {
					item["remote_url"] = p.RemoteURL
				}
				profiles = append(profiles, item)
			}
			return json.NewEncoder(out).Encode(profiles)
		}
		return profiles(cfg, out)
	}
	st, err := store.Open(cfg.Database)
	if err != nil {
		return err
	}
	defer st.Close()
	c := &cli{cfg: cfg, st: st, out: out, verify: service.Preflight, in: os.Stdin}
	switch args[0] {
	case "serve":
		return c.serve(ctx)
	case "team":
		if len(args) < 2 {
			return errors.New("team needs create, list, show or delete")
		}
		switch args[1] {
		case "create":
			return c.create(ctx, args[2:])
		case "list":
			if len(args) == 3 && args[2] == "--json" {
				teams, err := st.Teams(ctx)
				if err != nil {
					return err
				}
				return json.NewEncoder(out).Encode(teams)
			}
			return c.list(ctx)
		case "show":
			return c.show(ctx, args[2:])
		case "clear-approvals":
			if len(args) != 3 {
				return errors.New("team clear-approvals needs TEAM")
			}
			t, err := c.findTeam(ctx, args[2])
			if err != nil {
				return err
			}
			return st.ClearApprovals(ctx, t.ID)
		case "delete":
			return c.delete(ctx, args[2:])
		case "update":
			return c.updateTeam(ctx, args[2:])
		}
		return fmt.Errorf("unknown team command %q", args[1])
	case "member":
		return c.member(ctx, args[1:])
	case "send":
		return c.send(ctx, args[1:])
	case "task":
		return c.taskCommand(ctx, args[1:])
	case "result":
		return c.result(ctx, args[1:])
	case "wait":
		return c.wait(ctx, args[1:])
	case "watch":
		return c.watch(ctx, args[1:])
	case "cancel":
		return c.cancel(ctx, args[1:])
	}
	return fmt.Errorf("unknown command %q; run agent-team help", args[0])
}

// runMCP is started by a member daemon for one task conversation.
func runMCP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	db := fs.String("db", "", "team database")
	teamID := fs.String("team", "", "team ID")
	memberID := fs.String("member", "", "member ID")
	scope := fs.String("scope", "", "isolated task conversation")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *db == "" || *teamID == "" || *memberID == "" || *scope == "" {
		return errors.New("mcp needs --db, --team, --member and --scope")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	return tools.Run(ctx, st, *teamID, *memberID, *scope)
}

type cli struct {
	in     io.Reader
	verify preflight
	cfg    *config.Config
	st     *store.Store
	out    io.Writer
}

func (c *cli) serve(ctx context.Context) error {
	var w io.Writer = os.Stderr
	if c.cfg.Log != "" {
		if err := os.MkdirAll(filepath.Dir(c.cfg.Log), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(c.cfg.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	lock, err := lockDatabase(c.cfg.Database)
	if err != nil {
		return err
	}
	defer lock.Close()
	log := slog.New(slog.NewTextHandler(w, nil))
	log.Info("agent-team service started", "database", c.cfg.Database, "profiles", c.cfg.ProfileNames(), "max_active", c.cfg.MaxActive)
	// The first signal stops scheduling and lets started member runs finish,
	// because the daemon cannot resume a run interrupted during a model call.
	// A second signal, or drain_timeout_seconds, interrupts them.
	halt, interrupt := context.WithCancel(context.WithoutCancel(ctx))
	defer interrupt()
	go func() {
		<-ctx.Done()
		log.Info("stopping: finishing started jobs; press Ctrl+C again to interrupt them", "timeout", c.cfg.DrainTimeout())
		again := make(chan os.Signal, 1)
		signal.Notify(again, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(again)
		select {
		case <-again:
		case <-time.After(c.cfg.DrainTimeout()):
		case <-halt.Done():
		}
		interrupt()
	}()
	err = service.New(c.cfg, c.st, nil, log).Serve(ctx, halt)
	log.Info("agent-team service stopped")
	return err
}

func profiles(cfg *config.Config, out io.Writer) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PROFILE\tPERMISSION\tTARGET\tDESCRIPTION")
	for _, name := range cfg.ProfileNames() {
		p := cfg.Profiles[name]
		target := p.Workspace
		if p.RemoteURL != "" {
			target = p.RemoteURL
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", name, p.Permission, target, p.Description)
	}
	return w.Flush()
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func (c *cli) create(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("team create", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	name := fs.String("name", "", "team name")
	goal := fs.String("goal", "", "shared team goal")
	key := fs.String("request-id", "", "idempotency key (default: random)")
	input := fs.String("members-json", "", "read roster from stdin")
	var specs multi
	fs.Var(&specs, "member", "NAME=PROFILE[:DESCRIPTION], repeat up to 8 times (members can also be added later)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var members []store.NewMember
	for _, spec := range specs {
		m, err := c.memberSpec(spec)
		if err != nil {
			return err
		}
		members = append(members, m)
	}
	if *key == "" {
		*key = randomKey()
	}
	var data struct {
		store.TeamOptions
		Members []store.NewMember `json:"members"`
	}
	id := team.Identity("team", strings.TrimSpace(*key))
	_, lookup := c.st.FindTeam(ctx, id)
	if *input != "" {
		if len(members) > 0 {
			return team.Invalid("provide only one roster")
		}
		if err := c.readJSON(*input, &data); err != nil {
			return err
		}
		members = data.Members
	}
	if errors.Is(lookup, store.ErrNotFound) {
		var roster []team.Member
		for _, nm := range members {
			m, e := store.PreviewMember(id, nm)
			if e != nil {
				return e
			}
			roster = append(roster, m)
		}
		if err := c.verifyMembers(ctx, roster); err != nil {
			return err
		}
	} else if lookup != nil {
		return lookup
	}
	t, err := c.st.CreateTeam(ctx, *key, *name, *goal, members, data.TeamOptions)
	if err != nil {
		return err
	}
	if *asJSON {
		roster, e := c.st.Members(ctx, t.ID)
		if e != nil {
			return e
		}
		return json.NewEncoder(c.out).Encode(struct {
			team.Team
			TeamID  string        `json:"teamId"`
			Members []team.Member `json:"members"`
			Created bool          `json:"created"`
		}{t, t.ID, roster, lookup != nil})
	}
	fmt.Fprintf(c.out, "team %s created: %s\n", t.ID, t.Name)
	return nil
}

// memberSpec parses NAME=PROFILE[:DESCRIPTION]; the description defaults to
// the profile's.
func (c *cli) memberSpec(spec string) (store.NewMember, error) {
	n, rest, ok := strings.Cut(spec, "=")
	if !ok {
		return store.NewMember{}, fmt.Errorf("member %q must be NAME=PROFILE[:DESCRIPTION]", spec)
	}
	profile, desc, _ := strings.Cut(rest, ":")
	p, err := c.profile(profile)
	if err != nil {
		return store.NewMember{}, err
	}
	if strings.TrimSpace(desc) == "" {
		desc = p.Description
	}
	return store.NewMember{Name: n, Profile: p.Name, Description: desc}, nil
}

func (c *cli) profile(name string) (config.Profile, error) {
	p, ok := c.cfg.Profiles[strings.TrimSpace(name)]
	if !ok {
		return p, fmt.Errorf("profile %q is not configured; run agent-team profiles", name)
	}
	return p, nil
}

func (c *cli) member(ctx context.Context, args []string) error {
	if len(args) < 1 {
		return errors.New("member needs add, remove or update")
	}
	if slices.Contains(args, "--member-json") || slices.Contains(args, "--patch-json") || slices.Contains(args, "--expected-revision") {
		return c.structuredMember(ctx, args)
	}
	asJSON := len(args) > 1 && args[len(args)-1] == "--json"
	if asJSON {
		args = args[:len(args)-1]
	}
	switch args[0] {
	case "add":
		if len(args) != 3 {
			return errors.New("member add needs TEAM NAME=PROFILE[:DESCRIPTION]")
		}
		t, err := c.findTeam(ctx, args[1])
		if err != nil {
			return err
		}
		nm, err := c.memberSpec(args[2])
		if err != nil {
			return err
		}
		m, created, err := c.st.AddMember(ctx, t.ID, nm)
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(c.out).Encode(map[string]any{"member": m, "created": created})
		}
		if !created {
			fmt.Fprintf(c.out, "%s is already a member of %s\n", m.Name, t.Name)
			return nil
		}
		fmt.Fprintf(c.out, "%s joined %s with profile %s\n", m.Name, t.Name, m.Profile)
		return nil
	case "remove":
		if len(args) != 3 {
			return errors.New("member remove needs TEAM MEMBER")
		}
		t, err := c.findTeam(ctx, args[1])
		if err != nil {
			return err
		}
		m, err := c.st.RemoveMember(ctx, t.ID, args[2])
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%s has no member %q", t.Name, args[2])
		}
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(c.out).Encode(m)
		}
		fmt.Fprintf(c.out, "%s left %s; its task conversations remain in their daemons\n", m.Name, t.Name)
		return nil
	case "update":
		fs := flag.NewFlagSet("member update", flag.ContinueOnError)
		profile := fs.String("profile", "", "move the member to this profile (the member must be idle)")
		desc := fs.String("description", "", "new member description")
		if err := fs.Parse(reorder(args[1:])); err != nil {
			return err
		}
		if fs.NArg() != 2 {
			return errors.New("member update needs TEAM MEMBER [--profile P] [--description D]")
		}
		var newProfile, newDesc *string
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "profile":
				newProfile = profile
			case "description":
				newDesc = desc
			}
		})
		if newProfile == nil && newDesc == nil {
			return errors.New("member update needs --profile or --description")
		}
		if newProfile != nil {
			if _, err := c.profile(*newProfile); err != nil {
				return err
			}
		}
		t, err := c.findTeam(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		m, err := c.st.UpdateMember(ctx, t.ID, fs.Arg(1), newProfile, newDesc)
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%s has no member %q", t.Name, fs.Arg(1))
		}
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(c.out).Encode(m)
		}
		fmt.Fprintf(c.out, "%s updated: profile %s\n", m.Name, m.Profile)
		return nil
	}
	return fmt.Errorf("unknown member command %q", args[0])
}

func (c *cli) list(ctx context.Context) error {
	teams, err := c.st.Teams(ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "TEAM\tNAME\tMEMBERS\tGOAL")
	for _, t := range teams {
		members, err := c.st.Members(ctx, t.ID)
		if err != nil {
			return err
		}
		names := make([]string, 0, len(members))
		for _, m := range members {
			names = append(names, m.Name)
		}
		goal, _ := team.Truncate(oneLine(t.Goal), 60)
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", t.ID, t.Name, strings.Join(names, ", "), goal)
	}
	return w.Flush()
}

func (c *cli) findTeam(ctx context.Context, ref string) (team.Team, error) {
	t, err := c.st.FindTeam(ctx, ref)
	if errors.Is(err, store.ErrNotFound) {
		return t, fmt.Errorf("team %q not found", ref)
	}
	return t, err
}

func (c *cli) show(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("team show", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	all := fs.Bool("all", false, "list every retained job, not only unfinished and recent ones")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("team show needs TEAM")
	}
	t, err := c.findTeam(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	members, err := c.st.AllMembers(ctx, t.ID)
	if err != nil {
		return err
	}
	jobs, err := c.st.Jobs(ctx, t.ID)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(c.out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"team": t, "members": members, "jobs": jobs})
	}
	names := map[string]string{"": "user"}
	fmt.Fprintf(c.out, "Team %s  %s\nGoal: %s\n\nMembers:\n", t.ID, t.Name, t.Goal)
	w := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	var former []string
	for _, m := range members {
		names[m.ID] = m.Name
		if m.Removed {
			former = append(former, m.Name)
			continue
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\n", m.Name, m.Profile, m.Description)
	}
	w.Flush()
	if len(former) > 0 {
		fmt.Fprintf(c.out, "Former members: %s\n", strings.Join(former, ", "))
	}
	fmt.Fprintln(c.out, "\nActivity:")
	if hidden := hideOld(&jobs, *all); hidden > 0 {
		fmt.Fprintf(c.out, "  (%d earlier finished jobs; --all lists them)\n", hidden)
	}
	w = tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	for _, j := range jobs {
		from := names[j.SourceMemberID]
		detail := j.Error
		if j.Result != nil {
			detail = *j.Result
		}
		if j.Status == team.StatusWaitingInput && j.Permission != "" {
			detail = fmt.Sprintf("needs approval: agent-team task approve %s --version %d", j.ID[:8], j.ApprovalVersion)
		}
		detail, _ = team.Truncate(oneLine(detail), 100)
		fmt.Fprintf(w, "  %s\t%s\t%s → %s\t%s\t%s\n", j.ID[:8], j.Kind, from, names[j.MemberID], j.Status, detail)
	}
	return w.Flush()
}

// recentJobs is how many finished jobs team show lists besides unfinished ones.
const recentJobs = 20

// hideOld keeps unfinished jobs and the newest finished ones, in order, and
// returns how many it left out.
func hideOld(jobs *[]team.Job, all bool) int {
	if all {
		return 0
	}
	finished := 0
	for _, j := range *jobs {
		if team.Terminal(j.Status) {
			finished++
		}
	}
	skip := finished - recentJobs
	if skip <= 0 {
		return 0
	}
	kept := (*jobs)[:0]
	hidden := 0
	for _, j := range *jobs {
		if team.Terminal(j.Status) && hidden < skip {
			hidden++
			continue
		}
		kept = append(kept, j)
	}
	*jobs = kept
	return hidden
}

func (c *cli) delete(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("team delete needs TEAM")
	}
	t, err := c.findTeam(ctx, args[0])
	if err != nil {
		return err
	}
	if err = c.st.DeleteTeam(ctx, t.ID); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "team %s deleted; task conversations remain in their daemons\n", t.ID)
	return nil
}

// send submits a task with an optional local file grant.
// MEMBER may also be written as an @assignment at the start of the text.
func (c *cli) send(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	source := fs.String("grant-json", "", "read grants from stdin")
	asJSON := fs.Bool("json", false, "print JSON")
	key := fs.String("request-id", "", "idempotency key (default: random)")
	edit := fs.String("edit", "", "let the member edit this workspace-relative file")
	wait := fs.Bool("wait", false, "wait for the task, including the member's handoffs, and print its answer")
	timeout := fs.Duration("timeout", 0, "with --wait, give up after this long")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() < 2 || fs.NArg() < 3 && !strings.HasPrefix(fs.Arg(1), "@") {
		return errors.New("send needs TEAM MEMBER TEXT")
	}
	t, err := c.findTeam(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	if *key == "" {
		*key = randomKey()
	}
	members, err := c.st.Members(ctx, t.ID)
	if err != nil {
		return err
	}
	var m team.Member
	var body string
	if strings.HasPrefix(fs.Arg(1), "@") {
		if m, body, err = assignment(members, strings.Join(fs.Args()[1:], " ")); err != nil {
			return err
		}
	} else {
		var ok bool
		if m, ok = store.FindMember(members, fs.Arg(1)); !ok {
			return fmt.Errorf("%s has no member %q", t.Name, fs.Arg(1))
		}
		body = strings.Join(fs.Args()[2:], " ")
	}
	access, lease, err := c.grant(m, *edit)
	if err != nil {
		return err
	}
	job, created, err := c.submit(ctx, t, m, members, store.EnqueueRequest{TeamID: t.ID, Member: m.ID, Text: body, RequestKey: *key, Access: access, Target: *edit, WriteKey: lease}, *source)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(c.out).Encode(map[string]any{"root": job.Root, "teamRunId": job.Root, "job": job, "created": created})
	}
	if *wait {
		fmt.Fprintf(os.Stderr, "job %s\n", job.ID)
		return c.waitTask(ctx, job.Root, *timeout)
	}
	fmt.Fprintf(c.out, "job %s %s\n", job.ID, job.Status)
	return nil
}

func (c *cli) job(ctx context.Context, args []string, name string) (team.Job, error) {
	if len(args) < 1 {
		return team.Job{}, fmt.Errorf("%s needs JOB", name)
	}
	j, err := c.st.FindJob(ctx, args[0])
	if errors.Is(err, store.ErrNotFound) {
		return j, fmt.Errorf("job %q not found", args[0])
	}
	return j, err
}

// cancel stops the whole task a job belongs to, including its handoffs.
func (c *cli) cancel(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("cancel needs JOB")
	}
	root, err := c.st.WaitRoot(ctx, args[0])
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("job %q not found", args[0])
	}
	if err != nil {
		return err
	}
	if err = c.st.CancelTask(ctx, root); err != nil {
		return err
	}
	t, err := c.st.Task(ctx, root)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "task %s %s\n", short(root), t.Status)
	return nil
}

// reorder lets flags follow positional arguments.
func reorder(args []string) []string {
	var flags, rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && i+1 < len(args) && takesValue(a) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		rest = append(rest, a)
	}
	return append(flags, rest...)
}

func takesValue(flagName string) bool {
	switch strings.TrimLeft(flagName, "-") {
	case "json", "reject", "wait", "all":
		return false
	}
	return true
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func randomKey() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
