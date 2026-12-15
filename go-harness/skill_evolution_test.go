package deerflow

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
)

type skillValidatorFunc func(context.Context, harness.SkillValidationInput) (harness.SkillValidationReport, error)

func (f skillValidatorFunc) Validate(ctx context.Context, input harness.SkillValidationInput) (harness.SkillValidationReport, error) {
	return f(ctx, input)
}

func skillEvolutionClient(t *testing.T, builtin ...bool) (*Client, Config) {
	t.Helper()
	_, cfg := skillFixture(t)
	cfg.Engine = engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		return harness.RunResult{}, nil
	})
	cfg.Skills.Install = []harness.SkillInstall{{SourceID: "project", Directory: "research", Enabled: true}}
	if len(builtin) > 0 && builtin[0] {
		cfg.Skills.BuiltinSources = []string{"project"}
	}
	cfg.SkillValidator = skillValidatorFunc(func(_ context.Context, in harness.SkillValidationInput) (harness.SkillValidationReport, error) {
		return harness.SkillValidationReport{ValidatorVersion: "fixture-review-v1", BaseVersion: in.Proposal.Base.Version, CandidateVersion: in.Proposal.CandidateVersion, Security: "passed", Behavior: "not_run"}, nil
	})
	c, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, cfg
}

func submitSkillEdit(t *testing.T, c *Client, key, body string) harness.SkillProposal {
	t.Helper()
	head, err := c.GetSkillHead(context.Background(), "project", "research")
	if err != nil {
		t.Fatal(err)
	}
	p, err := c.SubmitSkillProposal(context.Background(), harness.SkillProposalRequest{SourceID: "project", Name: "research", RequestKey: key, Action: "edit", Base: head, Reason: "Explicit user improvement", Files: map[string][]byte{"SKILL.md": []byte("---\nname: research\ndescription: Research a source\n---\n" + body + "\n")}})
	if err != nil || p.Status != "pending_review" {
		t.Fatalf("submit: %+v %v", p, err)
	}
	return p
}

func skillManagementCall(t *testing.T, c *Client, fields map[string]any) (any, error) {
	t.Helper()
	request := localhost.ManagementRequest{Operation: fields["operation"].(string), Fields: map[string]json.RawMessage{}}
	for k, v := range fields {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		request.Fields[k] = data
	}
	return c.ManageLocal(context.Background(), request)
}

