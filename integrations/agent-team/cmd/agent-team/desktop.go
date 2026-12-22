package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// Resolve the longest complete roster name, including names containing spaces.
func assignment(members []team.Member, text string) (team.Member, string, error) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "@") {
		return team.Member{}, "", errors.New("start the assignment with @member and a space")
	}
	text = text[1:]
	var selected team.Member
	var body string
	for i, ch := range text {
		if !unicode.IsSpace(ch) {
			continue
		}
		if m, ok := store.FindMember(members, text[:i]); ok {
			selected, body = m, strings.TrimSpace(text[i:])
		}
	}
	if selected.ID == "" || body == "" || !utf8.ValidString(body) {
		return selected, "", errors.New("specify a team member followed by the task")
	}
	return selected, body, nil
}

func (c *cli) grant(m team.Member, target string) (access, key string, err error) {
	p, ok := c.cfg.Profiles[m.Profile]
	if !ok {
		return "", "", errors.New("member profile is unavailable")
	}
	if target == "" {
		return "review", "", nil
	}
	if p.IsRemote() {
		return "", "", errors.New("edit grants require a local execution workspace")
	}
	key, err = team.ArtifactKey(p.Workspace, target)
	return "edit", key, err
}

// A bounded, versioned JSON contract for the desktop. Root/parent IDs and
// event sequences remain stable across reconnects and independent clients.
func (c *cli) taskCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("task needs a subcommand")
	}
	op := args[0]
	switch op {
	case "restrict":
		return c.restrict(ctx, args[1:])
	case "threads", "timeline", "collaborate", "rename", "delete", "stop", "retry", "skip":
		return c.threadCommand(ctx, op, args[1:], os.Stdin)
	}
	fs := flag.NewFlagSet("task "+op, flag.ContinueOnError)
	source := fs.String("grant-json", "", "read grants from stdin")
	edit := fs.String("edit", "", "relative artifact path")
	key := fs.String("request-id", "", "stable submission ID")
	memberID := fs.String("member-id", "", "explicit roster ID selected by the desktop")
	rev := fs.Int64("revision", 0, "policy revision")
	version := fs.Int64("version", 0, "approval instance")
	option := fs.String("option", "", "one-use option ID")
	reject := fs.Bool("reject", false, "decline this approval")
	evidence := fs.String("evidence", "", "user-verified evidence")
	digest := fs.String("sha256", "", "expected digest of the edited artifact")
	var brief team.ReviewBrief
	fs.StringVar(&brief.Materials, "materials", "", "source material or references")
	fs.StringVar(&brief.Version, "material-version", "", "revision of the supplied materials")
	fs.StringVar(&brief.Criteria, "criteria", "", "acceptance criteria")
	after := fs.Int64("after", 0, "exclusive event cursor")
	limit := fs.Int("limit", 100, "maximum entries")
	teamFilter := fs.String("team", "", "team-wide change feed")
	if err := fs.Parse(reorder(args[1:])); err != nil {
		return err
	}
	if fs.NArg() == 0 && !(op == "events" && *teamFilter != "") {
		return errors.New("team or task identifier required")
	}
	enc := json.NewEncoder(c.out)
	if op == "submit" {
		if fs.NArg() < 2 || *key == "" {
			return errors.New("task submit needs TEAM, an @assignment and --request-id")
		}
		t, err := c.findTeam(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		members, err := c.st.Members(ctx, t.ID)
		if err != nil {
			return err
		}
		body := strings.Join(fs.Args()[1:], " ")
		var m team.Member
		if *memberID == "" {
			m, body, err = assignment(members, body)
			if err != nil {
				return err
			}
		} else {
			var found bool
			m, found = store.FindMember(members, *memberID)
			if !found || m.ID != *memberID {
				return errors.New("selected member is no longer in the roster")
			}
		}
		access, lease, err := c.grant(m, *edit)
		if err != nil {
			return err
		}
		j, created, err := c.submit(ctx, t, m, members, store.EnqueueRequest{TeamID: t.ID, Member: m.ID, Text: body, RequestKey: *key, Access: access, Target: *edit, WriteKey: lease, Brief: brief}, *source)
		if err != nil {
			return err
		}
		return enc.Encode(map[string]any{"schemaVersion": 1, "created": created, "root": j.Root, "job": j})
	}
	if op == "events" {
		var root, teamID string
		var err error
		switch {
		case fs.NArg() == 1 && *teamFilter == "":
			root, err = c.st.WaitRoot(ctx, fs.Arg(0))
		case fs.NArg() == 0 && *teamFilter != "":
			var t team.Team
			t, err = c.findTeam(ctx, *teamFilter)
			teamID = t.ID
		default:
			return errors.New("select one task or --team TEAM for events")
		}
		if err != nil {
			return err
		}
		events, err := c.st.Events(ctx, teamID, root, *after, *limit)
		if err != nil {
			return err
		}
		cursor := *after
		if len(events) > 0 {
			cursor = events[len(events)-1].Seq
		} else {
			events = []team.Event{}
		}
		return enc.Encode(map[string]any{"schemaVersion": 1, "events": events, "cursor": cursor})
	}
	if fs.NArg() != 1 {
		return errors.New("specify exactly one task or job")
	}
	if op == "approve" {
		if *version < 1 || *reject == (*option != "") {
			return errors.New("specify --version and exactly one of --reject or --option")
		}
		j, err := c.st.FindJob(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		if *reject {
			*option = "reject"
		}
		j, err = c.st.Decide(ctx, j.ID, *option, *version)
		if err != nil {
			return err
		}
		return enc.Encode(map[string]any{"schemaVersion": 1, "job": j})
	}
	root, err := c.st.WaitRoot(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	switch op {
	case "show":
	case "cancel-step":
		j, err := c.st.FindJob(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		if !team.Terminal(j.Status) {
			if _, err = c.st.Cancel(ctx, j.ID); err != nil {
				return err
			}
		}
	case "cancel":
		if err = c.st.CancelTask(ctx, root); err != nil {
			return err
		}
	case "policy":
		j, err := c.st.Job(ctx, root)
		if err != nil {
			return err
		}
		members, err := c.st.Members(ctx, j.TeamID)
		if err != nil {
			return err
		}
		m, ok := store.FindMember(members, j.MemberID)
		if !ok {
			return errors.New("member left the team")
		}
		if j.Profile != "" {
			m.Profile = j.Profile
		}
		access, lease, err := c.grant(m, *edit)
		if err != nil {
			return err
		}
		if err = c.st.SetPolicy(ctx, root, *rev, access, *edit, lease); err != nil {
			return err
		}
	case "accept":
		t, err := c.st.Task(ctx, root)
		if err != nil {
			return err
		}
		if t.Policy.Access == "edit" {
			members, err := c.st.AllMembers(ctx, t.TeamID)
			if err != nil {
				return err
			}
			m, ok := store.FindMember(members, t.MemberID)
			if !ok {
				return errors.New("member workspace is unavailable")
			}
			if len(t.Steps) > 0 && t.Steps[0].Profile != "" {
				m.Profile = t.Steps[0].Profile
			}
			p := c.cfg.Profiles[m.Profile]
			if _, err = team.ArtifactKey(p.Workspace, t.Policy.Target); err != nil {
				return err
			}
			dir, err := os.OpenRoot(p.Workspace)
			if err != nil {
				return err
			}
			defer dir.Close()
			file, err := dir.Open(filepath.FromSlash(t.Policy.Target))
			if err != nil {
				return err
			}
			defer file.Close()
			h := sha256.New()
			if _, err = io.Copy(h, file); err != nil {
				return err
			}
			actual := hex.EncodeToString(h.Sum(nil))
			if !strings.EqualFold(*digest, actual) {
				return errors.New("artifact does not match the supplied --sha256")
			}
			*digest = actual
		}
		if err = c.st.Accept(ctx, root, *rev, *evidence, *digest); err != nil {
			return err
		}
	default:
		return errors.New("unknown task operation")
	}
	t, err := c.st.Task(ctx, root)
	if err != nil {
		return err
	}
	return enc.Encode(map[string]any{"schemaVersion": 1, "task": t})
}
