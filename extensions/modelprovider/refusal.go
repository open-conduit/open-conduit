// Package modelprovider is the shared kit for executors whose turns a model
// provider answers (chat-completions, codex, claude-code): what a
// provider's refusal means, whether trying again could help, and how to say
// so to a person. Each executor finds the refusal in its own tool's output
// and asks this package what it is, so the same refusal has the same reason
// code and the same words whichever executor met it. It also holds what a
// turn's status asks of a person (Asks), which they share too.
package modelprovider

import (
	"net/http"
	"regexp"
	"strings"
)

// The reasons a provider refuses a request that every executor reports the
// same way, as the outcome's reason code.
const (
	// RateLimit is a brief limit on requests or tokens. It passes by itself.
	// A subscription's usage limit, which lasts hours, is not one.
	RateLimit = "rate_limit"
	// NoCredit is an account with no credit or quota left, or at a spend limit
	// someone set on it.
	NoCredit = "no_credit"
	// Auth is a credential the provider doesn't accept.
	Auth = "auth"
)

// Classify is the reason for a refusal with an HTTP status (0 when none is
// known) and the provider's message, or "" when it is none of these. A
// refusal that names the account's credit is NoCredit whatever status it
// came with, except one that isn't about the account at all (a timeout, a
// server error, an unknown model).
func Classify(status int, detail string) string {
	switch {
	case status == http.StatusRequestTimeout || status == http.StatusNotFound || status >= 500:
		return ""
	case status == http.StatusPaymentRequired || outOfCredit(detail):
		return NoCredit
	case status == http.StatusTooManyRequests:
		return RateLimit
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return Auth
	}
	return ""
}

// Permanent reports a refusal only a person can fix, so retries are not
// spent on it: the credential, or an account out of credit. A quota refused
// as a 429 is the exception, since some providers word a per-minute quota
// that way.
func Permanent(reason string, status int) bool {
	return reason == Auth || reason == NoCredit && status != http.StatusTooManyRequests
}

// Explain is a reason in plain words: the outcome's summary, and its remedy,
// what a person can do about it. setKey says how to replace the credential
// for this executor, as an instruction. Both are "" for any other reason.
func Explain(reason, setKey string) (summary, remedy string) {
	switch reason {
	case RateLimit:
		return "The model provider's rate limit was reached",
			"Nothing to do: the turn is tried again when the limit resets."
	case NoCredit:
		return "The model provider's account is out of credit or at its spending limit",
			"Add credit or raise the spending limit on the provider's account, then run the turn again."
	case Auth:
		return "The model provider refused the API key", setKey + ", then run the turn again."
	}
	return "", ""
}

// outOfCredit reports a message that says the account has no credit left
// (OpenAI's insufficient_quota, Anthropic's credit balance, OpenRouter's
// insufficient credits), or is at a spend limit set on it. Anthropic refuses
// that as a 400 invalid_request_error that only the message tells apart:
// "specified" is the limit someone set, for the organisation or a workspace.
func outOfCredit(detail string) bool {
	d := strings.ToLower(detail)
	for _, s := range []string{"insufficient_quota", "exceeded your current quota", "credit balance", "insufficient credit", "insufficient funds", "billing",
		"specified api usage limit", "specified workspace api usage limit"} {
		if strings.Contains(d, s) {
			return true
		}
	}
	return false
}

// Credential-shaped text a provider's message can quote back.
var (
	credLabelled = regexp.MustCompile(`(?i)(api[ _-]?key[^:\n]{0,24}:\s*)[^\s,;]+`)
	credBearer   = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	credPrefixed = regexp.MustCompile(`\b(?:sk|pk|rk|gsk|xai|ghp|gho|ghs|ghu|github_pat|glpat|hf|r8)[-_][A-Za-z0-9_*.\-]{6,}|\bAIza[A-Za-z0-9_\-]{20,}`)
	credLong     = regexp.MustCompile(`[A-Za-z0-9_\-]{32,}`)
)

// Redact replaces anything credential-shaped in a failure's detail, so a
// provider that quotes the key it was given ("Incorrect API key provided:
// sk-…") never has it stored or shown. The host already scrubs the exact
// secret values the run was served; this catches a masked or partial key
// and one the run was never served. It errs towards hiding: a long token
// of letters and digits, such as a request ID, is hidden too.
func Redact(s string) string {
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
