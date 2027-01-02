// Package modelprovider is the shared kit for executors whose turns a model
// provider answers (chat-completions, codex, claude-code, antigravity): what a
// provider's refusal means, whether trying again could help, and how to say
// so to a person. Each executor finds the refusal in its own tool's output
// and asks this package what it is, so the same refusal has the same reason
// code and the same words whichever executor met it. It also holds what a
// turn's status asks of a person (Asks), and how a turn is shown to one
// (Conversation, RenderActivity), which they share too.
package modelprovider

import (
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/observability"
)

// The reasons a provider refuses a request that every executor reports the
// same way, as the outcome's reason code.
const (
	// RateLimit is a brief limit on requests or tokens. It passes by itself.
	// A subscription's usage limit, which lasts hours, is not one.
	RateLimit = "rate_limit"
	// NoCredit is an account with no credit or quota left, or at a spend limit,
	// whether someone set it or it is the most the account's tier may spend in
	// a month.
	NoCredit = "no_credit"
	// Auth is a credential the provider doesn't accept.
	Auth = "auth"
	// NoModel is a model the provider doesn't have for this account. Only an
	// executor that is told so by name reports it: Classify can't tell one from
	// another thing not found.
	NoModel = "model_unavailable"
	// Blocked is a request the sandbox's or the container's own proxy refused,
	// so the provider never saw it or the credential.
	Blocked = "endpoint_blocked"
	// Unavailable is a provider that didn't answer: it couldn't be reached,
	// cut the connection off, or said the fault was its own. Nothing was
	// refused, so a result with it carries an extension.Outage and the host
	// holds the Work until the provider answers.
	Unavailable = extension.ReasonOutage
)

// spendCaps are the provider's own codes for an account at its monthly spend
// cap. Anthropic refuses that as a 429 rate_limit_error, as it does a brief
// rate limit, but it lasts until the next month or a higher tier, and only the
// code is meant to tell the two apart: its docs say not to match the message.
// They give the first code (https://platform.claude.com/docs/en/api/rate-limits);
// the second is one claude 2.1.358 knows beside it.
var spendCaps = []string{"enforced_spend_limit_reached", "contract_spend_limit_reached"}

