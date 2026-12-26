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
		// The provider's own fault, whatever it says of it.
		{503, "the billing service is down", Unavailable, false},
		{529, "Overloaded", Unavailable, false},
		{500, "insufficient_quota", Unavailable, false},
		{408, "Request Timeout", Unavailable, false},
		{404, "no such model", "", false},
		{400, "bad request", "", false},
		{0, "stream lost", "", false},
	} {
		reason := Classify(c.status, c.detail)
		if reason != c.reason || Permanent(reason, c.status) != c.permanent {
			t.Errorf("%d %q: %q (permanent %v), want %q (%v)", c.status, c.detail, reason, Permanent(reason, c.status), c.reason, c.permanent)
		}
		summary, remedy := Explain(reason, "Set the key")
		if (summary == "") != (reason == "") || (remedy == "") != (reason == "") {
			t.Errorf("%q explained as %q, %q", reason, summary, remedy)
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
