package chatcompletions

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/protocol"
)

// AuthCheckName is doctor's chat-completions-auth: with secrets checked,
// whether each chat-completions binding's API key works.
const AuthCheckName = "chat-completions-auth"

// The credential codes doctor reports for a binding. They name no value
// and carry no provider text.
const (
	credOK            = "ok"
	credUnauthorised  = "unauthorised"
	credUnreachable   = "unreachable"
	credNotConfigured = "not_configured"
	credNotChecked    = "not_checked"
	credUnresolved    = "secret_unresolved"
	credUnexpected    = "unexpected_status"
	credRateLimited   = "rate_limited"
)

var credStatus = map[string]string{
	credOK: "ok", credNotChecked: "info",
	credUnreachable: "warn", credUnexpected: "warn", credRateLimited: "warn",
	credUnauthorised: "fail", credNotConfigured: "fail", credUnresolved: "fail",
}

var credRank = map[string]int{"ok": 0, "info": 1, "warn": 2, "fail": 3}

// AuthOptions are what the credential check reaches; a zero HTTP is a
// 15-second client.
type AuthOptions struct {
	// Budget bounds each binding's probe (default 8s); bindings are tried
	// at once.
	Budget time.Duration
	HTTP   *http.Client
	// Secrets resolves the secrets a binding selects (sdk.Host's
	// BindingSecrets).
	Secrets func(ctx context.Context, scope domain.ID, binding string, names []string) (map[string]string, error)
}

// CheckAuth is chat-completions-auth, run only when doctor checks secrets:
// for each binding, one free request with the binding's api_key_secret as
// the bearer token (none without one) and its headers, the endpoint and
// credential its turns use. The request lists <base_url>/models, or asks a
// provider whose list is public for its authenticated equivalent
// (authProbes). A key accepted by a model list that also answers a made-up
// one went unchecked: not_checked, never ok. Its data is each key's
// spending limit (KeyLimits), from that same request.
func CheckAuth(ctx context.Context, cfg protocol.CheckConfig, o AuthOptions) protocol.CheckRunResult {
	res := protocol.CheckRunResult{OK: true, Status: "ok", Code: credOK}
	// Every binding is tried at once, each within its own budget, so one
	// endpoint that never answers costs one budget and not the host's whole
	// deadline for check.run (20s). Items keep the config's order.
	type binding struct {
		scope domain.ID
		b     protocol.CheckBinding
		c     Config
	}
	var bindings []binding
	for _, scope := range cfg.Scopes {
		for _, b := range scope.Bindings {
			if b.Executor != Name {
				continue
			}
			if c, err := ParseConfig(b.Config); err == nil {
				bindings = append(bindings, binding{domain.ID(scope.ID), b, c})
			}
		}
	}
	budget := o.budget()
	codes := make([]string, len(bindings))
	limits := KeyLimits{Keys: make([]KeyLimit, len(bindings))}
	res.Items = make([]string, len(bindings))
	var wg sync.WaitGroup
	for i, j := range bindings {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			code, detail, limit := credential(cx, j.scope, j.b, j.c, o)
			codes[i], limits.Keys[i] = code, KeyLimit{ScopeID: string(j.scope), Binding: j.b.Name, SpendingLimit: limit}
			res.Items[i] = fmt.Sprintf("%s/%s: %s (%s)", j.scope, j.b.Name, code, detail)
		}()
	}
	wg.Wait()
	worst := ""
	for _, code := range codes {
		if worst == "" || credRank[credStatus[code]] > credRank[credStatus[worst]] {
			worst = code
		}
	}
	if worst == "" {
		res.Status, res.Code, res.Detail = "info", credNotConfigured, "no chat-completions bindings"
		return res
	}
	res.Status, res.Code = credStatus[worst], worst
	res.OK = res.Status != "fail"
	res.Data = limits.payload()
	return res
}

