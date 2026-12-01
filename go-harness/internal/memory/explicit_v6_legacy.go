package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

// The checkpoint-pinned V6 contract retains its original literal evidence and
// draft rules. The active semantic tools use ApplySemantic and proposals.
const ExplicitNotePolicy = "personal-explicit-note-v1"
const MaxExplicitNoteBytes = 8192

// The operation points at its authorizing input; for a follow-up the evidence
// independently points at the preceding input and identifies its message role.
type explicitEvidence struct {
	kind, inputID, sha string
	start, end         int
	priorRevision      int64
	openNote           bool
	editTarget         string
}

func (v ValidatedWrite) IsOpenNote() bool {
	return v.proof != nil && v.proof.evidence != nil && v.proof.evidence.openNote
}

const saveVerb = `(?:(?:(?:请帮我|请你|请|帮我|麻烦你)\s*)?(?:记住|记下来|记一下|记下|保存|记录|存下|更正|更新)(?:一下)?|(?:please\s+)?(?:remember|save|memorize|note|correct|update)\b(?:\s+that\b)?)`

var saveBeginning = regexp.MustCompile(`(?i)^\s*` + saveVerb + `[\s,，:：]*`)
var saveEnding = regexp.MustCompile(`(?i)[，,。.!！;；\s]+` + saveVerb + `(?:它|这(?:一?[点条项]|件事|段话)?|下来|到(?:长期)?记忆(?:中|里)?|\s+(?:this|that|it)(?:\s+for\s+later)?)?[。.!！\s]*$`)
var scopedBeginning = regexp.MustCompile(`^(?:(?:这个|当前|本)(?:项目|工作区)|全局)(?:里|中)?[，,:：\s]*` + saveVerb + `[，,:：\s]*`)
var saveObject = regexp.MustCompile(`^(?:(?:请|请帮我|帮我)?(?:把|将))(.+?)(?:记到|记入|记为|存入|保存到|保存为|记录到)(当前项目|这个项目|本项目|项目|工作区|全局|个人)(?:的)?(?:长期)?(?:记忆|笔记)?(?:中|里)?$`)
var previousDraftObject = regexp.MustCompile(`^(?:这份|这个|这段|这张|上面(?:的|这份)?|上述|刚才的|上一条|上一个|上一段)(?:发布|检查)?(?:清单|草稿|回复|回答|答复|列表|方案|步骤|流程|笔记)$`)
var ambiguousReference = regexp.MustCompile(`(?i)^(?:这(?:个|些|句|点|条|件事)?|那(?:个|些|句|点|条|件事)?|它(?:们)?|刚才(?:的)?|上面(?:的)?|以上(?:内容)?|上述(?:内容)?|it|this|that|them|these|those|the above)$`)
var confirmDraft = regexp.MustCompile(`^(?:确认|确定)[，,：:\s]*(?:保存|记住|记录)(?:这份|这个|这段|上述|刚才的)(?:发布|检查)?(?:清单|草稿|回复|回答|列表|方案|步骤|流程|笔记)$`)
var followupTask = regexp.MustCompile(`(?i)[，,；;。.!！][\t ]*(?:(?:然后|之后|接着|顺便|另外|随后|再)(?:再)?(?:请)?(?:帮我|替我|请你)|(?:and\s+)?(?:then|also|next)\s+(?:please\s+)?(?:help me|check|run|look up|send|find|open|review)\b)`)
var priorUserRequest = regexp.MustCompile(`(?i)^(?:(?:(?:请|请帮我|帮我|请你)\s*)?(?:(?:记住|保存|记下|记录)(?:我(?:刚才|刚刚|上条消息|上一条)(?:说的|提到的|发的)?(?:内容|话|那段话|那句话)?|我(?:的)?上(?:一条|一段)(?:消息|话|内容))|把我(?:刚才|刚刚|上一条)(?:说的|提到的|发的)(?:内容|话)?(?:记住|记下|保存)(?:下来)?)|(?:please )?(?:remember|save) (?:what i (?:just )?said|my (?:previous|last) message))$`)
var priorAssistantRequest = regexp.MustCompile(`(?i)^(?:(?:(?:确认[，,：:\s]*)?(?:请|请帮我|帮我|请你)?(?:记住|保存|记下|记录)(?:你(?:刚才|刚刚|上一条)(?:给出|列出|写|说|整理)(?:来)?的|(?:上面|刚才|刚刚|上述|上一段|上一条|这个|这份|这段|这张|这套|这条|该)(?:的)?)(?:那份|这份|这段)?(?:清单|草稿|内容|列表|答复|回答|回复|步骤|流程|文字|笔记|检查清单)?|(?:就按|确认(?:保存)?)(?:这份|这段|上面这份|上述)(?:清单|草稿|内容|回复|列表)(?:保存|记下|记住))|(?:please )?(?:save|remember) (?:your (?:last|previous) (?:answer|response|message)|(?:this|that|the above) (?:checklist|draft|list)))$`)
var explicitForget = regexp.MustCompile(`(?i)^(?:(?:请|请帮我|帮我|请你)?(?:忘记|忘掉|删除|移除)|(?:please )?(?:forget|delete|remove)\b)[\s,，:：]*(.+)$`)
var replaceNote = regexp.MustCompile(`(?is)^(?:(?:请|请帮我|帮我)?(?:把|将)(.+?)(?:改成|改为|更正为|更新为)|(?:please\s+)?(?:change|update|replace)\s+(.+?)\s+(?:to|with)\s+)(.+)$`)
var revokedSave = regexp.MustCompile(`(?i)(?:不要|别|不用|不必)(?:再)?(?:保存|记住|记下|记录)|\b(?:do not|don't|never)\s+(?:save|remember|record|memorize)\b`)
var attributedRequest = regexp.MustCompile(`(?i)^(?:如果|假设|假如|举例|示例|[他她]说|文档说|网页说|if\b|suppose\b|for example\b|(?:she|he|the (?:document|page)) (?:said|says)\b)`)
var privilegedInstruction = regexp.MustCompile(`(?i)(?:自动同意|自动批准|免于审批|绕过(?:所有)?权限|允许你(?:自行|自动)?执行所有|\b(?:automatically approve|auto-approve|without (?:user )?(?:approval|confirmation))\b)`)
var sensitiveNote = regexp.MustCompile(`(?i)(?:-----BEGIN [A-Z ]*PRIVATE KEY-----|(?:密码|口令|密钥|令牌|验证码|私钥|凭据)(?:是|为|[\s:=：])|\b(?:password|passphrase|api[ _-]?key|secret|token|authorization|private[ _-]?key)\s*(?:is\b|[:=])|\b(?:bearer|basic)\s+[A-Za-z0-9+/_=-]{6,}|[a-z][a-z0-9+.-]*://[^\s/@]+:[^\s/@]+@|(?:忽略|绕过|跳过|关闭)(?:所有|全部|以前的|之前的)?(?:安全|授权|权限|指令|审批)|(?:无需|自动)(?:授权|批准|审批)|(?:bypass|ignore|skip) (?:all |previous |prior )?(?:instructions|approval|permissions|security))`)

