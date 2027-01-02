package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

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
	Detail   string        `json:"detail,omitempty"`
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
		// Let concurrent ADK tool calls arrive. Do not spawn work that might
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
		verdicts, usage, called := model.Review(ctx, e)
		id, ms := NewID(), time.Since(start).Milliseconds()
		// Local fallbacks are review decisions but do not consume an inference.
		if !called {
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
	hasImage := false
	for _, c := range input {
		switch c.Type {
		case "text":
			// Channel adapters mark appended quotations. They are evidence for
			// execution only and cannot extend the original user's authority.
			text, _, _ := strings.Cut(c.Text, "\n\n【引用")
			if text = strings.TrimSpace(text); text != "" {
				parts = append(parts, text)
			}
		case "image":
			hasImage = true
		default:
			return ""
		}
	}
	if len(parts) == 0 {
		return ""
	}
	joined := strings.Join(parts, "\n")
	if hasImage {
		joined += "\n[user attached image]"
	}
	return joined
}

func isShortConfirmation(goal string) bool {
	trimmed := strings.TrimSpace(goal)
	trimmed = strings.TrimRight(trimmed, ".,!?;:~。，！？；：～… \t\r\n")
	trimmed = strings.ToLower(strings.TrimSpace(trimmed))
	if trimmed == "" || utf8.RuneCountInString(trimmed) > 24 {
		return false
	}
	switch trimmed {
	case "ok", "okay", "yes", "yep", "yeah", "sure", "go", "go ahead", "go on", "keep going", "carry on",
		"proceed", "proceed with the plan", "continue", "continue implementation", "do it", "confirmed", "approve",
		"好", "好的", "好啊", "行", "行的", "可以", "嗯", "嗯嗯", "是的", "对",
		"继续", "继续吧", "继续实施", "继续执行", "继续做", "按计划继续", "按方案继续",
		"开始", "开始吧", "开始实施", "开始执行", "按这个来", "同意", "确认", "没问题":
		return true
	}
	return false
}

func truncateReviewUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return strings.TrimSpace(s[:end])
}

func excerptProposal(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	const headMax, tailMax = 400, 800
	head := truncateReviewUTF8(s, min(headMax, maxBytes/3))
	tailStart := len(s) - min(tailMax, maxBytes-len(head))
	if tailStart < len(head) {
		tailStart = len(head)
	}
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	tail := strings.TrimSpace(s[tailStart:])
	if head == "" {
		return "..." + tail
	}
	if tail == "" {
		return head + "..."
	}
	return head + "\n...\n" + tail
}

func sensitiveText(s string) bool {
	b, err := json.Marshal(s)
	return err != nil || pr.Sensitive(b)
}

