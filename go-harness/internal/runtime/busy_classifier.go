package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

type BusyDecision string

const (
	BusyDecisionChat    BusyDecision = "CHAT"
	BusyDecisionSteer   BusyDecision = "STEER"
	BusyDecisionNewWork BusyDecision = "NEW_WORK"
)

const busyClassifyTimeout = 3500 * time.Millisecond

type BusyClassifyInput struct {
	SessionID       string
	RunID           string
	SessionModel    string
	ExecutionStatus string
	RecentContext   string
	UserText        string
}

type BusyClassifyResult struct {
	Decision BusyDecision
	Reply    string
	Usage    harness.Usage
	Called   bool
}

type BusyClassifierFunc func(context.Context, BusyClassifyInput) (BusyClassifyResult, error)

var (
	busyTagRE        = regexp.MustCompile(`(?is)^\s*\**\s*(CHAT|STEER|NEW_WORK)\b[\s*:：.-]*(.*)$`)
	busyQuoteStartRE = regexp.MustCompile(`^["“'「『]+`)
	busyQuoteEndRE   = regexp.MustCompile(`["”'」』]+$`)
)

// BuildBusyClassifyPrompt constructs a zero-tool prompt for classifying a user
// message sent while the Bot foreground turn is busy.
func BuildBusyClassifyPrompt(in BusyClassifyInput) (system, user string) {
	system = strings.Join([]string{
		"You are helping a busy personal assistant classify a new user message arriving while an earlier turn is still running.",
		"You have NO tools, CANNOT execute actions, CANNOT approve permissions, and CANNOT save memory.",
		"Classify the new message into exactly one category on the first line:",
		"- CHAT: small talk, reactions, quick general factual questions, or clarifications that need no tools and do not alter the running task. Reply directly in 1-2 short natural sentences in the user's language.",
		"- STEER: corrections, constraints, narrowing, stop/pause requests, or details intended for the currently running task. Keep reply empty or a brief 2-5 word acknowledgement.",
		"- NEW_WORK: a clearly independent new request that needs tools or execution time after the current turn finishes. Reply in 1 short sentence acknowledging it will run next.",
		"When unsure between CHAT and STEER, always output STEER.",
		"Output format: Line 1 is strictly CHAT, STEER, or NEW_WORK. Line 2+ is the short reply text only. No markdown headings.",
	}, "\n")
	var parts []string
	if in.ExecutionStatus != "" {
		parts = append(parts, "Current turn status: "+in.ExecutionStatus)
	}
	if in.RecentContext != "" {
		parts = append(parts, "Recent conversation (latest last):\n"+in.RecentContext)
	}
	clipped := clipRunes(strings.TrimSpace(in.UserText), 2000)
	parts = append(parts, "New user message:\n"+clipped)
	return system, strings.Join(parts, "\n\n")
}

// ParseBusyClassification parses the strict CHAT | STEER | NEW_WORK response.
func ParseBusyClassification(raw string) (BusyDecision, string, bool) {
	m := busyTagRE.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return "", "", false
	}
	decision := BusyDecision(strings.ToUpper(m[1]))
	reply := strings.TrimSpace(m[2])
	reply = busyQuoteEndRE.ReplaceAllString(busyQuoteStartRE.ReplaceAllString(reply, ""), "")
	reply = strings.TrimSpace(secrets.Mask(reply))
	reply = clipRunes(reply, 400)
	if (decision == BusyDecisionChat || decision == BusyDecisionNewWork) && reply == "" {
		return "", "", false
	}
	return decision, reply, true
}

func clipRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// recentConversationSnippetTx collects at most 6 recent user inputs (secrets
// masked, no raw tool payloads) for bounded busy-turn classification context.
func recentConversationSnippetTx(ctx context.Context, tx *sql.Tx, sessionID string) string {
	rows, err := tx.QueryContext(ctx, `SELECT i.content FROM harness_runs r JOIN harness_inputs i ON i.run_id=r.id WHERE r.session_id=? ORDER BY r.created_at DESC LIMIT 6`, sessionID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var lines []string
	total := 0
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		var parts []harness.Content
		if json.Unmarshal(raw, &parts) != nil {
			continue
		}
		var sb strings.Builder
		for _, p := range parts {
			if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
				if sb.Len() > 0 {
					sb.WriteByte(' ')
				}
				sb.WriteString(strings.TrimSpace(p.Text))
			}
		}
		text := clipRunes(secrets.Mask(sb.String()), 320)
		if text == "" {
			continue
		}
		if total+len(text) > 2400 {
			break
		}
		total += len(text)
		lines = append(lines, "User: "+text)
	}
	slices.Reverse(lines)
	return strings.Join(lines, "\n")
}