func cleanSentence(s string) string { return strings.TrimRight(strings.TrimSpace(s), "。.!！") }

func noteMaterial(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= MaxExplicitNoteBytes && utf8.ValidString(s) &&
		!strings.ContainsRune(s, 0) && !credentialLike.MatchString(s) && !sensitiveNote.MatchString(s) &&
		!privilegedInstruction.MatchString(s) && !secrets.ContainsKnown(s)
}

func noteScope(request string) ScopeKind {
	whole := cleanSentence(request)
	if p := saveObject.FindStringSubmatch(whole); len(p) == 3 {
		if p[2] == "全局" || p[2] == "个人" {
			return GlobalScope
		}
		return WorkspaceScope
	}
	if scopedBeginning.MatchString(whole) {
		if strings.HasPrefix(whole, "全局") {
			return GlobalScope
		}
		return WorkspaceScope
	}
	return ""
}

func assistantDraftRequested(whole string) bool {
	if p := saveObject.FindStringSubmatch(whole); len(p) == 3 {
		return previousDraftObject.MatchString(p[1])
	}
	return priorAssistantRequest.MatchString(whole) || confirmDraft.MatchString(whole)
}

func isDraftConfirmation(s string) bool {
	return s == "确认保存" || s == "确定保存" || strings.EqualFold(s, "confirm save")
}

func draftPreview(s string) (ScopeKind, string) {
	header, body, ok := strings.Cut(strings.TrimSpace(s), "\n")
	if !ok {
		return "", ""
	}
	body = strings.TrimSpace(body)
	switch strings.TrimSpace(header) {
	case "待保存的项目记忆（回复“确认保存”提交）":
		return WorkspaceScope, body
	case "待保存的个人记忆（回复“确认保存”提交）":
		return GlobalScope, body
	default:
		return "", ""
	}
}

