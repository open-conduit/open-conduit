package chatcompletions

import (
	"net/http"
	"regexp"
	"strings"
)

// explain is a failed attempt's reason in plain words: the outcome's
// summary, and its remedy, what the operator can do about it. The reason
// stays the stable code in the result's data; these are for people, so a
// view shows them as given and never has to know this executor's codes.
func explain(reason string, status int, detail string) (summary, remedy string) {
	d := strings.ToLower(detail)
	if (reason == failAuth || reason == failRateLimit || reason == failRequest) && (status == http.StatusPaymentRequired || outOfCredit(d)) {
		return "The model provider's account is out of credit",
			"Add credit or raise the spending limit on the provider's account, then run the turn again."
	}
	switch reason {
	case reasonConfig:
		if strings.Contains(d, "api_key_secret did not resolve") {
			return "No API key resolved for the model provider",
				"Set the secret the binding's api_key_secret names, then run the turn again."
		}
		return "The binding's configuration is not valid",
			"Correct the binding's config as the detail says and apply it, then run the turn again."
	case failAuth:
		return "The model provider refused the API key",
			"Set the key again (the secret the binding's api_key_secret names), then run the turn again."
	case failNotFound:
		return "The model provider doesn't know the model or the endpoint",
			"Check the binding's model and base_url, then run the turn again."
	case failRateLimit:
		return "The model provider's rate limit was reached",
			"Nothing to do: the turn is tried again when the limit resets."
	case failProvider:
		return "The model provider was unavailable",
			"Nothing to do unless it persists: the turn is tried again. If it keeps failing, check the provider's status and the binding's base_url."
	case failTimeout:
		return "The model provider didn't reply in time",
			"Nothing to do unless it persists: the turn is tried again. If it keeps failing, raise the binding's timeout_seconds."
	case failContext:
		return "The conversation is too long for the model",
			"Nothing to do: the next turn starts a fresh conversation from the session's last note. A model with a larger context window avoids it."
	case failRequest:
		return "The model provider refused the request",
			"The detail has the provider's reason. Check the binding's model and request settings, then run the turn again."
	case failMalformed:
		return "The model provider's reply couldn't be read",
			"Check that the binding's base_url serves the Chat Completions API. The turn is tried again."
	case reasonMaxRounds:
		return "The turn didn't end within its request limit",
			"Raise the binding's max_rounds or give the session a smaller task, then run the turn again."
	case reasonNoOutcome:
		return "The model stopped without ending its turn",
			"Run the turn again. If it keeps happening, the model may not follow tool calls well; try another model."
	case reasonToolbelt:
		return "The session's tools couldn't be opened",
			"Nothing to do unless it persists: the turn is tried again. If it keeps failing, check the daemon's log."
	case reasonState:
		return "The session's conversation couldn't be read or saved",
			"Check the daemon's log and its store, then run the turn again. If the conversation itself can't be read, clear it (open-conduit work continuity ID --clear) and the next turn starts afresh."
	case reasonInterrupted:
		return "The turn was interrupted",
			"The conversation is kept. Run the turn again, or send a message, to carry on."
	case reasonStopped:
		return "The turn was stopped, perhaps by the daemon stopping or the workspace sleeping",
			"The conversation is kept, and the turn carries on when it runs again."
	}
	return "The turn failed", ""
}

// outOfCredit reports a refusal that says the account has no credit left
// (OpenAI's insufficient_quota, Anthropic's credit balance, OpenRouter's
// insufficient credits), whatever status it came with.
func outOfCredit(d string) bool {
	for _, s := range []string{"insufficient_quota", "exceeded your current quota", "credit balance", "insufficient credit", "insufficient funds", "billing"} {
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

// redact replaces anything credential-shaped in a failure's detail, so a
// provider that quotes the key it was given ("Incorrect API key provided:
// sk-…") never has it stored or shown. The host already scrubs the exact
// secret values the run was served; this catches a masked or partial key
// and one the run was never served. It errs towards hiding: a long token
// of letters and digits, such as a request ID, is hidden too.
func redact(s string) string {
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