// Classify is the reason for a refusal with an HTTP status (0 when none is
// known), the provider's own code for it ("" when it gave none or the tool
// that met the refusal doesn't pass it on) and the provider's message, or ""
// when it is none of these. A code for a spend cap is NoCredit. Otherwise a
// timeout or a server error, whatever its message, is Unavailable. A refusal
// that names the account's credit is NoCredit whatever other status it came
// with, except one that isn't about the account at all (an unknown model). A
// 403 in the words of a sandbox's proxy is Blocked, whatever the host it
// names is called.
func Classify(status int, code, detail string) string {
	switch {
	case slices.Contains(spendCaps, code):
		return NoCredit
	case status == http.StatusRequestTimeout || status >= 500:
		return Unavailable
	case status == http.StatusNotFound:
		return ""
	case status == http.StatusForbidden && blockedBy(detail) != nil:
		return Blocked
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
// spent on it: the credential, a model it doesn't have, an address the sandbox's proxy won't connect
// to, or an account out of credit. A quota refused as a 429 is the exception,
// since some providers word a per-minute quota that way, unless the provider's
// code says it is a spend cap. status and code are those Classify was given.
func Permanent(reason string, status int, code string) bool {
	return reason == Auth || reason == NoModel || reason == Blocked ||
		reason == NoCredit && (status != http.StatusTooManyRequests || slices.Contains(spendCaps, code))
}

// Explain is a reason in plain words: the outcome's summary, and its remedy,
// what a person can do about it. detail is the message the reason was read
// from, and setKey says how to replace the credential for this executor, as an
// instruction. Both are "" for any other reason.
func Explain(reason, detail, setKey string) (summary, remedy string) {
	switch reason {
	case RateLimit:
		return "The model provider's rate limit was reached",
			"Nothing to do: the turn is tried again when the limit resets."
	case NoCredit:
		return "The model provider's account is out of credit or at its spending limit",
			"Add credit or raise the spending limit on the provider's account, then run the turn again."
	case Auth:
		return "The model provider refused the API key", setKey + ", then run the turn again."
	case Blocked:
		b := blockedBy(detail)
		if b == nil {
			return "The agent's sandbox blocked its connection to the model provider",
				"Check the binding's network.allow and the address it sends its requests to, then run the turn again."
		}
		return "The agent's sandbox blocked its connection to " + b.host + ", where the model is", b.remedy + ", then run the turn again."
	case Unavailable:
		// An agent's own tool may say no more than this of a sandbox's proxy
		// that refused to open a tunnel for https.
		return "The model provider didn't answer",
			"Nothing to do unless it persists: the turn is tried again by itself. If it does, check the provider's status page and the address the binding sends its requests to. A sandbox won't connect to a name that resolves to this machine, nor a container to one on a private network."
	}
	return "", ""
}

// block is a connection a sandbox's proxy refused: to what host, and what lets
// the next one through, as an instruction.
type block struct{ host, remedy string }

// How the proxies word a 403 of their own, which a tool passes on among words
// of its own. Over https they refuse the tunnel instead, and no tool says why.
var (
	// srt's (0.0.81), for a listed name that resolves to this machine, a
	// link-local address or the like.
	srtAddress = regexp.MustCompile(`Connection to (\S+) blocked: resolved to `)
	// The egress gateway's, for a listed name that resolves to any address
	// that isn't public, and for a host that isn't listed.
	gatewayAddress  = regexp.MustCompile(`open-conduit gateway: (\S+) resolves to an address the gateway won't reach`)
	gatewayUnlisted = regexp.MustCompile(`open-conduit gateway: (\S+) is not in this binding's network\.allow`)
)

// blockedBy reads the block out of a refusal's message, nil when the message
// isn't a sandbox's proxy's.
func blockedBy(detail string) *block {
	if m := srtAddress.FindStringSubmatch(detail); m != nil {
		return &block{m[1], "The name resolves to an address the sandbox won't connect to, such as this machine's own. Add that IP address to the binding's network.allow, beside the name"}
	}
	if m := gatewayAddress.FindStringSubmatch(detail); m != nil {
		return &block{m[1], "The name resolves to an address on this machine or a private network, which a container reaches only by IP address. Use the IP address it has on the network (not 127.0.0.1, which is the container itself) in the URL the binding sends its requests to, and add it to the binding's network.allow"}
	}
	if m := gatewayUnlisted.FindStringSubmatch(detail); m != nil {
		return &block{m[1], "Add " + m[1] + " to the binding's network.allow"}
	}
	return nil
}

// serviceNames are what a sentence calls the providers whose API's host isn't
// their name.
var serviceNames = map[string]string{
	"api.anthropic.com":                 "Anthropic",
	"api.openai.com":                    "OpenAI",
	"openrouter.ai":                     "OpenRouter",
	"generativelanguage.googleapis.com": "Google Gemini",
	"api.groq.com":                      "Groq",
	"api.mistral.ai":                    "Mistral",
	"api.deepseek.com":                  "DeepSeek",
	"api.x.ai":                          "xAI",
}

// ServiceName is what a sentence calls the provider at an endpoint
// (extension.Outage.Service): its name when it is a well-known one, else its
// host. It is "" for an address with none.
func ServiceName(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return ""
	}
	if name := serviceNames[strings.ToLower(u.Hostname())]; name != "" {
		return name
	}
	host := strings.ToLower(u.Host)
	if h, port, err := net.SplitHostPort(host); err == nil && (port == "443" && u.Scheme == "https" || port == "80" && u.Scheme == "http") {
		host = h
	}
	if !extension.ValidService(host) {
		return ""
	}
	return host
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

// Redact replaces anything credential-shaped in a failure's detail, so a
// provider that quotes the key it was given ("Incorrect API key provided:
// sk-…") never has it stored or shown. The host already scrubs the exact
// secret values the run was served; this catches a masked or partial key
// and one the run was never served.
func Redact(s string) string { return observability.RedactCredentials(s) }