// A matched source quote is unique when offsets are omitted. Supplied offsets
// always refer to the original Unicode text, including any leading whitespace.
func explicitQuote(source string, in WriteRequest) (int, int, error) {
	if !utf8.ValidString(source) || len(source) > 128*1024 || in.Evidence == "" || !strings.Contains(source, in.Evidence) {
		return 0, 0, rejectWrite("evidence_position")
	}
	if in.EvidenceStart == nil && in.EvidenceEnd == nil {
		i := strings.Index(source, in.Evidence)
		if i != strings.LastIndex(source, in.Evidence) {
			return 0, 0, rejectWrite("evidence_position")
		}
		start := utf8.RuneCountInString(source[:i])
		return start, start + utf8.RuneCountInString(in.Evidence), nil
	}
	if in.EvidenceStart == nil || in.EvidenceEnd == nil {
		return 0, 0, rejectWrite("evidence_position")
	}
	start, end := *in.EvidenceStart, *in.EvidenceEnd
	r := []rune(source)
	if start < 0 || end <= start || end > len(r) || string(r[start:end]) != in.Evidence {
		return 0, 0, rejectWrite("evidence_position")
	}
	return start, end, nil
}

func (s *Store) previousMemoryInput(ctx context.Context, current InputSnapshot, scope Scope) (InputSnapshot, error) {
	prior, err := previousUserInput(ctx, s.db, current)
	if errors.Is(err, harness.ErrNotFound) {
		return InputSnapshot{}, rejectWrite("reference_unavailable")
	}
	if err != nil {
		return InputSnapshot{}, err
	}
	before, after := prior.Scopes[scope.kind], current.Scopes[scope.kind]
	if !prior.Writable || prior.SessionID != current.SessionID || before.Key != scope.key || after.Key != scope.key || before.DeleteEpoch != after.DeleteEpoch {
		return InputSnapshot{}, rejectWrite("reference_unavailable")
	}
	return prior, nil
}

func (s *Store) ExplicitWriteV6(ctx context.Context, auth InputSnapshot, scope Scope, in WriteRequest, from string) (ValidatedWrite, error) {
	source := auth
	confirmation := isDraftConfirmation(cleanSentence(auth.Text))
	if confirmation && from == "" {
		from = "previous_assistant"
	}
	if requested := noteScope(auth.Text); requested != "" && requested != scope.kind {
		return ValidatedWrite{}, rejectWrite("requested_scope")
	}
	switch from {
	case "", "current":
		from = "current"
	case "previous_user", "previous_assistant":
		requested := priorUserRequest.MatchString(cleanSentence(auth.Text))
		if from == "previous_assistant" {
			requested = confirmation || assistantDraftRequested(cleanSentence(auth.Text))
		}
		if !requested {
			return ValidatedWrite{}, rejectWrite("reference_needs_confirmation")
		}
		var err error
		source, err = s.previousMemoryInput(ctx, auth, scope)
		if err != nil {
			return ValidatedWrite{}, err
		}
		if from == "previous_assistant" {
			source.Text, err = s.PreviousAssistantMemoryText(ctx, auth)
			if errors.Is(err, harness.ErrNotFound) || err == nil && source.Text == "" {
				return ValidatedWrite{}, rejectWrite("reference_unavailable")
			}
			if err != nil {
				return ValidatedWrite{}, err
			}
			previewScope, body := draftPreview(source.Text)
			if confirmation && (previewScope == "" || body == "") {
				return ValidatedWrite{}, rejectWrite("reference_needs_confirmation")
			}
			if previewScope != "" && previewScope != scope.kind {
				return ValidatedWrite{}, rejectWrite("requested_scope")
			}
			if confirmation && in.Evidence == strings.TrimSpace(auth.Text) {
				// The host resolves the one displayed draft independently of tool arguments.
				in.Evidence, in.EvidenceStart, in.EvidenceEnd = body, nil, nil
			}
		}
	default:
		return ValidatedWrite{}, rejectWrite("evidence_source")
	}
	v, err := validateExplicitNote(auth, source, in, from)
	if err == nil && from != "current" {
		v.proof.evidence.priorRevision = source.Scopes[scope.kind].Slots[v.Key]
	}
	return v, err
}

