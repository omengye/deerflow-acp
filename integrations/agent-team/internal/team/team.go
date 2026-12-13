// Package team holds the storage-independent rules of an Agent team: request
// identity, limits, the bounded shared context and the prompts sent to member
// conversations. The design follows bytedance/deer-flow's agent-teams
// extension; member runs are DeerFlow ACP v2 sessions instead of host runs.
package team

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// A team may start empty and gain members later; it only needs a member
	// before work can be sent to it.
	MaxMembers = 8
	// Limits stop runaway delegation rather than cap a team's lifetime:
	// a handoff chain is bounded, and so is the backlog of requests members
	// have sent that have not finished yet. Requests the user sends are
	// deliberate and only queue. Finished chains leave through retention.
	MaxChainRequests    = 12  // requests sharing one root, so peer loops stay bounded
	MaxPendingFromPeers = 16  // unfinished requests members sent, per team
	MaxJobToolCalls     = 200 // recorded tool invocations per job
	ContextBytes        = 24000
	ResultBytes         = 6000  // excerpt in receipts and listings
	ResponseBytes       = 24000 // one tool response
	ResultPageBytes     = 12000 // one read_team_result page of a full answer
	// MaxOutputBytes guards against a malfunctioning member, not a size
	// policy: a final answer is bounded by the model's output tokens.
	MaxOutputBytes = 4 << 20

	NameChars    = 80
	GoalChars    = 2000
	TaskChars    = 4000
	KeyChars     = 128
	ContentChars = 1000
)

// Job kinds.
const (
	KindRequest = "request"
	KindReceipt = "receipt"
)

// Event kinds.
const (
	EventJob    = "job"    // a job was created or changed status
	EventTeam   = "team"   // the team's name or goal changed
	EventMember = "member" // a member joined, left or changed
)

// Job statuses. A blocked job keeps the head of its member's queue because
// its run outcome is unknown; it is rechecked when the service starts.
const (
	StatusQueued       = "queued"
	StatusSubmitting   = "submitting"
	StatusRunning      = "running"
	StatusWaitingInput = "waiting_input"
	StatusCancelling   = "cancelling"
	StatusBlocked      = "blocked"
	StatusCompleted    = "completed"
	StatusFailed       = "failed"
	StatusCancelled    = "cancelled"
)

// ErrInvalid marks input the caller must correct; it is safe to show.
var ErrInvalid = errors.New("invalid input")

func Invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func Terminal(status string) bool {
	return status == StatusCompleted || status == StatusFailed || status == StatusCancelled
}

// Identity derives stable IDs, so retrying a request with the same key
// returns the original record instead of creating another one.
func Identity(parts ...string) string {
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:32]
}

// Text trims a required string and bounds it by characters and by twice as
// many UTF-8 bytes, matching the upstream limits.
func Text(name, value string, limit int) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > limit || len(value) > limit*2 {
		return "", Invalid("%s must contain 1 to %d characters", name, limit)
	}
	return value, nil
}

// OptionalText is Text for fields that may be left empty, such as a goal.
func OptionalText(name, value string, limit int) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", nil
	}
	return Text(name, value, limit)
}

// Truncate keeps at most limit UTF-8 bytes without splitting a character.
func Truncate(value string, limit int) (string, bool) {
	if len(value) <= limit {
		return value, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut], true
}

// Page returns up to size bytes of text from offset, on UTF-8 boundaries.
// An offset inside a character moves to the next character; next is the
// offset of the following page, or len(text) after the last one.
func Page(text string, offset, size int) (page string, start, next int) {
	start = min(max(offset, 0), len(text))
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	page, _ = Truncate(text[start:], size)
	if page == "" && start < len(text) {
		// A page smaller than one character still makes progress.
		_, n := utf8.DecodeRuneInString(text[start:])
		page = text[start : start+n]
	}
	return page, start, start + len(page)
}

// TruncateResult bounds a member's final answer and says where to read the rest.
func TruncateResult(answer string) (string, bool) {
	text, cut := Truncate(answer, ResultBytes)
	if cut {
		text += fmt.Sprintf("\n[Excerpt of %d bytes; read_team_result with this job_id returns the full answer page by page.]", len(answer))
	}
	return text, cut
}

func JSONSize(value any) int {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
	return b.Len() - 1
}
