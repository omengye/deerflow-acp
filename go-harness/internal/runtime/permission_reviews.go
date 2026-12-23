package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	pr "github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
)

// One service per Harness. Reload swaps the unbound model without changing
// in-flight batches. A batch can only contain calls from one run and role.
type PermissionReviews struct {
	store  *Store
	model  atomic.Pointer[pr.Reviewer]
	mu     sync.Mutex
	groups map[string][]*reviewItem
}

func NewPermissionReviews(store *Store, r *pr.Reviewer) *PermissionReviews {
	v := &PermissionReviews{store: store, groups: make(map[string][]*reviewItem)}
	v.Reload(r)
	return v
}
func (v *PermissionReviews) Reload(r *pr.Reviewer) { v.model.Store(r) }

type ReviewSummary struct {
	At       string        `json:"at"`
	Tool     string        `json:"tool"`
	Source   string        `json:"source"`
	Decision string        `json:"decision"`
	Reason   string        `json:"reason"`
	Model    string        `json:"model"`
	Elapsed  int64         `json:"elapsed_ms"`
	Batch    string        `json:"batch"`
	Usage    harness.Usage `json:"usage"`
}

func (s *Service) RecentPermissionReviews(ctx context.Context) ([]ReviewSummary, error) {
	rows, err := s.Store.db.QueryContext(ctx, `SELECT review FROM harness_permission_audit_logs WHERE review IS NOT NULL ORDER BY seq DESC LIMIT 30`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReviewSummary{}
	for rows.Next() {
		var raw []byte
		var item ReviewSummary
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type reviewItem struct {
	op      pr.Operation
	done    chan struct{}
	verdict pr.Verdict
	summary ReviewSummary
}

func (v *PermissionReviews) batch(ctx context.Context, key string, model *pr.Reviewer, e pr.Evidence, item *reviewItem) error {
	item.done = make(chan struct{})
	v.mu.Lock()
	pending := v.groups[key]
	leader := len(pending) == 0
	v.groups[key] = append(pending, item)
	v.mu.Unlock()
	if leader {
		// Let concurrent Eino tool calls arrive. Do not spawn work that might
		// outlive the attempt or detach it from the owning budget.
		select {
		case <-ctx.Done():
		case <-time.After(8 * time.Millisecond):
		}
		v.mu.Lock()
		group := v.groups[key]
		delete(v.groups, key)
		v.mu.Unlock()
		v.runBatch(ctx, model, e, group)
	}
	select {
	case <-item.done:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (v *PermissionReviews) runBatch(ctx context.Context, model *pr.Reviewer, e pr.Evidence, group []*reviewItem) {
	for len(group) > 0 {
		n := min(pr.MaxBatch, len(group))
		e.Operations = nil
		for _, request := range group[:n] {
			e.Operations = append(e.Operations, request.op)
		}
		for len(e.Operations) > 1 {
			if b, _ := json.Marshal(e); len(b) <= pr.MaxBytes {
				break
			}
			e.Operations = e.Operations[:len(e.Operations)-1]
		}
		n = len(e.Operations)
		start := time.Now()
		verdicts, usage := model.Review(ctx, e)
		id, ms := NewID(), time.Since(start).Milliseconds()
		// Local fallbacks are review decisions but do not consume an inference.
		if model == nil || model.Generate == nil || verdicts[0].Reason == "missing_evidence" || verdicts[0].Reason == "incomplete_or_sensitive" {
			id, ms = "", 0
		}
		for i, r := range group[:n] {
			r.verdict = verdicts[i]
			r.summary.Batch, r.summary.Elapsed = id, ms
			if i == 0 {
				r.summary.Usage = usage
			}
			close(r.done)
		}
		group = group[n:]
	}
}

func reviewText(input []harness.Content) string {
	var parts []string
	for _, c := range input {
		if c.Type != "text" {
			return ""
		}
		// Channel adapters mark appended quotations. They are evidence for
		// execution only and cannot extend the original user's authority.
		text, _, _ := strings.Cut(c.Text, "\n\n【引用")
		parts = append(parts, text)
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func reviewSource(x harness.Session) string {
	switch {
	case x.TeamControlled():
		return "team"
	case strings.HasPrefix(x.AutomationScope, "schedule:"):
		return "schedule"
	case strings.HasPrefix(x.AutomationScope, "task:"):
		return "background"
	case x.AutomationScope != "":
		return "channel"
	default:
		return "desktop"
	}
}

// Team prompts contain a coordinator-owned envelope as well as previous model
// results, the roster and a job assignment. Only the user's own request or
// collaboration goal can authorize work. Never send the rest as user intent.
func teamReviewGoal(text string) (goal, assignment string) {
	start := strings.LastIndex(text, "\n{\n")
	if start < 0 {
		return "", ""
	}
	var prompt struct {
		Job         string `json:"team_job_id"`
		Request     string `json:"request"`
		RequestedBy any    `json:"requested_by"`
		Team        struct {
			Collaboration *struct{ Goal, Delivery string } `json:"collaboration"`
		} `json:"team"`
	}
	if json.Unmarshal([]byte(text[start:]), &prompt) != nil || prompt.Job == "" {
		return "", ""
	}
	if c := prompt.Team.Collaboration; c != nil {
		assignment = prompt.Request
		if c.Delivery == "text" {
			assignment += "\nText delivery only. Do not create or modify files."
		}
		return strings.TrimSpace(c.Goal), assignment
	}
	if who, ok := prompt.RequestedBy.(string); ok && who == "user" {
		return strings.TrimSpace(prompt.Request), ""
	}
	return "", prompt.Request
}

// Read only the original input, subsequent user instructions, tool names and
// exact hashes of successful writes. No assistant prose or tool output is
// treated as the user's intent. All cursors are closed before network I/O.
func (v *PermissionReviews) evidence(ctx context.Context, req harness.RunRequest, source string) (pr.Evidence, map[string]string, error) {
	x := req.Session
	e := pr.Evidence{Workspace: x.CWD, Role: x.Role, Team: x.Team}
	root := req.RootBudgetID
	if root == "" {
		root = req.RunID
	}
	var raw []byte
	err := v.store.db.QueryRowContext(ctx, `SELECT content FROM harness_inputs WHERE run_id=?`, root).Scan(&raw)
	if err != nil {
		return e, nil, err
	}
	var input []harness.Content
	if err = json.Unmarshal(raw, &input); err != nil {
		return e, nil, err
	}
	e.Goal = reviewText(input)
	if x.Team != nil {
		e.Goal, e.Assignment = teamReviewGoal(e.Goal)
	}
	if root != req.RunID && source == "background" {
		e.Assignment = reviewText(req.Input)
	}
	rows, err := v.store.db.QueryContext(ctx, `SELECT text FROM harness_steering WHERE run_id=? AND status IN ('accepted','applied') ORDER BY sequence`, root)
	if err != nil {
		return e, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var update string
		if err = rows.Scan(&update); err != nil {
			return e, nil, err
		}
		if e.Goal != "" {
			e.Goal += "\n" + update
		}
	}
	if err = rows.Err(); err != nil {
		return e, nil, err
	}
	rows2, err := v.store.db.QueryContext(ctx, `SELECT e.event FROM harness_events e JOIN harness_tool_receipts t ON t.run_id=e.run_id AND t.tool_call_id=json_extract(CAST(e.event AS TEXT),'$.toolCallId') WHERE e.run_id=? AND e.session_id=? AND t.state='completed' AND json_extract(CAST(e.event AS TEXT),'$.kind')='tool_start' ORDER BY e.sequence DESC LIMIT 32`, req.RunID, x.ID)
	if err != nil {
		return e, nil, err
	}
	defer rows2.Close()
	writes := map[string]string{}
	for rows2.Next() {
		if err = rows2.Scan(&raw); err != nil {
			return e, nil, err
		}
		var event harness.RunEvent
		if err = json.Unmarshal(raw, &event); err != nil {
			return e, nil, err
		}
		if len(e.Recent) < 8 {
			e.Recent = append(e.Recent, event.ToolName)
		}
		if event.ToolName != "write_file" {
			continue
		}
		var file struct{ Path, Content string }
		if json.Unmarshal(event.Arguments, &file) != nil {
			continue
		}
		if rel, ok := pr.Relative(x.CWD, file.Path); ok && writes[rel] == "" {
			writes[rel] = pr.Digest(file.Content)
		}
	}
	return e, writes, rows2.Err()
}

func reviewBinding(x harness.Session, p harness.PermissionRequest) string {
	raw, _ := json.Marshal([]any{pr.Version, x.ID, x.CWD, x.ConfigVersion, x.ApprovalMode, x.AutomationScope, x.Team, x.Role, x.RoleRevision, p.ID, p.RunID, p.ToolCallID, p.ToolName, p.TrustedBuiltin, p.MCPServer, p.MCPTool, p.ExternalACPParentID, executionDigest(p.Arguments)})
	return executionDigest(raw)
}

func (v *PermissionReviews) previous(ctx context.Context, x harness.Session, p harness.PermissionRequest) (string, error) {
	if v == nil {
		return "", nil
	}
	var binding, decision string
	err := v.store.db.QueryRowContext(ctx, `SELECT binding,decision FROM harness_permission_reviews WHERE run_id=? AND intent_id=?`, p.RunID, p.ID).Scan(&binding, &decision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if binding != reviewBinding(x, p) {
		return "", harness.ErrExecutionConflict
	}
	return decision, nil
}

func (v *PermissionReviews) review(ctx context.Context, req harness.RunRequest, p harness.PermissionRequest, source, role string) (string, error) {
	if v == nil || v.model.Load() == nil {
		return "", nil
	}
	x := req.Session
	if d, err := v.previous(ctx, x, p); err != nil || d != "" {
		return d, err
	}
	model := v.model.Load()
	if model == nil {
		return "", nil
	}
	e, writes, err := v.evidence(ctx, req, source)
	if err != nil {
		return "", err
	}
	op, complete := pr.OperationFor(x, p, writes)
	scripts := map[string]string{}
	for rel, content := range op.Scripts {
		scripts[rel] = pr.Digest(content)
	}
	hashes, _ := json.Marshal(scripts)
	raw, _ := json.Marshal([]any{p.ToolName, p.TrustedBuiltin, p.MCPServer, p.MCPTool, p.ExternalACPParentID, p.Arguments, scripts, op.Program, role, e.Goal})
	operation := executionDigest(raw)
	var denied bool
	err = v.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_permission_reviews WHERE run_id=? AND operation=? AND decision='DENY')`, p.RunID, operation).Scan(&denied)
	if err != nil {
		return "", err
	}
	item := &reviewItem{op: op, summary: ReviewSummary{Tool: auditName(p.ToolName), Model: model.Model, Source: source}}
	if p.ExternalACPParentID != "" {
		// The remote title can be free-form text including arguments.
		item.summary.Tool = "external_acp"
	}
	switch {
	case denied:
		item.verdict = pr.Verdict{Decision: pr.Deny, Reason: "repeated_denial"}
	case !complete:
		item.verdict = pr.Verdict{Decision: pr.Ask, Reason: "missing_evidence"}
	default:
		key, _ := json.Marshal([]any{req.RunID, source, role, model.Model, e})
		if err = v.batch(ctx, executionDigest(key), model, e, item); err != nil {
			return "", err
		}
	}
	item.summary.At, item.summary.Decision, item.summary.Reason = timestamp(), item.verdict.Decision, item.verdict.Reason
	data, err := json.Marshal(item.summary)
	if err != nil {
		return "", err
	}
	err = withExecutionTransaction(ctx, v.store, func(tx *sql.Tx) error {
		reviewID := NewID()
		inserted, err := tx.ExecContext(ctx, `INSERT INTO harness_permission_reviews(id,run_id,intent_id,call_id,binding,operation,decision,reason,scripts,summary) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(run_id,intent_id) DO NOTHING`, reviewID, p.RunID, p.ID, p.ToolCallID, reviewBinding(x, p), operation, item.verdict.Decision, item.verdict.Reason, string(hashes), data)
		if err != nil {
			return err
		}
		if count, _ := inserted.RowsAffected(); count == 0 {
			return nil
		}
		if op.Program != nil && item.verdict.Decision == pr.Allow {
			pin, _ := json.Marshal(op.Program)
			if _, err = tx.ExecContext(ctx, "INSERT INTO harness_permission_program_pins(review_id,digest) VALUES(?,?)", reviewID, executionDigest(pin)); err != nil {
				return err
			}
		}
		return auditReviewTx(ctx, tx, p, x, item.summary, data, len(scripts), op.Program != nil)
	})
	if err != nil {
		return "", err
	}
	decision, err := v.previous(ctx, x, p)
	if err == nil && decision == item.verdict.Decision {
		pr.Report(ctx, item.verdict)
	}
	return decision, err
}

// Grant consumption is the last host-controlled point before dispatch.
// The receipt already pins the exact original arguments, but a referenced
// file could have changed during review, checkpointing or Team coordination.
func verifyReviewTx(ctx context.Context, tx *sql.Tx, p harness.PermissionRequest) error {
	var raw, cwd, programPin string
	err := tx.QueryRowContext(ctx, `SELECT r.scripts,s.cwd,coalesce(pin.digest,'') FROM harness_permission_reviews r LEFT JOIN harness_permission_program_pins pin ON pin.review_id=r.id JOIN harness_sessions s ON s.id=? WHERE r.run_id=? AND r.intent_id=? AND r.call_id=? AND r.decision='ALLOW'`, p.SessionID, p.RunID, p.ID, p.ToolCallID).Scan(&raw, &cwd, &programPin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var paths map[string]string
	if json.Unmarshal([]byte(raw), &paths) != nil {
		return harness.ErrExecutionConflict
	}
	if programPin != "" {
		op, ok := pr.OperationFor(harness.Session{CWD: cwd}, p, paths)
		pin, _ := json.Marshal(op.Program)
		if !ok || op.Program == nil || executionDigest(pin) != programPin {
			return harness.ErrExecutionConflict
		}
		return nil
	}
	for rel, digest := range paths {
		if _, ok := pr.ReadScript(cwd, rel, digest); !ok {
			return harness.ErrExecutionConflict
		}
	}
	return nil
}