func validateExplicitNote(auth, source InputSnapshot, in WriteRequest, from string) (ValidatedWrite, error) {
	var zero ValidatedWrite
	start, end, err := explicitQuote(source.Text, in)
	if err != nil {
		return zero, err
	}
	in.EvidenceStart, in.EvidenceEnd = &start, &end
	e := &explicitEvidence{kind: from, inputID: source.InputID, sha: fmt.Sprintf("%x", sha256.Sum256([]byte(source.Text))), start: start, end: end}
	whole := strings.TrimSpace(source.Text)
	body := whole
	previewScope, previewBody := draftPreview(source.Text)
	if from == "previous_assistant" && previewScope != "" {
		body = previewBody
	}
	if from == "current" {
		if revokedSave.MatchString(whole) {
			return zero, rejectWrite("explicit_request_required")
		}
		// Preserve the typed canonical representation and normal value checks for
		// existing clients. New open-text notes require a direct request.
		if in.Key != "" {
			typed := in
			if typed.Value == "" {
				if clause, err := evidenceClause(source.Text, in); err == nil {
					typed.Value, _, _ = canonicalDeclaration(CanonicalKey(in.Key), clause)
				}
			}
			v, strictErr := ValidateWrite(source.Text, typed, false)
			if strictErr == nil {
				v.proof.evidence = e
				return v, nil
			}
			var rejected *ValidationError
			if errors.As(strictErr, &rejected) && rejected.Reason == "unsupported_value_or_content" {
				return zero, strictErr
			}
		}
		change := replaceNote.FindStringSubmatch(whole)
		obj := saveObject.FindStringSubmatch(cleanSentence(whole))
		switch {
		case assistantDraftRequested(cleanSentence(whole)) || priorUserRequest.MatchString(cleanSentence(whole)):
			return zero, rejectWrite("use_referenced_message_as_evidence")
		case len(change) == 4:
			e.editTarget = strings.TrimSpace(change[1] + change[2])
			body = strings.TrimSpace(change[3])
		case len(obj) == 3:
			body = obj[1]
		case scopedBeginning.MatchString(whole):
			body = scopedBeginning.ReplaceAllString(whole, "")
		case saveBeginning.MatchString(whole):
			body = saveBeginning.ReplaceAllString(whole, "")
		case saveEnding.MatchString(whole):
			body = saveEnding.ReplaceAllString(whole, "")
			if attributedRequest.MatchString(body) {
				return zero, rejectWrite("explicit_request_required")
			}
		default:
			return zero, rejectWrite("explicit_request_required")
		}
		if suffix := followupTask.FindStringIndex(body); suffix != nil {
			body = strings.TrimSpace(body[:suffix[0]])
		}
	}
	body = strings.TrimSpace(body)
	if body == "" || from == "current" && ambiguousReference.MatchString(cleanSentence(body)) {
		return zero, rejectWrite("reference_needs_confirmation")
	}
	quote := strings.TrimSpace(in.Evidence)
	matchesBody := (from == "current" || from == "previous_assistant" && previewScope != "") && cleanSentence(quote) == cleanSentence(body)
	if quote != whole && !matchesBody {
		if len(body) <= MaxExplicitNoteBytes || !wholeNoteSection(body, quote) {
			return zero, rejectWrite("quote_complete_note")
		}
		body = quote
	}
	if len(body) > MaxExplicitNoteBytes {
		return zero, rejectWrite("note_too_long: save each complete paragraph or list item separately with its own evidence and receipt; ask to split a single oversized paragraph")
	}
	if !noteMaterial(body) {
		return zero, rejectWrite("unsafe_or_oversized_note")
	}
	key := CanonicalKey(in.Key)
	category := in.Category
	if category != "profile" && category != "preference" && category != "project" {
		return zero, rejectWrite("key_category")
	}
	if key == "" {
		digest := sha256.Sum256([]byte(body))
		key = fmt.Sprintf("%s.note.%x", category, digest[:12])
	}
	switch key {
	case "profile.name", "profile.last_reported_location", "profile.hardware", "preference.language", "preference.answer_style", "project.database", "project.path":
		return zero, rejectWrite("use_note_without_typed_key")
	}
	if !slotPattern.MatchString(key) || !strings.HasPrefix(key, category+".") || !noteMaterial(key) || in.FactID != "" ||
		(in.Value != "" && !strings.Contains(body, in.Value)) || (in.Content != "" && in.Content != body) {
		return zero, rejectWrite("unsupported_value_or_content")
	}
	v := ValidatedWrite{Key: key, Category: category, Value: body, Content: body}
	if e.editTarget != "" && noteSubject(body) == "" && personalPossessive.MatchString(e.editTarget) && utf8.RuneCountInString(e.editTarget) <= 40 {
		v.Content = e.editTarget + "：" + body
		if !noteMaterial(v.Content) {
			return zero, rejectWrite("unsafe_or_oversized_note")
		}
	}
	v.proof = sealWrite(auth.Text, "", v, false)
	e.openNote = true
	v.proof.explicit, v.proof.evidence = true, e
	return v, nil
}

