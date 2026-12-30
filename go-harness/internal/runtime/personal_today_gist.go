package runtime

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

const todayGistMaxRunes = 120

var (
	gistRuleRE      = regexp.MustCompile(`^\s*([-*_]\s*){3,}$`)
	gistTableDivRE  = regexp.MustCompile(`^\s*\|?(\s*:?-{2,}:?\s*\|)+\s*:?-{2,}:?\s*\|?\s*$`)
	gistLeadRE      = regexp.MustCompile(`^\s*(?:#{1,6}\s+|>\s+|[-*+•]\s+|\d+[.)]\s+)`)
	gistLinkRE      = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	gistEmphasisRE  = regexp.MustCompile("[*_`~]+")
	gistSpacesRE    = regexp.MustCompile(`[ \t]+`)
	gistFillerRE    = regexp.MustCompile(`^(?i:好的|嗯+|收到|简单(?:说|讲)|总结(?:一下)?|汇报(?:一下)?|先说结论|结论|结果如下|更新|heads[ -]up|quick update|update|summary|fyi|note|ok(?:ay)?|sure|alright|here is|here's)[ \t]*[:：,，-]?[ \t]*`)
	gistLeadInRE    = regexp.MustCompile(`[:：]$`)
	gistUnixPathRE  = regexp.MustCompile(`(?:^|[\s(（'"` + "`" + `])/(?:Users|home|etc|var|tmp|opt|root|proc|sys|mnt|Volumes)/`)
	gistWinPathRE   = regexp.MustCompile(`(?i)(?:^|[\s(（'"` + "`" + `])[a-z]:[\\/]`)
	failRetriesRE   = regexp.MustCompile(`(?i)(?:\[failed after (\d+) retries\]|failed after (\d+) (?:retries|attempts)|after (\d+) retries)`)
	failKindMatcher = []struct {
		kind string
		re   *regexp.Regexp
	}{
		{"budget", regexp.MustCompile(`(?i)budget exhausted|shared .* budget|max_turn_requests|token budget|max_tokens_exceeded`)},
		{"quota", regexp.MustCompile(`(?i)quota|insufficient[_ ]|billing|credit balance|exceeded your current`)},
		{"rate_limit", regexp.MustCompile(`(?i)\b429\b|rate.?limit|too many requests|throttl`)},
		{"auth", regexp.MustCompile(`(?i)\b40[13]\b|unauthori[sz]ed|forbidden|authenticat|invalid.{0,12}(?:api.?key|token)|(?:api.?key|token).{0,12}(?:invalid|expired)`)},
		{"network", regexp.MustCompile(`(?i)timed? ?out|ETIMEDOUT|ECONNRESET|ECONNREFUSED|ENOTFOUND|EAI_AGAIN|fetch failed|network|socket hang up|getaddrinfo|connection refused|EOF`)},
		{"overloaded", regexp.MustCompile(`(?i)overloaded|\b50[0234]\b|server.?error|service unavailable|bad gateway|capacity|temporarily unavailable`)},
		{"cancelled", regexp.MustCompile(`(?i)\bcancel(?:led|ed)\b|explicitly cancelled|context canceled`)},
	}
)

func hasSensitiveTokenOrPath(s string) bool {
	if strings.Contains(s, "://") || strings.Contains(s, "..") || strings.Contains(s, `\\`) {
		return true
	}
	if gistUnixPathRE.MatchString(s) || gistWinPathRE.MatchString(s) {
		return true
	}
	lower := strings.ToLower(s)
	for _, word := range []string{"password", "secret", "token", "apikey", "api key", "api_key", "bearer", "sk-", "authorization", "private key", "密钥", "口令", "密码", "凭据"} {
		if strings.Contains(lower, word) {
			return true
		}
	}
	return false
}

// todayGist extracts one safe, human-readable line from a task or schedule
// summary without invoking any model. Sensitive lines are skipped or dropped.
func todayGist(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !utf8.ValidString(raw) {
		return ""
	}
	masked := secrets.Mask(raw)
	var lines []string
	var firstIsHeading bool
	for _, line := range strings.Split(strings.ReplaceAll(masked, "\r", ""), "\n") {
		l := strings.TrimSpace(line)
		if l == "" || gistRuleRE.MatchString(l) || gistTableDivRE.MatchString(l) {
			continue
		}
		if strings.HasPrefix(l, "```") {
			continue
		}
		isHeading := strings.HasPrefix(l, "#")
		l = gistLeadRE.ReplaceAllString(l, "")
		l = gistLinkRE.ReplaceAllString(l, "$1")
		l = gistEmphasisRE.ReplaceAllString(l, "")
		l = strings.Trim(strings.TrimSpace(l), "|")
		l = gistSpacesRE.ReplaceAllString(strings.TrimSpace(l), " ")
		if l == "" || hasSensitiveTokenOrPath(l) {
			continue
		}
		if len(lines) == 0 {
			firstIsHeading = isHeading
		}
		lines = append(lines, l)
		if len(lines) == 2 {
			break
		}
	}
	if len(lines) == 0 {
		return ""
	}
	chosen := lines[0]
	if (firstIsHeading || gistLeadInRE.MatchString(chosen)) && len(lines) > 1 {
		chosen = lines[1]
	}
	for range 2 {
		rest := gistFillerRE.ReplaceAllString(chosen, "")
		rest = strings.TrimSpace(rest)
		if rest == "" || rest == chosen {
			break
		}
		chosen = rest
	}
	chosen = strings.TrimRight(chosen, " \t:：,，;；、…")
	chosen = strings.TrimSpace(chosen)
	if chosen == "" || hasSensitiveTokenOrPath(chosen) {
		return ""
	}
	runes := []rune(chosen)
	if len(runes) > todayGistMaxRunes {
		return string(runes[:todayGistMaxRunes]) + "…"
	}
	return chosen
}

// classifyTodayFailure maps an error string into a coarse, localized-friendly
// failure category plus optional retry count.
func classifyTodayFailure(errText string) (kind string, retries int) {
	errText = strings.TrimSpace(errText)
	if errText == "" {
		return "", 0
	}
	if m := failRetriesRE.FindStringSubmatch(errText); m != nil {
		for _, sub := range m[1:] {
			if sub != "" {
				retries, _ = strconv.Atoi(sub)
				break
			}
		}
	}
	for _, entry := range failKindMatcher {
		if entry.re.MatchString(errText) {
			return entry.kind, retries
		}
	}
	return "", retries
}