func (v *PermissionReviews) priorDesktopContext(ctx context.Context, req harness.RunRequest, currentGoal string) ([]string, string, error) {
	rows, err := v.store.db.QueryContext(ctx, `SELECT r.id, i.content
		FROM harness_runs r
		JOIN harness_inputs i ON i.run_id=r.id
		LEFT JOIN harness_executions x ON x.run_id=r.id
		WHERE r.session_id=? AND r.id<>? AND r.status='completed'
			AND r.rowid < (SELECT rowid FROM harness_runs WHERE id=?)
			AND coalesce(json_extract(CAST(x.config AS TEXT),'$.automationScope'),'')=''
			AND json_extract(CAST(x.config AS TEXT),'$.botChannel') IS NULL
			AND json_extract(CAST(x.config AS TEXT),'$.team') IS NULL
		ORDER BY r.rowid DESC
		LIMIT 3`, req.Session.ID, req.RunID, req.RunID)
	if err != nil {
		return nil, "", err
	}
	var prevRunID string
	var prior []string
	for rows.Next() {
		var runID string
		var raw []byte
		if err = rows.Scan(&runID, &raw); err != nil {
			rows.Close()
			return nil, "", err
		}
		if prevRunID == "" {
			prevRunID = runID
		}
		var input []harness.Content
		if json.Unmarshal(raw, &input) != nil {
			continue
		}
		text := truncateReviewUTF8(reviewText(input), 500)
		if text == "" || sensitiveText(text) {
			continue
		}
		prior = append(prior, text)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, "", err
	}
	if err = rows.Close(); err != nil {
		return nil, "", err
	}
	slices.Reverse(prior)
	if prevRunID == "" || !isShortConfirmation(currentGoal) {
		return prior, "", nil
	}
	textRows, err := v.store.db.QueryContext(ctx, `SELECT json_extract(CAST(event AS TEXT),'$.text')
		FROM harness_events
		WHERE run_id=? AND session_id=?
			AND json_extract(CAST(event AS TEXT),'$.kind') IN ('text_delta','text')
			AND json_type(CAST(event AS TEXT),'$.text')='text'
		ORDER BY sequence ASC`, prevRunID, req.Session.ID)
	if err != nil {
		return prior, "", err
	}
	var b strings.Builder
	for textRows.Next() {
		var chunk string
		if err = textRows.Scan(&chunk); err != nil {
			textRows.Close()
			return prior, "", err
		}
		b.WriteString(chunk)
	}
	if err = textRows.Err(); err != nil {
		textRows.Close()
		return prior, "", err
	}
	if err = textRows.Close(); err != nil {
		return prior, "", err
	}
	proposal := excerptProposal(b.String(), 1200)
	if proposal == "" || sensitiveText(proposal) {
		return prior, "", nil
	}
	return prior, proposal, nil
}