// credential checks one binding's key: its code, what was checked against
// where (never a value), and the key's spending limit where the provider
// says.
func credential(ctx context.Context, scope domain.ID, b protocol.CheckBinding, c Config, o AuthOptions) (string, string, SpendingLimit) {
	unknown := SpendingLimit{Limit: LimitUnknown}
	host := "the configured endpoint"
	if u, err := url.Parse(c.BaseURL); err == nil && u.Host != "" {
		host = u.Host
	}
	key, detail := "", host+", no key"
	if c.APIKeySecret != "" {
		if o.Secrets == nil {
			return credNotChecked, "the host can't resolve the binding's secrets", unknown
		}
		v, err := o.Secrets(ctx, scope, b.Name, []string{c.APIKeySecret})
		if err != nil || v[c.APIKeySecret] == "" {
			return credUnresolved, "api_key_secret didn't resolve", unknown
		}
		key, detail = v[c.APIKeySecret], host+", api_key_secret"
	}
	p, described := authProbes[strings.ToLower(host)]
	if !described {
		p = modelsProbe
	}
	code, status, limit := probe(ctx, c, p, key, o)
	switch {
	case code == "":
		return credUnreachable, detail, unknown
	case code == credUnexpected:
		return credUnexpected, fmt.Sprintf("%s, HTTP %d", detail, status), unknown
	case code != credOK:
		return code, detail, unknown
	case described:
		return code, detail + ", " + limit.String(), limit
	case key == "":
		return code, detail, unknown
	}
	// The key was accepted, but a provider whose model list is public
	// accepts any key there: ask again with one that can't be valid, and if
	// that is answered too, the key went unchecked rather than passed.
	if again, _, _ := probe(ctx, c, p, bogusKey, o); again == credOK {
		return credNotChecked, detail + ", the model list takes any key", unknown
	}
	return credOK, detail, unknown
}

// authProbe is a free request under <base_url> that needs the key. limit
// reads the key's spending limit from the reply, for a provider that
// describes the key there.
type authProbe struct {
	path  string
	limit func(body io.Reader) SpendingLimit
}

// modelsProbe is the probe for an endpoint with no authenticated one known:
// listing its models, free and usually behind the key.
var modelsProbe = authProbe{path: "/models"}

// bogusKey is the made-up key sent to tell an endpoint that checks keys
// from one that answers any.
const bogusKey = "open-conduit-doctor-not-a-key"

// authProbes are the providers whose model list is public, with the
// request that needs the key instead: OpenRouter's GET /key describes the
// key it is sent and refuses an unknown one.
var authProbes = map[string]authProbe{"openrouter.ai": {path: "/key", limit: openRouterLimit}}

// probe sends one GET to <base_url><p.path> with the binding's headers and,
// when given, the key as the bearer token, and classifies the answer by its
// status alone: "" when nothing answered, else a credential code and the
// HTTP status. An accepted key's limit is read from the same answer, and an
// answer that can't be read costs only that.
func probe(ctx context.Context, c Config, p authProbe, key string, o AuthOptions) (string, int, SpendingLimit) {
	limit := SpendingLimit{Limit: LimitUnknown}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+p.path, nil)
	if err != nil {
		return "", 0, limit
	}
	for name, value := range c.Headers {
		req.Header.Set(name, value)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("User-Agent", "open-conduit")
	client := o.HTTP
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, limit
	}
	defer func() { _ = resp.Body.Close() }()
	switch s := resp.StatusCode; {
	case s >= 200 && s < 300:
		if p.limit != nil {
			limit = p.limit(resp.Body)
		}
		return credOK, s, limit
	case s == http.StatusUnauthorized || s == http.StatusForbidden:
		return credUnauthorised, s, limit
	case s == http.StatusTooManyRequests:
		return credRateLimited, s, limit
	default:
		return credUnexpected, s, limit
	}
}

// probeBudget bounds one binding's credential probe, well inside the host's
// deadline for the whole check.
const probeBudget = 8 * time.Second

func (o AuthOptions) budget() time.Duration {
	if o.Budget > 0 {
		return o.Budget
	}
	return probeBudget
}
