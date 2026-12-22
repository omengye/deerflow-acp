package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

type Evidence struct {
	ResultID   string            `json:"resultJobId,omitempty"`
	TextDigest string            `json:"textDigest,omitempty"`
	Workspace  string            `json:"localRoot,omitempty"`
	Files      map[string]string `json:"files,omitempty"`
	Sources    []string          `json:"sources,omitempty"`
	Receipts   []string          `json:"receipts,omitempty"`
	Network    bool              `json:"network,omitempty"`
	Written    bool              `json:"written,omitempty"`
	Incomplete bool              `json:"incomplete,omitempty"`
	Verdict    *team.Verdict     `json:"verdict,omitempty"`
}

func fileVersion(root, path string) string {
	if root == "" || !team.ValidArtifactPath(path) {
		return ""
	}
	if _, err := team.ArtifactKey(root, path); err != nil {
		return ""
	}
	f, err := os.OpenInRoot(root, filepath.FromSlash(path))
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 32<<20 {
		return ""
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(f, 32<<20+1)); err != nil || n != info.Size() {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
func (e Evidence) current() bool {
	if e.Incomplete || e.ResultID == "" {
		return false
	}
	for path, v := range e.Files {
		if v == "" || v != fileVersion(e.Workspace, path) {
			return false
		}
	}
	return true
}
func (e Evidence) refs() []string {
	if e.ResultID == "" {
		return nil
	}
	refs := []string{e.ResultID}
	for path, v := range e.Files {
		if v != "" {
			refs = append(refs, path+"@"+v)
		}
	}
	refs = append(refs, e.Sources...)
	slices.Sort(refs)
	return refs
}

var sourcePattern = regexp.MustCompile("https?://[^\\s<>\\\"()]+")

func (s *Store) collectEvidence(ctx context.Context, id, answer string) (Evidence, error) {
	e := Evidence{}
	if text := strings.TrimSpace(answer); text != "" && text != "Member completed without a text answer." {
		e.ResultID = id
	}
	for _, source := range sourcePattern.FindAllString(answer, 16) {
		if len(source) <= 512 && !slices.Contains(e.Sources, source) {
			e.Sources = append(e.Sources, source)
		}
	}
	var raw string
	err := s.db.QueryRowContext(ctx, "SELECT workspace FROM workspace_leases WHERE job_id=?", id).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return e, err
	}
	if raw != "" {
		var w team.WorkspaceIdentity
		if err = json.Unmarshal([]byte(raw), &w); err != nil {
			return e, err
		}
		e.Workspace = w.LocalRoot
	}
	rows, err := s.db.QueryContext(ctx, `SELECT a.call_id,a.operation,a.target FROM team_approvals a JOIN job_tool_calls t ON t.job_id=a.job_id AND t.call_id=a.call_id
 WHERE a.job_id=? AND a.state LIKE 'sending:%' AND a.state<>'sending:reject' AND t.receipt_state='completed' AND t.status='completed' ORDER BY t.seq`, id)
	if err != nil {
		return e, err
	}
	defer rows.Close()
	for rows.Next() {
		var call, op, path string
		if err = rows.Scan(&call, &op, &path); err != nil {
			return e, err
		}
		switch op {
		case "write_file", "edit_file", "str_replace":
			if e.Files == nil {
				e.Files = map[string]string{}
			}
			e.Written = true
			e.Files[path] = ""
		case "web_search", "web_fetch":
			e.Network = true
		default:
			continue
		}
		e.Receipts = append(e.Receipts, call)
	}
	if err = rows.Err(); err != nil {
		return e, err
	}
	for path := range e.Files {
		e.Files[path] = fileVersion(e.Workspace, path)
		if e.Files[path] == "" {
			e.Incomplete = true
		}
	}
	return e, nil
}
func (r *planRun) purpose(id string) string {
	m, _ := r.member(id)
	return StepPurpose(r.CompletionPolicy, m)
}

func StepPurpose(policy string, m team.Member) string {
	switch policy {
	case "implementation_review":
		switch m.Slot {
		case "developer":
			return "deliverable"
		case "reviewer":
			return "review"
		}
	case "research_check":
		switch m.Slot {
		case "researcher":
			return "research"
		case "writer":
			return "draft"
		case "fact_checker", "fact-checker", "factchecker":
			return "fact_check"
		}
	case "two_sides":
		switch m.Slot {
		case "proponent":
			return "pro"
		case "critic":
			return "con"
		}
	}
	return "work"
}
func (r *planRun) validatePolicy() error {
	required := map[string][]string{"free": {}, "implementation_review": {"deliverable", "review"}, "research_check": {"research", "draft", "fact_check"}, "two_sides": {"pro", "con"}}
	need, ok := required[r.CompletionPolicy]
	if !ok {
		return team.Invalid("unknown completionPolicy")
	}
	grants, err := r.Input.Validate(r.Members, true)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, m := range r.Members {
		p := r.purpose(m.ID)
		g := grants[m.ID]
		if p != "work" && seen[p] {
			return team.Invalid("duplicate required slot")
		}
		seen[p] = true
		if r.CompletionPolicy == "free" {
			continue
		}
		if (p == "review" || p == "fact_check") && m.Seat != "reviewer" {
			return team.Invalid("review requires an independent reviewer")
		}
		if p == "research" && (len(g.WebTools) == 0 || m.Permission == "deny") {
			return team.Invalid("research requires web access")
		}
	}
	for _, p := range need {
		if !seen[p] {
			return team.Invalid("missing participant for %s", p)
		}
	}
	return nil
}

// Only the coordinator may declare a text delivery, before the developer
// starts. Unspecified assignments still require file evidence. A rework
// cannot turn an explicit file task or an observed edit into a text task.
func (r *planRun) checkDelivery(m participant, delivery string) error {
	if r.purpose(m.ID) != "deliverable" {
		if delivery != "" {
			return team.Invalid("仅开发交付步骤可指定 delivery")
		}
		return nil
	}
	switch delivery {
	case "text":
		for _, s := range r.Steps {
			if s.Purpose == "deliverable" && (s.Delivery == "files" || s.Evidence.Written) {
				return team.Invalid("文件交付不能改为文字交付")
			}
		}
	case "files", "":
		if m.Permission == "deny" || !slices.ContainsFunc(r.Input.Grants, func(g team.Grant) bool {
			return g.MemberID == m.ID && g.EditsFiles()
		}) {
			return team.Invalid("开发人员没有文件修改权限，纯查询请指定 delivery=text")
		}
	default:
		return team.Invalid("开发交付须指定 delivery=text 或 files")
	}
	return nil
}

func (r *planRun) latest(p string) *planStep {
	for i := len(r.Steps) - 1; i >= 0; i-- {
		s := &r.Steps[i]
		if !s.Coordinating && s.Purpose == p {
			return s
		}
	}
	return nil
}
func (r *planRun) latestArtifact() *planStep {
	var s *planStep
	switch r.CompletionPolicy {
	case "implementation_review":
		s = r.latest("deliverable")
	case "research_check":
		s = r.latest("draft")
	}
	if s == nil || s.Artifact == "" || s.Status != team.StatusCompleted {
		return nil
	}
	return s
}
func (r *planRun) checkWave(ms []participant) error {
	selected := map[string]bool{}
	for _, m := range ms {
		selected[r.purpose(m.ID)] = true
	}
	if selected["draft"] {
		src := r.latest("research")
		if selected["research"] || src == nil || !src.Evidence.Network || len(src.Evidence.Sources) == 0 {
			return team.Invalid("请先完成带可核验来源的检索")
		}
	}
	if selected["review"] || selected["fact_check"] {
		a := r.latestArtifact()
		if d := r.latest("deliverable"); a == nil && d != nil && !d.Evidence.Written && d.Delivery != "text" {
			if d.Delivery == "files" {
				return team.Invalid("缺少文件写入收据，请先让开发人员用文件工具完成修改")
			}
			return team.Invalid("缺少交付版本，请重新派给开发人员。纯查询指定 delivery=text，文件修改指定 delivery=files")
		}
		if selected["deliverable"] || selected["draft"] || selected["research"] || a == nil || !a.Evidence.current() {
			return team.Invalid("先交付可核验的最新版本，再独立复核")
		}
		if src := r.latest("research"); src != nil && src.Wave >= a.Wave {
			return team.Invalid("研究来源已更新，请重新成稿")
		}
		for _, kind := range []string{"review", "fact_check"} {
			if x := r.latest(kind); x != nil && x.Artifact == a.Artifact && x.Evidence.Verdict != nil && x.Evidence.Verdict.Verdict == "changes_requested" {
				return team.Invalid("请先返工并生成新版本")
			}
		}
	}
	return nil
}
func (r *planRun) missingEvidence() {
	r.Missing = nil
	add := func(s string) { r.Missing = append(r.Missing, s) }
	valid := func(s *planStep) bool { return s != nil && s.Status == team.StatusCompleted && s.Evidence.current() }
	switch r.CompletionPolicy {
	case "free":
		for i := range r.Steps {
			step := &r.Steps[i]
			e := step.Evidence
			// A free turn may report a completed remote tool call. It never
			// certifies the contents or revision of a remote file. Review
			// policies still require a live version check in current().
			remoteReceipt := e.Workspace == "" && e.Written && len(e.Receipts) > 0 && e.ResultID != "" && step.Status == team.StatusCompleted
			if !step.Coordinating && (valid(step) || remoteReceipt) {
				return
			}
		}
		add("缺少有效成员回复")
	case "two_sides":
		if !valid(r.latest("pro")) {
			add("缺少支持意见")
		}
		if !valid(r.latest("con")) {
			add("缺少质疑意见")
		}
	case "implementation_review", "research_check":
		kind := "review"
		a := r.latestArtifact()
		if r.CompletionPolicy == "research_check" {
			kind = "fact_check"
			s := r.latest("research")
			if !valid(s) || !s.Evidence.Network || len(s.Evidence.Sources) == 0 {
				add("缺少带来源的检索收据")
			} else if draft := r.latest("draft"); draft != nil && draft.Status == team.StatusCompleted && !slices.ContainsFunc(draft.Evidence.Sources, func(ref string) bool { return slices.Contains(s.Evidence.Sources, ref) }) {
				add("成稿缺少可核验的检索来源")
			} else if a != nil && s.Wave >= a.Wave {
				add("资料已修订，需要重新成稿")
			}
		}
		if !valid(a) {
			add("缺少最新可核验交付版本")
			return
		}
		v := r.latest(kind)
		if !valid(v) || v.MemberID == a.MemberID || v.Artifact != a.Artifact || v.Wave <= a.Wave || v.Evidence.Verdict == nil {
			add("缺少最新版本的独立复核")
			return
		}
		if v.Evidence.Verdict.Verdict != "pass" {
			add(v.Evidence.Verdict.Verdict + " " + v.Evidence.Verdict.Summary)
		}
		if kind == "fact_check" && !slices.ContainsFunc(v.Evidence.Verdict.Evidence, func(ref string) bool { return slices.Contains(a.Evidence.Sources, ref) }) {
			add("核查缺少来源依据")
		}
	}
}

func (r *planRun) publish(ctx context.Context, tx *sql.Tx, step *planStep, t team.Task) error {
	if t.Unfinished != 0 || t.Answer == nil {
		return nil
	}
	var raw string
	err := tx.QueryRowContext(ctx, "SELECT data FROM job_evidence WHERE job_id=?", t.Answer.ID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var e Evidence
	if err = json.Unmarshal([]byte(raw), &e); err != nil {
		return err
	}
	step.Evidence = e
	if e.ResultID == "" || e.ResultID != t.Answer.ID {
		return nil
	}
	switch step.Purpose {
	case "deliverable", "draft":
		if step.Purpose == "deliverable" && !e.Written {
			if step.Delivery != "text" || !e.current() || len(e.Files) != 0 {
				return nil
			}
			// Hash the complete stored answer, not the bounded excerpt shared
			// in a job listing or the coordinator's description.
			body, err := outputTx(ctx, tx, e.ResultID)
			if err != nil {
				return err
			}
			if strings.TrimSpace(body) == "" || len(body) > team.MaxOutputBytes {
				return nil
			}
			step.Evidence.TextDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		} else if step.Purpose == "deliverable" && (len(e.Files) == 0 || len(e.Receipts) == 0) {
			return nil
		}
		if step.Purpose == "draft" {
			src := r.latest("research")
			if src == nil || src.Wave >= step.Wave || len(e.Sources) == 0 {
				return nil
			}
			if !slices.ContainsFunc(e.Sources, func(ref string) bool { return slices.Contains(src.Evidence.Sources, ref) }) {
				return nil
			}
			for _, g := range r.Input.Grants {
				if g.MemberID == step.MemberID && g.EditsFiles() && !e.Written {
					return nil
				}
			}
		}
		if !e.current() {
			return nil
		}
		step.Artifact = team.Identity(r.ID, e.ResultID, strconv.Itoa(step.Attempt), encode(e.Files), encode(e.Sources), step.Evidence.TextDigest)
		_, err = tx.ExecContext(ctx, "UPDATE review_verdicts SET effective=0 WHERE run_id=? AND revision<>?", r.ID, step.Artifact)
		return err
	case "review", "fact_check":
		if err = tx.QueryRowContext(ctx, "SELECT verdict FROM review_verdicts WHERE job_id=? AND effective=1 AND revision=?", step.Root, step.Artifact).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal([]byte(raw), &step.Evidence.Verdict)
	}
	return nil
}

// Verdict identity comes from the executing scope. The tool cannot choose a
// reviewer, task, attempt, or team.
func (s *Store) SubmitVerdict(ctx context.Context, scope string, v team.Verdict) (string, error) {
	var receipt string
	var invalid error
	err := s.tx(ctx, func(tx *sql.Tx) error {
		j, err := jobTx(ctx, tx, scope)
		if err != nil {
			return err
		}
		if j.ID != j.ScopeID || j.Status != team.StatusRunning && j.Status != team.StatusSubmitting {
			return team.Invalid("review step is not running")
		}
		r, err := runForRoot(ctx, tx, j.Root)
		if err != nil {
			return team.Invalid("not a review")
		}
		sc, err := scopeTx(ctx, tx, scope)
		if err != nil {
			return err
		}
		if sc.Member.Seat != "reviewer" || sc.Binding.Effective.Purpose != sc.Purpose || sc.Binding.Effective.Artifact != sc.Artifact || !sc.Binding.Valid {
			return team.Invalid("unbound review")
		}
		var prev string
		err = tx.QueryRowContext(ctx, "SELECT verdict,receipt FROM review_verdicts WHERE job_id=?", j.ID).Scan(&prev, &receipt)
		if err == nil {
			if prev != encode(v) {
				return team.Invalid("verdict conflict")
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var rejected int
		if err = tx.QueryRowContext(ctx, "SELECT invalid_verdicts FROM request_scopes WHERE scope_id=?", scope).Scan(&rejected); err != nil {
			return err
		}
		if rejected >= 2 {
			return team.Invalid("verdict correction already used")
		}
		if err = accessibleVerdict(ctx, tx, r, j, v); err != nil {
			invalid = err
			_, err = tx.ExecContext(ctx, "UPDATE request_scopes SET invalid_verdicts=invalid_verdicts+1 WHERE scope_id=?", scope)
			return err
		}
		receipt = team.Identity(r.ID, scope, encode(v))
		_, err = tx.ExecContext(ctx, "INSERT INTO review_verdicts(job_id,run_id,revision,verdict,receipt) VALUES(?,?,?,?,?)", j.ID, r.ID, v.Revision, encode(v), receipt)
		return err
	})
	if err != nil {
		return "", err
	}
	return receipt, invalid
}
func checkVerdict(r planRun, j team.Job, v team.Verdict) error {
	a := r.latestArtifact()
	if a == nil || a.MemberID == j.MemberID || !a.Evidence.current() {
		return team.Invalid("review target unavailable")
	}
	for _, step := range r.Steps {
		if step.Root == j.ID && step.MemberID == j.MemberID && step.Artifact == a.Artifact && step.Wave > a.Wave {
			if step.Purpose == "fact_check" && !slices.ContainsFunc(v.Evidence, func(ref string) bool { return slices.Contains(a.Evidence.Sources, ref) }) {
				return team.Invalid("source reference required")
			}
			return v.Validate(step.Purpose, a.Artifact, a.Evidence.refs())
		}
	}
	return team.Invalid("not assigned to review this revision")
}

// A path is useful evidence only to a reviewer allowed to read that same
// workspace. A public answer can instead carry the exact delivered bytes.
// Check its hashes without copying private workspace data into the prompt.
func sharedFiles(e Evidence, body string, v team.Verdict) bool {
	if !slices.Contains(v.Evidence, e.ResultID) {
		return false
	}
	for path, version := range e.Files {
		if version == "" || !slices.Contains(v.Evidence, path+"@"+version) {
			return false
		}
		if fmt.Sprintf("%x", sha256.Sum256([]byte(body))) == version {
			continue
		}
		start := "```file:" + path + "\n"
		_, tail, ok := strings.Cut(body, start)
		if !ok {
			return false
		}
		content, _, ok := strings.Cut(tail, "\n```")
		if !ok || fmt.Sprintf("%x", sha256.Sum256([]byte(content))) != version {
			return false
		}
	}
	return true
}

func accessibleVerdict(ctx context.Context, tx *sql.Tx, r planRun, j team.Job, v team.Verdict) error {
	if err := checkVerdict(r, j, v); err != nil {
		return err
	}
	a := r.latestArtifact()
	if digest := a.Evidence.TextDigest; digest != "" {
		body, err := outputTx(ctx, tx, a.Evidence.ResultID)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256([]byte(body))) != digest {
			return team.Invalid("文字交付已变更或不可用，请重新交付")
		}
	}
	if len(a.Evidence.Files) == 0 {
		return nil
	}
	writer, err := scopeTx(ctx, tx, a.Root)
	if err != nil {
		return err
	}
	reader, err := scopeTx(ctx, tx, j.ScopeID)
	if err != nil {
		return err
	}
	src, dst := writer.Binding.Effective, reader.Binding.Effective
	if reader.Grant.Reads() && src.NodeID != "" && src.NodeID == dst.NodeID && src.WorkspaceKey != "" && src.WorkspaceKey == dst.WorkspaceKey {
		return nil
	}
	body, err := outputTx(ctx, tx, a.Evidence.ResultID)
	if err != nil {
		return err
	}
	if !sharedFiles(a.Evidence, body, v) {
		return team.Invalid("reviewer cannot verify a path outside its readable workspace")
	}
	return nil
}

func sealVerdict(ctx context.Context, tx *sql.Tx, j team.Job) error {
	var raw string
	err := tx.QueryRowContext(ctx, "SELECT verdict FROM review_verdicts WHERE job_id=?", j.ID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	r, err := runForRoot(ctx, tx, j.Root)
	if err != nil {
		return err
	}
	var v team.Verdict
	if err = json.Unmarshal([]byte(raw), &v); err != nil {
		return err
	}
	if j.Status == team.StatusCancelling || accessibleVerdict(ctx, tx, r, j, v) != nil {
		return nil
	}
	_, err = tx.ExecContext(ctx, "UPDATE review_verdicts SET effective=1 WHERE job_id=? AND run_id=?", j.ID, r.ID)
	return err
}