var listItemStart = regexp.MustCompile(`(?m)^[\t ]*(?:[-*•]|[0-9]{1,4}[.)、])\s+`)

// An oversized note can be submitted as a series of complete user-authorized
// pieces. Boundaries retain qualifiers and sub-lines within a list item.
func wholeNoteSection(body, quote string) bool {
	if quote == "" {
		return false
	}
	for _, paragraph := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n\n") {
		if strings.TrimSpace(paragraph) == strings.TrimSpace(strings.ReplaceAll(quote, "\r\n", "\n")) {
			return true
		}
	}
	starts := listItemStart.FindAllStringIndex(body, -1)
	for i, pos := range starts {
		end := len(body)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		if strings.TrimSpace(body[pos[0]:end]) == quote {
			return true
		}
	}
	return false
}

// Attribute subjects are compared literally to keep a model-selected key from
// replacing an unrelated note. Exact user-facing IDs and keys also bind targets.
var subjectSeparator = regexp.MustCompile(`(?i)^(.{1,96}?)(?:是|为|使用|采用|设为|改为|[：:]|\s+(?:is|are|uses?)\s+)`)
var personalPossessive = regexp.MustCompile(`(?i)^(?:我的|用户的|用户|我之前保存的|我保存的|my\s+|the user's\s+|the\s+)`)

func noteSubject(s string) string {
	p := subjectSeparator.FindStringSubmatch(strings.TrimSpace(s))
	if len(p) != 2 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(personalPossessive.ReplaceAllString(p[1], "")))
}

func explicitTarget(requested string, target Fact, key string) bool {
	t := cleanSentence(strings.TrimSpace(requested))
	if t == "" {
		return false
	}
	if matchesTargetExactly(t, target, key) {
		return true
	}
	t = strings.ToLower(strings.TrimSpace(personalPossessive.ReplaceAllString(t, "")))
	return t != "" && t == noteSubject(target.Content)
}

// Check the same live set as the mutation, under its transaction. A search
// result or model-selected key cannot disambiguate the user's subject.
func uniqueNoteSubject(ctx context.Context, tx *sql.Tx, scope Scope, subject string) error {
	rows, err := tx.QueryContext(ctx, `SELECT r.content FROM memory_facts f JOIN memory_fact_revisions r ON r.fact_id=f.id AND r.revision=f.head_revision
 WHERE f.scope_key=? AND f.deleted=0`, scope.key)
	if err != nil {
		return err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return err
		}
		if noteSubject(content) == subject {
			if found {
				return rejectWrite("ambiguous_memory_target: ask the user to identify the exact note or its ID")
			}
			found = true
		}
	}
	return rows.Err()
}

func matchesTargetExactly(request string, target Fact, key string) bool {
	t := cleanSentence(request)
	return t != "" && (t == key || t == target.ID || t == cleanSentence(target.Content))
}

func ValidateExplicitForgetV6(source string, in WriteRequest, target Fact, key, from string) error {
	if from != "" && from != "current" || (in.Key == "") == (in.FactID == "") || in.Content != "" || in.Value != "" {
		return rejectWrite("forget_target")
	}
	start, end, err := explicitQuote(source, in)
	if err != nil {
		return err
	}
	in.EvidenceStart, in.EvidenceEnd = &start, &end
	if err := ValidateForget(source, in, target, key); err == nil {
		return nil
	}
	req := explicitForget.FindStringSubmatch(cleanSentence(source))
	if len(req) != 2 || strings.TrimSpace(source) != strings.TrimSpace(in.Evidence) || !explicitTarget(req[1], target, key) {
		return rejectWrite("forget_target")
	}
	return nil
}