func TestSkillEvolutionSDKAndAuthenticatedManagement(t *testing.T) {
	c, cfg := skillEvolutionClient(t)
	ctx := context.Background()
	p := submitSkillEdit(t, c, "edit-one", "Reviewed next steps")
	host, err := localhost.New(localhost.Config{RuntimeDir: t.TempDir(), Manage: c.ManageLocal, ServeACP: func(context.Context, io.ReadCloser, io.WriteCloser) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := host.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	call := func(fields map[string]any) map[string]json.RawMessage {
		t.Helper()
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(ep.Host, fmt.Sprint(ep.Port)), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, err = fmt.Fprintf(conn, "DFACP/1 %s MANAGE\n", ep.Token)
		if err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(conn)
		if line, err := reader.ReadString('\n'); err != nil || strings.TrimSpace(line) != "OK" {
			t.Fatalf("handshake: %q %v", line, err)
		}
		if err = json.NewEncoder(conn).Encode(fields); err != nil {
			t.Fatal(err)
		}
		var response map[string]json.RawMessage
		if err = json.NewDecoder(reader).Decode(&response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	response := call(map[string]any{"operation": "skill.activity.list", "limit": 1})
	var activity struct{ Items []json.RawMessage }
	if string(response["ok"]) != "true" || json.Unmarshal(response["data"], &activity) != nil || activity.Items == nil || len(activity.Items) != 0 {
		t.Fatalf("a standalone SDK proposal appeared in automatic activity: %s", response)
	}
	projected, err := c.GetSkillProposal(ctx, p.ID)
	if err != nil || projected.Base != p.Base || projected.OverlayBase != nil || projected.Target != p.Target || !strings.Contains(projected.Diff, "+Reviewed next steps") {
		t.Fatal("SDK lost file source identity or diff", err)
	}
	for _, operation := range []string{"proposal.approve", "proposal.reject", "proposal.get", "proposal.history", "proposal.rollback", "proposal.submit", "proposal.review_retry", "proposal.source_review"} {
		response = call(map[string]any{"operation": operation, "proposal_id": p.ID, "expected_state_version": p.StateVersion})
		if string(response["ok"]) != "false" || string(response["code"]) != `"unsupported_operation"` {
			t.Fatalf("retired manual operation accepted: %s %s", operation, response)
		}
	}
	// Standalone SDK publication and rollback stay bound to the original head.
	if _, err := c.ApproveSkillProposal(ctx, p.ID, harness.SkillReview{ExpectedStateVersion: p.StateVersion, Actor: "legacy-fixture"}); err != nil {
		t.Fatal(err)
	}
	head, err := c.GetSkillHead(ctx, "project", "research")
	if err != nil || head.Version != p.CandidateVersion {
		t.Fatalf("published: %+v %v", head, err)
	}
	history, err := c.ListSkillHistory(ctx, harness.SkillQuery{Limit: 10})
	if err != nil || len(history.Publications) != 2 || history.Publications[0].OverlayBase != nil || history.Publications[1].OverlayBase != nil {
		t.Fatal("SDK history lost source identity", history, err)
	}
	rollback := harness.SkillRollback{SourceID: "project", Name: "research", Revision: 1, Expected: head, RequestKey: "restore-original", Actor: "operator"}
	for range 2 {
		if _, err = c.RollbackSkill(ctx, rollback); err != nil {
			t.Fatal("rollback", err)
		}
	}
	rolled, err := c.GetSkillHead(ctx, "project", "research")
	if err != nil || rolled.Version != p.Base.Version || rolled.StateVersion != head.StateVersion+1 {
		t.Fatalf("rolled: %+v %v", rolled, err)
	}
	// A user action based on the pre-rollback head must not silently overwrite it.
	rollback.RequestKey = "new-stale-request"
	if _, err = c.RollbackSkill(ctx, rollback); !errors.Is(err, harness.ErrSkillConflict) {
		t.Fatal("stale rollback", err)
	}
	if err = host.Close(); err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, err := reopened.GetSkillHead(ctx, "project", "research"); err != nil || got != rolled {
		t.Fatalf("restart: %+v %v", got, err)
	}
	if got, err := reopened.GetSkillProposal(ctx, p.ID); err != nil || got.Status != "published" || got.PublishedRevision != 2 {
		t.Fatalf("saved review: %+v %v", got, err)
	}
}

func TestSkillEvolutionManagementInvalidFieldsAndRejection(t *testing.T) {
	c, _ := skillEvolutionClient(t)
	p := submitSkillEdit(t, c, "reject", "Candidate to reject")
	for _, fields := range []map[string]any{
		{"operation": "skill.activity.get", "job_id": nil},
		{"operation": "skill.activity.get", "job_id": p.ID},
		{"operation": "skill.activity.get", "job_id": "smj_test", "proposal_id": p.ID},
		{"operation": "skill.activity.list", "limit": 1.5},
		{"operation": "skill.activity.list", "status": "anything"},
		{"operation": "skill.activity.list", "status": nil},
		{"operation": "skill.activity.list", "status": "pending_review"},
		{"operation": "skill.activity.list", "needs_attention": true},
		{"operation": "skill.activity.list", "name": "research", "name_contains": "res"},
		{"operation": "skill.activity.list", "cursor": "bad"},
	} {
		_, err := skillManagementCall(t, c, fields)
		var known *localhost.ManagementError
		if !errors.As(err, &known) || known.Code != "invalid_request" {
			t.Fatalf("request %+v: %v", fields, err)
		}
	}
	for range 2 {
		_, err := c.RejectSkillProposal(context.Background(), p.ID, harness.SkillReview{Actor: "operator", ExpectedStateVersion: p.StateVersion, Note: "Needs clearer evidence"})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.ApproveSkillProposal(context.Background(), p.ID, harness.SkillReview{ExpectedStateVersion: p.StateVersion, Actor: "desktop"}); !errors.Is(err, harness.ErrSkillConflict) {
		t.Fatalf("approved rejected proposal: %v", err)
	}
	if head, err := c.GetSkillHead(context.Background(), "project", "research"); err != nil || head != p.Base {
		t.Fatalf("rejection changed head: %+v %v", head, err)
	}
}

func TestSkillEvolutionSDKWithoutValidatorFailsClosed(t *testing.T) {
	c, cfg := skillEvolutionClient(t)
	_ = c.Close()
	cfg.SkillValidator = nil
	c, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	head, err := c.GetSkillHead(context.Background(), "project", "new-skill")
	if err != nil {
		t.Fatal(err)
	}
	p, err := c.SubmitSkillProposal(context.Background(), harness.SkillProposalRequest{SourceID: "project", Name: "new-skill", RequestKey: "new", Action: "create", Base: head, Files: map[string][]byte{"SKILL.md": []byte("---\nname: new-skill\ndescription: New task\n---\nFollow the approved task.\n")}})
	if err != nil || p.Status != "failed" {
		t.Fatalf("validator unavailable: %+v %v", p, err)
	}
	if _, err = c.ApproveSkillProposal(context.Background(), p.ID, harness.SkillReview{ExpectedStateVersion: p.StateVersion, Actor: "desktop"}); !errors.Is(err, harness.ErrSkillConflict) {
		t.Fatalf("invalid candidate approved: %v", err)
	}
}
