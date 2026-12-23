package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

type preflight func(context.Context, *config.Config, []team.Member, store.RunInput, bool) (map[string]store.Prepared, error)

func (c *cli) readJSON(source string, dst any) error {
	if source != "-" {
		return team.Invalid("JSON input must use stdin (-)")
	}
	input := c.in
	if input == nil {
		input = os.Stdin
	}
	return team.DecodeRequest(input, dst)
}
func (c *cli) verifyMembers(ctx context.Context, roster []team.Member) error {
	if len(roster) == 0 {
		return nil
	}
	in := store.RunInput{}
	for _, m := range roster {
		in.MemberIDs = append(in.MemberIDs, m.ID)
	}
	if c.verify == nil {
		return nil
	}
	_, err := c.verify(ctx, c.cfg, roster, in, false)
	return err
}
func (c *cli) structuredMember(ctx context.Context, args []string) error {
	op := args[0]
	fs := flag.NewFlagSet("member "+op, flag.ContinueOnError)
	rev := fs.Int64("expected-revision", 0, "team revision")
	fs.Bool("json", false, "print JSON")
	member := fs.String("member-json", "", "member from stdin")
	patch := fs.String("patch-json", "", "patch from stdin")
	if err := fs.Parse(reorder(args[1:])); err != nil {
		return err
	}
	if *rev <= 0 || fs.NArg() < 1 {
		return team.Invalid("TEAM and expected-revision required")
	}
	t, err := c.findTeam(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	if t.Revision != *rev {
		return team.Invalid("revision_conflict: currentRevision=%d", t.Revision)
	}
	var m team.Member
	var created bool
	switch {
	case op == "add" && fs.NArg() == 1 && *patch == "":
		var nm store.NewMember
		if err = c.readJSON(*member, &nm); err != nil {
			return err
		}
		m, err = store.PreviewMember(t.ID, nm)
		if err != nil {
			return err
		}
		if err = c.verifyMembers(ctx, []team.Member{m}); err != nil {
			return err
		}
		m, created, err = c.st.AddMember(ctx, t.ID, nm, *rev)
	case op == "update" && fs.NArg() == 2 && *member == "":
		var edits store.MemberPatch
		if err = c.readJSON(*patch, &edits); err != nil {
			return err
		}
		roster, e := c.st.Members(ctx, t.ID)
		if e != nil {
			return e
		}
		current, ok := store.FindMember(roster, fs.Arg(1))
		if !ok {
			return store.ErrNotFound
		}
		for dst, src := range map[*string]*string{&current.Profile: edits.Profile, &current.Seat: edits.Seat, &current.Role: edits.Role, &current.Model: edits.Model, &current.ReasoningEffort: edits.ReasoningEffort, &current.Permission: edits.Permission} {
			if src != nil {
				*dst = *src
			}
		}
		if err = c.verifyMembers(ctx, []team.Member{current}); err != nil {
			return err
		}
		m, err = c.st.PatchMember(ctx, t.ID, current.ID, *rev, edits)
	default:
		return team.Invalid("member add/update requires a JSON document and the corresponding identifiers")
	}
	if err != nil {
		return err
	}
	roster, err := c.st.Members(ctx, t.ID)
	if err != nil {
		return err
	}
	if created || op == "update" {
		t.Revision++
	}
	return json.NewEncoder(c.out).Encode(map[string]any{"teamId": t.ID, "revision": t.Revision, "member": m, "members": roster, "created": created})
}
func (c *cli) submit(ctx context.Context, t team.Team, m team.Member, roster []team.Member, req store.EnqueueRequest, source string) (team.Job, bool, error) {
	if source != "" {
		if req.Target != "" {
			return team.Job{}, false, team.Invalid("choose a grant or --edit")
		}
		if err := c.readJSON(source, &req.Input); err != nil {
			return team.Job{}, false, err
		}
		if !slices.Contains(req.Input.MemberIDs, m.ID) {
			return team.Job{}, false, team.Invalid("target outside participants")
		}
	}
	seen, err := c.st.HasSubmission(ctx, team.Identity(t.ID, "user", strings.TrimSpace(req.RequestKey)))
	if err != nil {
		return team.Job{}, false, err
	}
	if !seen && c.verify != nil {
		in := req.Input
		if len(in.MemberIDs) == 0 {
			in.MemberIDs = []string{m.ID}
		}
		if req.Target != "" {
			in.Grants = []team.Grant{{MemberID: m.ID, WriteFiles: []string{req.Target}}}
		}
		if in.ExpectedTeamRevision != 0 && in.ExpectedTeamRevision != t.Revision {
			return team.Job{}, false, team.Invalid("revision_conflict: currentRevision=%d", t.Revision)
		}
		req.Input.Prepared, err = c.verify(ctx, c.cfg, roster, in, false)
		if err != nil {
			return team.Job{}, false, err
		}
		req.VerifiedRevision = t.Revision
	}
	return c.st.Enqueue(ctx, req)
}
func (c *cli) restrict(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("task restrict", flag.ContinueOnError)
	run := fs.String("run", "", "run ID")
	rev := fs.Int64("expected-revision", 0, "policy revision")
	source := fs.String("grant-json", "", "grant from stdin")
	fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *run == "" || *rev <= 0 {
		return team.Invalid("specify run and expected-revision")
	}
	var g team.Grant
	if err := c.readJSON(*source, &g); err != nil {
		return err
	}
	ids, err := c.st.Restrict(ctx, *run, *rev, g)
	if err != nil {
		return err
	}
	return json.NewEncoder(c.out).Encode(map[string]any{"policyRevision": *rev + 1, "revoked": ids})
}
func (c *cli) collaborate(ctx context.Context, ref, thread, key string, in io.Reader) error {
	var req store.CollaborationRequest
	if err := team.DecodeRequest(in, &req); err != nil {
		return err
	}
	t, err := c.findTeam(ctx, ref)
	if err != nil {
		return err
	}
	id := team.Identity(t.ID, "desktop-plan", strings.TrimSpace(key))
	if _, err = c.st.RunSummary(ctx, id); errors.Is(err, store.ErrNotFound) && c.verify != nil {
		roster, e := c.st.Members(ctx, t.ID)
		if e != nil {
			return e
		}
		ids := req.MemberIDs
		if len(ids) == 0 && thread != "" {
			turns, e := c.st.Timeline(ctx, thread)
			if e != nil {
				return e
			}
			if len(turns) > 0 {
				ids = turns[len(turns)-1].MemberIDs
			}
		}
		if len(ids) == 0 {
			for _, m := range roster {
				ids = append(ids, m.ID)
			}
		}
		policy := req.CompletionPolicy
		if policy == "" {
			policy = t.CompletionPolicy
		}
		if len(ids) == 1 {
			policy = "free"
		}
		approval, err := team.ThreadApproval(req.Approval)
		if err != nil {
			return err
		}
		input := store.RunInput{MemberIDs: ids, Inherit: true, Policy: policy, Approval: approval}
		if req.ReplyTo != "" {
			input, err = c.st.ReplyInput(ctx, t.ID, thread, req)
			if err != nil {
				return err
			}
		}
		req.Prepared, err = c.verify(ctx, c.cfg, roster, input, true)
		if err != nil {
			return err
		}
		req.VerifiedRevision = t.Revision
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if _, err = c.st.Collaborate(ctx, t.ID, thread, key, req, c.cfg.GrantKey); err != nil {
		return err
	}
	summary, err := c.st.RunSummary(ctx, id)
	if err != nil {
		return err
	}
	return json.NewEncoder(c.out).Encode(summary)
}
