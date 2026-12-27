package observability

import (
	"regexp"
	"strings"
)

// Credential-shaped text. The core names no service, so a token is told by
// the shape its prefix gives it.
var (
	credKeyBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	credLabelled = regexp.MustCompile(`(?i)(api[ _-]?key[^:\n]{0,24}:\s*)[^\s,;]+`)
	credBearer   = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	credPrefixed = regexp.MustCompile(`\b(?:sk|pk|rk|gsk|xai|gh[oprsu]|[a-z]+_pat|glpat|hf|r8|xox[a-z]|xapp|lin_api|lin_oauth)[-_][A-Za-z0-9_*.\-]{6,}|\bAIza[A-Za-z0-9_\-]{20,}`)
	credLong     = regexp.MustCompile(`[A-Za-z0-9_\-]{32,}`)
)

// RedactCredentials replaces anything credential-shaped in free text that is
// stored or shown: a key someone quoted, whole, partial or masked. It is for
// what a caller can't know the secret values of; those it does know, it
// replaces first. It errs towards hiding: a long token of letters and digits
// is hidden too, so never give it an ID.
func RedactCredentials(s string) string {
	s = credKeyBlock.ReplaceAllString(s, "[redacted]")
	s = credLabelled.ReplaceAllString(s, "${1}[redacted]")
	s = credBearer.ReplaceAllString(s, "$1 [redacted]")
	s = credPrefixed.ReplaceAllString(s, "[redacted]")
	return credLong.ReplaceAllStringFunc(s, func(t string) string {
		if strings.ContainsAny(t, "0123456789") && strings.IndexFunc(t, isLetter) >= 0 {
			return "[redacted]"
		}
		return t
	})
}

func isLetter(r rune) bool { return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') }