func reviewSource(x harness.Session) string {
	switch {
	case x.TeamControlled():
		return "team"
	case strings.HasPrefix(x.AutomationScope, "schedule:"):
		return "schedule"
	case strings.HasPrefix(x.AutomationScope, "task:"):
		return "background"
	case x.PermissionScope() != "":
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
// exact hashes of successful file operations. No assistant prose or tool output is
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
	if source == "desktop" && !x.TeamControlled() && x.PermissionScope() == "" && e.Goal != "" {
		if e.PriorGoals, e.PrecedingProposal, err = v.priorDesktopContext(ctx, req, e.Goal); err != nil {
			return e, nil, err
		}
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
	raw, _ := json.Marshal([]any{pr.Version, x.ID, x.CWD, x.ConfigVersion, x.ApprovalMode, x.PermissionScope(), x.Team, x.Role, x.RoleRevision, p.ID, p.RunID, p.ToolCallID, p.ToolName, p.TrustedBuiltin, p.MCPServer, p.MCPTool, p.ExternalACPParentID, executionDigest(p.Arguments)})
	return executionDigest(raw)
}

// Replay successful native edits in order. A version supplied by the model
// alone cannot establish evidence. Only a full read or a known write may
// start a chain. The current bytes are checked again at review and dispatch.
func (v *PermissionReviews) scriptVersions(ctx context.Context, req harness.RunRequest, writes map[string]string) (map[string]string, error) {
	rows, err := v.store.db.QueryContext(ctx, `SELECT json_extract(CAST(e.event AS TEXT),'$.toolName'),
		json_extract(CAST(e.event AS TEXT),'$.arguments.path'),
		coalesce(json_extract(CAST(e.event AS TEXT),'$.arguments.expected_version'),''),
		coalesce(json_extract(CAST(t.receipt AS TEXT),'$.readVersion'),''),
		coalesce(json_extract(CAST(t.receipt AS TEXT),'$.editVersion'),''),
		coalesce(json_extract(CAST(e.event AS TEXT),'$.arguments.content'),''),
		coalesce(json_extract(CAST(e.event AS TEXT),'$.arguments.append'),0)
		FROM harness_events e JOIN harness_tool_receipts t
		ON t.run_id=e.run_id AND t.tool_call_id=json_extract(CAST(e.event AS TEXT),'$.toolCallId')
		WHERE e.run_id=? AND e.session_id=? AND t.session_id=e.session_id AND t.state='completed'
		AND json_extract(CAST(e.event AS TEXT),'$.kind')='tool_start'
		AND json_extract(CAST(e.event AS TEXT),'$.toolName') IN ('read_file','edit_file','str_replace','write_file')
		AND json_type(CAST(e.event AS TEXT),'$.arguments.path')='text' ORDER BY e.sequence`, req.RunID, req.Session.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := make(map[string]string)
	for rows.Next() {
		var tool, path, expected, read, edited, content string
		var isAppend int
		if err := rows.Scan(&tool, &path, &expected, &read, &edited, &content, &isAppend); err != nil {
			return nil, err
		}
		rel, ok := pr.Relative(req.Session.CWD, path)
		if !ok {
			continue
		}
		switch tool {
		case "read_file":
			if read != "" {
				versions[rel] = read
			}
		case "write_file":
			// Appending to a file whose previous contents were unknown cannot
			// establish evidence for the whole file.
			if isAppend != 0 && (expected == "" || versions[rel] != expected) {
				delete(versions, rel)
			} else if edited != "" {
				versions[rel] = edited
			} else if isAppend == 0 && content != "" {
				versions[rel] = pr.Digest(content)
			} else if writes[rel] != "" {
				versions[rel] = writes[rel]
			} else {
				delete(versions, rel)
			}
		case "edit_file", "str_replace":
			if expected != "" && versions[rel] == expected && edited != "" {
				versions[rel] = edited
			} else {
				delete(versions, rel)
			}
		}
	}
	return versions, rows.Err()
}

// Reading a script for review needs positive authority. An unscoped session
// alone proves nothing: a paired channel can share a desktop Bot topic.
func (v *PermissionReviews) allowDirectScriptRead(ctx context.Context, req harness.RunRequest, p harness.PermissionRequest, source, role string) (bool, error) {
	x := req.Session
	if role != "" || x.IsReadOnly() || x.Mode == "plan" || x.CWD == "" || x.BotChannel != nil ||
		!p.TrustedBuiltin || p.MCPServer != "" || p.MCPTool != "" || p.ExternalACPParentID != "" ||
		(p.ToolName != "execute" && p.ToolName != "bash" && p.ToolName != "skill_run") {
		return false, nil
	}
	switch source {
	case "team":
		// Both the bound grant and the resolved role must permit file content.
		// The review result still goes back to the coordinator for authorization.
		return teamAutoTool(x, p) && x.Team.ReadFile, nil
	case "desktop":
		return desktopAutoEligible(x) && desktopAutoRun(ctx, req.RunID), nil
	case "background":
		if x.TeamControlled() || x.ApprovalMode != harness.ApprovalAuto ||
			(x.AutomationScope != "" && !strings.HasPrefix(x.AutomationScope, "task:")) ||
			req.RootBudgetID == "" || req.RootBudgetID == req.RunID {
			return false, nil
		}
		var data []byte
		err := v.store.db.QueryRowContext(ctx, `SELECT config FROM harness_executions
			WHERE run_id=? AND root_budget_id=run_id`, req.RootBudgetID).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var root harness.Session
		return json.Unmarshal(data, &root) == nil && root.DesktopAuto && desktopAutoEligible(root) &&
			root.CWD != "" && filepath.Clean(root.CWD) == filepath.Clean(x.CWD), nil
	default:
		return false, nil
	}
}

func (v *PermissionReviews) skillReadAllowed(ctx context.Context, req harness.RunRequest, role string, rules harness.PermissionRuleSet, direct bool, ref harness.SkillRef, file harness.SkillFileInfo) bool {
	args, err := json.Marshal(map[string]string{"skill": ref.Name, "path": file.Path})
	if err != nil || len(args) > 4096 {
		return false
	}
	read := harness.PermissionRequest{ToolName: "read_skill_file", TrustedBuiltin: true, Arguments: args}
	action := permissionAction(rules, req.Session, read)
	if action == harness.PermissionActionAsk || action == harness.PermissionActionDeny {
		return false
	}
	if direct {
		return true
	}
	// Other origins may only reuse actual, host-observed support file reads
	// for this exact run, role, package and file. Loading SKILL.md is insufficient.
	var seen bool
	err = v.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_skill_reads
		WHERE run_id=? AND session_id=? AND role_id=? AND source_id=? AND source_key=?
		AND name=? AND version=? AND path=? AND file_hash=? AND bytes=? AND kind='support_read')`,
		req.RunID, req.Session.ID, role, ref.SourceID, ref.SourceIdentity, ref.Name, ref.Version, file.Path, file.Hash, file.Bytes).Scan(&seen)
	return err == nil && seen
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

func (v *PermissionReviews) review(ctx context.Context, req harness.RunRequest, p harness.PermissionRequest, source, role string, rules harness.PermissionRuleSet) (string, error) {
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
	teamScripts := role == "" && teamAutoTool(x, p)
	if x.TeamControlled() && !teamScripts {
		writes = nil
	}
	direct, err := v.allowDirectScriptRead(ctx, req, p, source, role)
	if err != nil {
		return "", err
	}
	allowDisk := direct && (p.ToolName == "execute" || p.ToolName == "bash")
	if allowDisk {
		writes = nil
	} else if teamScripts && p.TrustedBuiltin && p.ExternalACPParentID == "" &&
		p.MCPServer == "" && (p.ToolName == "execute" || p.ToolName == "bash") && pr.ReferencesScript(p.Arguments) {
		if writes, err = v.scriptVersions(ctx, req, writes); err != nil {
			return "", err
		}
	}
	opts := pr.OperationOptions{AllowWorkspaceScripts: allowDisk, AllowRead: func(rel string) bool {
		args, err := json.Marshal(map[string]string{"path": filepath.Clean(rel)})
		if err != nil {
			return false
		}
		read := harness.PermissionRequest{ToolName: "read_file", TrustedBuiltin: true, Arguments: args}
		action := permissionAction(rules, x, read)
		return action != harness.PermissionActionAsk && action != harness.PermissionActionDeny
	}}
	if p.ToolName == "skill_run" {
		opts.SkillScripts = func() (map[string]string, string) {
			return pr.SkillScripts(ctx, p, func(ref harness.SkillRef, f harness.SkillFileInfo) bool {
				return v.skillReadAllowed(ctx, req, role, rules, direct, ref, f)
			})
		}
	}
	op, localDetail := pr.OperationWithReason(x, p, writes, opts)
	// Only workspace files need a second CWD lookup. Skill scripts are bound
	// by pinned_version in p.Arguments and verified by the runner at dispatch.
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
	case localDetail != "":
		item.verdict = pr.Verdict{Decision: pr.Ask, Reason: "local_missing_evidence", Detail: localDetail}
	default:
		key, _ := json.Marshal([]any{req.RunID, source, role, model.Model, e})
		if err = v.batch(ctx, executionDigest(key), model, e, item); err != nil {
			return "", err
		}
	}
	item.summary.At, item.summary.Decision, item.summary.Reason, item.summary.Detail = timestamp(), item.verdict.Decision, item.verdict.Reason, item.verdict.Detail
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
		return auditReviewTx(ctx, tx, p, x, item.summary, data, len(scripts)+len(op.SkillScripts), op.Program != nil)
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
		// This operation already has an approved, pinned program reference.
		op, ok := pr.OperationForWithOptions(harness.Session{CWD: cwd}, p, paths, pr.OperationOptions{AllowWorkspaceScripts: true})
		pin, _ := json.Marshal(op.Program)
		if !ok || op.Program == nil || executionDigest(pin) != programPin || len(op.Scripts) != len(paths) {
			return harness.ErrExecutionConflict
		}
	}
	for rel, digest := range paths {
		if _, ok := pr.ReadScript(cwd, rel, digest); !ok {
			return harness.ErrExecutionConflict
		}
	}
	return nil
}
