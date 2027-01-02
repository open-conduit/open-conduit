package modelprovider

import (
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	for _, c := range []struct {
		status    int
		detail    string
		reason    string
		permanent bool
	}{
		{429, "slow down", RateLimit, false},
		{402, "Payment required", NoCredit, true},
		{400, "Your credit balance is too low to access the Anthropic API", NoCredit, true},
		{401, "insufficient credits", NoCredit, true},
		// A spend limit set in the Claude Console. Anthropic's docs give how
		// each message starts, and that it says when access resumes:
		// https://platform.claude.com/docs/en/api/rate-limits
		{400, "You have reached your specified API usage limits. You will regain access on 2027-01-01 at 00:00 UTC.", NoCredit, true},
		{400, "You have reached your specified workspace API usage limits. You will regain access on 2027-01-01 at 00:00 UTC.", NoCredit, true},
		{429, "This request would exceed your organization's rate limit of 30,000 input tokens per minute", RateLimit, false},
		// Some providers word a per-minute quota this way.
		{429, "You exceeded your current quota", NoCredit, false},
		{0, "You exceeded your current quota", NoCredit, true},
		{401, "bad key", Auth, true},
		{403, "forbidden", Auth, true},
		{403, "Your organization has blocked this model", Auth, true},
		{403, "Connection to billing.test blocked: resolved to a loopback address", Blocked, true},
		{401, "Connection to gemini.test blocked: resolved to a loopback address", Auth, true},
		// The provider's own fault, whatever it says of it.
		{503, "the billing service is down", Unavailable, false},
		{529, "Overloaded", Unavailable, false},
		{500, "insufficient_quota", Unavailable, false},
		{408, "Request Timeout", Unavailable, false},
		{404, "no such model", "", false},
		{400, "bad request", "", false},
		{0, "stream lost", "", false},
	} {
		reason := Classify(c.status, "", c.detail)
		if reason != c.reason || Permanent(reason, c.status, "") != c.permanent {
			t.Errorf("%d %q: %q (permanent %v), want %q (%v)", c.status, c.detail, reason, Permanent(reason, c.status, ""), c.reason, c.permanent)
		}
		summary, remedy := Explain(reason, c.detail, "Set the key")
		if (summary == "") != (reason == "") || (remedy == "") != (reason == "") {
			t.Errorf("%q explained as %q, %q", reason, summary, remedy)
		}
	}
}

// TestSpendCap: Anthropic refuses an account at its monthly spend cap with the
// status and type of a brief rate limit, and only its code tells them apart. The
// message alone doesn't, so a brief limit is never taken for a spent account.
func TestSpendCap(t *testing.T) {
	const capped = "You have reached your API usage limits: your organization has crossed its monthly API usage threshold, set based on your organization's API tier. You will regain access on 2026-09-01 at 00:00 UTC."
	for _, c := range []struct {
		status       int
		code, detail string
		reason       string
		permanent    bool
	}{
		{429, "enforced_spend_limit_reached", capped, NoCredit, true},
		{429, "contract_spend_limit_reached", "", NoCredit, true},
		{429, "", capped, RateLimit, false},
		{429, "ramp_limit_exceeded", "slow down", RateLimit, false},
		{429, "insufficient_quota", "You exceeded your current quota", NoCredit, false},
	} {
		reason := Classify(c.status, c.code, c.detail)
		if permanent := Permanent(reason, c.status, c.code); reason != c.reason || permanent != c.permanent {
			t.Errorf("%d %s %q: %q (permanent %v), want %q (%v)", c.status, c.code, c.detail, reason, permanent, c.reason, c.permanent)
		}
	}
}

// TestBlocked: a sandbox's proxy that refused the connection is named as what
// did, with the host and how to let it through, and the key isn't mentioned. All
// but the unlisted host are what claude 2.1.358, codex 0.180.0 and the
// Antigravity CLI 1.6.4 made of the 403s srt 0.0.81 and the gateway answered.
func TestBlocked(t *testing.T) {
	for _, c := range []struct{ detail, host, remedy string }{
		{"Error 403, Message: Connection to gemini.test blocked: resolved to a loopback address", "gemini.test", "Add that IP address"},
		{"API Error: 403 open-conduit gateway: localtest.me resolves to an address the gateway won't reach (::1)", "localtest.me", "Use the IP address"},
		{"unexpected status 403 Forbidden: open-conduit gateway: localtest.me resolves to an address the gateway won't reach (::1), url: http://localtest.me:9443/v1/responses", "localtest.me", "Use the IP address"},
		{"API Error: 403 open-conduit gateway: models.test:80 is not in this binding's network.allow", "models.test:80", "Add models.test:80 to"},
		// Cut short before the words that say which.
		{"", "the model provider", "network.allow"},
	} {
		if reason := Classify(403, "", c.detail); c.detail != "" && reason != Blocked {
			t.Errorf("%q is %q", c.detail, reason)
		}
		summary, remedy := Explain(Blocked, c.detail, "Set the key")
		if !strings.Contains(summary, "sandbox blocked its connection to "+c.host) || !strings.Contains(remedy, c.remedy) || strings.Contains(strings.ToLower(summary+remedy), "key") {
			t.Errorf("%q explained as %q, %q", c.detail, summary, remedy)
		}
	}
}

func TestServiceName(t *testing.T) {
	for endpoint, want := range map[string]string{
		"https://api.anthropic.com":          "Anthropic",
		"https://API.OpenAI.com:443/v1":      "OpenAI",
		"https://openrouter.ai/api/v1":       "OpenRouter",
		"https://gateway.example.com/v1":     "gateway.example.com",
		"https://gateway.example.com:443/v1": "gateway.example.com",
		"http://localhost:11434/v1":          "localhost:11434",
		"https://user:secret@example.com/":   "example.com",
		"not an address":                     "",
		"":                                   "",
	} {
		if got := ServiceName(endpoint); got != want {
			t.Errorf("%q is %q, want %q", endpoint, got, want)
		}
	}
}

func TestRedact(t *testing.T) {
	got := Redact("unexpected status 401 Unauthorized: Incorrect API key provided: sk-proj-abcd1234., url: http://x/v1")
	if strings.Contains(got, "abcd") || !strings.Contains(got, "401 Unauthorized") || !strings.Contains(got, "http://x/v1") {
		t.Fatal(got)
	}
}
