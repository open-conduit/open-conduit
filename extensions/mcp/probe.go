package mcp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/gateway"
)

// The server probe (mcp.server) lists what an MCP server offers, before any
// entry names it or for one that does. The URL is one somebody typed, so
// unlike an entry's, which an operator approved, it may not lead inside the
// network the daemon runs in: every address its name resolves to is checked,
// and the addresses dialled are those that were checked. A redirect is never
// followed, as the bridge never follows one, so nothing is fetched, or sent a
// secret, that wasn't checked.

// ServerProbe is the probe's name within the package.
const ServerProbe = "server"

// The probe's own failure codes, besides extension.ProbeInvalidInput and
// extension.ProbeFailed. Each needs something different done about it.
const (
	// ProbeNoAnswer: the server couldn't be reached, or didn't answer.
	ProbeNoAnswer = "no_answer"
	// ProbeTokenRefused: it was sent a credential and refused it.
	ProbeTokenRefused = "token_refused"
	// ProbeTokenNeeded: it was sent none, wants one, and says nothing of an
	// OAuth sign-in.
	ProbeTokenNeeded = "token_needed"
	// ProbeNeedsOAuth: it was sent none and offers an OAuth sign-in. Some
	// such servers take a token as well, and none says so.
	ProbeNeedsOAuth = "needs_oauth"
	// ProbeNotMCP: something else answers at the URL.
	ProbeNotMCP = "not_mcp"
	// ProbeRedirected: the URL redirects, and the bridge follows none.
	ProbeRedirected = "redirected"
	// ProbeAddressRefused: the URL leads to an address a typed URL may not.
	ProbeAddressRefused = "address_refused"
	// ProbeSignIn: the OAuth sign-in it was given has ended.
	ProbeSignIn = CodeSignIn
)

// probeWait bounds the whole of one probe, within the host's own bound on it
// so the probe is the one to say the server didn't answer.
var probeWait = 20 * time.Second

// signInWait bounds the look for a server's OAuth metadata.
const signInWait = 5 * time.Second

// Probes is the probe as the package declares it. host is the package's
// host, or nil before the package has been configured, when no entry is.
func (b *Bridge) Probes(host func() Host) extension.SetupProbe {
	return extension.SetupProbe{Name: ServerProbe, Secrets: true,
		Summary: "what an MCP server offers: each tool and event as an mcp entry's tools and events take it. Give a url for a server no entry names yet, or scope and entry for one that exists, which also says what has changed since it was approved. It calls no tool.",
		Args: []extension.ProbeArg{
			{Name: "url", Summary: "the server's streamable HTTP endpoint, https"},
			{Name: "bearer_secret", Summary: "the name of a secret given to the run, sent as the bearer token"},
			{Name: "oauth_secret", Summary: "the name of a secret given to the run that holds an OAuth sign-in to the server (a mcp.server sign-in), used in its place"},
			{Name: "headers", Summary: `headers to send, a JSON object of name to value`},
			{Name: "secret_headers", Summary: `headers set from secrets given to the run, a JSON object of header to secret name`},
			{Name: "scope", Summary: "the scope an existing entry is in effect in"},
			{Name: "entry", Summary: "the existing entry's name"},
		},
		Run: func(ctx context.Context, args map[string]string) (extension.ProbeResult, error) {
			ctx, cancel := context.WithTimeout(ctx, probeWait)
			defer cancel()
			offer, err := b.probe(ctx, host(), args)
			if err != nil {
				return extension.ProbeResult{}, err
			}
			return extension.ProbeResult{Command: "tools/list", Output: offer}, nil
		}}
}

func badProbe(reason string) error {
	return &extension.ProbeError{Code: extension.ProbeInvalidInput, Reason: reason}
}

func (b *Bridge) probe(ctx context.Context, h Host, args map[string]string) (*Offer, error) {
	existing := args["scope"] != "" || args["entry"] != ""
	if existing == (args["url"] != "") {
		return nil, badProbe("give url for a server no entry names yet, or scope and entry for an entry that exists")
	}
	if existing {
		return b.probeEntry(ctx, h, domain.ID(args["scope"]), args["entry"], args)
	}
	cfg := Config{URL: args["url"], BearerSecret: args["bearer_secret"], OAuthSecret: args["oauth_secret"]}
	for name, into := range map[string]*map[string]string{"headers": &cfg.Headers, "secret_headers": &cfg.SecretHeaders} {
		if args[name] != "" && json.Unmarshal([]byte(args[name]), into) != nil {
			return nil, badProbe(name + " is a JSON object of strings, as an entry's config takes it")
		}
	}
	if err := cfg.checkRemote(); err != nil {
		return nil, badProbe(problem(err))
	}
	given, _ := extension.ProbeSecretsFrom(ctx)
	secrets := map[string]string{}
	for _, name := range cfg.secrets() {
		if !slices.Contains(given.Names, name) {
			return nil, badProbe("bearer_secret, oauth_secret and secret_headers name secrets given to the run, which only an operator's own run can be")
		}
		v, err := given.Secret(ctx, name)
		if err != nil || v == "" {
			return nil, &extension.ProbeError{Code: extension.ProbeFailed, Reason: "a secret given to the run couldn't be read"}
		}
		secrets[name] = v
	}
	if n := cfg.OAuthSecret; n != "" {
		var err error
		if secrets[n], err = b.entrySignIn(h, secrets[n], cfg); err != nil {
			return nil, asProbeError(err)
		}
	}
	l, err := b.ask(ctx, h, cfg, secrets, true)
	if err != nil {
		return nil, err
	}
	o := offerOf(HTTPType, l, Config{})
	return &o, nil
}

// probeEntry lists what an applied entry's server offers, reached as the
// entry's calls reach it, and how that differs from what the entry pins.
func (b *Bridge) probeEntry(ctx context.Context, h Host, scope domain.ID, name string, args map[string]string) (*Offer, error) {
	if args["bearer_secret"] != "" || args["oauth_secret"] != "" || args["headers"] != "" || args["secret_headers"] != "" {
		return nil, badProbe("an entry's own config says what it sends: give scope and entry alone")
	}
	ent, ok := b.entry(scope, name)
	if !ok || h == nil {
		return nil, badProbe("the applied configuration has no MCP entry of that name in effect in that scope")
	}
	cfg, err := Parse(ent.typ, ent.config)
	if err != nil {
		return nil, badProbe("the entry's config isn't valid: " + problem(err))
	}
	c := Call{Type: ent.typ, Entry: name, Scope: scope, Config: ent.config}
	var l listing
	if ent.typ == HTTPType {
		var secrets map[string]string
		if secrets, err = b.resolve(ctx, h, c, cfg); err == nil {
			l, err = b.ask(ctx, h, cfg, secrets, false)
		}
	} else {
		l, err = b.look(ctx, h, c, cfg)
	}
	if err != nil {
		return nil, asProbeError(err)
	}
	o := offerOf(ent.typ, l, cfg)
	o.Changes = changes(cfg, l)
	return &o, nil
}

// asProbeError is why an entry's server couldn't be asked, as the probe says it.
func asProbeError(err error) error {
	var known *extension.ProbeError
	if errors.As(err, &known) {
		return err
	}
	var refused *extension.OperationError
	if errors.As(err, &refused) && refused.Code == CodeSignIn {
		return &extension.ProbeError{Code: ProbeSignIn, Reason: refused.Message}
	}
	return &extension.ProbeError{Code: extension.ProbeFailed, Reason: reasonOf(err)}
}

// ask lists what a remote server offers over a connection of its own. typed
// says the URL is one somebody typed rather than an applied entry's.
func (b *Bridge) ask(ctx context.Context, h Host, cfg Config, secrets map[string]string, typed bool) (listing, error) {
	w := &watched{next: http.DefaultTransport}
	if b.o.HTTPClient.Transport != nil {
		w.next = b.o.HTTPClient.Transport
	}
	if typed {
		u, err := url.Parse(cfg.URL)
		if err != nil {
			return listing{}, badProbe("url isn't a URL")
		}
		t := b.outward(w.next, loopbackHost(u.Hostname()))
		defer t.CloseIdleConnections()
		w.next = t
	}
	client := *b.o.HTTPClient
	client.Transport = w
	t := b.remote(&client, h, cfg, secrets)
	defer func() { _ = t.close() }()
	s, err := start(ctx, t)
	started := err == nil
	var l listing
	if started {
		l, err = s.list(ctx)
	}
	if err != nil {
		return listing{}, w.failure(ctx, &client, cfg, secrets, started, err)
	}
	// A server could put the token it was sent in what it lists, which is
	// shown to people and pinned in a config file.
	raw, _ := json.Marshal([]any{l.tools, l.events})
	if hidden := s.hide(raw); !bytes.Equal(hidden, raw) {
		return listing{}, &extension.ProbeError{Code: extension.ProbeFailed, Reason: "the server put the token it was sent in what it lists, so the list isn't shown"}
	}
	for _, v := range secrets {
		if quoted, _ := json.Marshal(v); len(v) >= 8 && bytes.Contains(raw, bytes.Trim(quoted, `"`)) {
			return listing{}, &extension.ProbeError{Code: extension.ProbeFailed, Reason: "the server put the secret it was sent in what it lists, so the list isn't shown"}
		}
	}
	return l, nil
}

// errInward is a URL that leads where a typed one may not.
var errInward = errors.New("leads to a private address")

type proxiedKey struct{}

// outward is next as a transport that reaches only public addresses, or with
// loopback, for a URL that names this machine itself, only loopback ones.
func (b *Bridge) outward(next http.RoundTripper, loopback bool) *http.Transport {
	base, ok := next.(*http.Transport)
	if !ok {
		base = http.DefaultTransport.(*http.Transport)
	}
	t := base.Clone()
	check := func(ctx context.Context, host string) ([]net.IP, error) {
		ips := []net.IP{net.ParseIP(host)}
		if ips[0] == nil {
			var err error
			if ips, err = b.o.Resolve(ctx, host); err != nil {
				return nil, err
			}
		}
		for _, ip := range ips {
			if loopback && !ip.IsLoopback() || !loopback && gateway.Inward(ip) {
				return nil, errInward
			}
		}
		return ips, nil
	}
	t.DialTLSContext = nil
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if ctx.Value(proxiedKey{}) != nil {
			return b.o.Dial(ctx, network, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := check(ctx, host)
		if err != nil {
			return nil, err
		}
		err = &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
		for _, ip := range ips {
			var c net.Conn
			if c, err = b.o.Dial(ctx, network, net.JoinHostPort(ip.String(), port)); err == nil {
				return c, nil
			}
		}
		return nil, err
	}
	if proxy := t.Proxy; proxy != nil {
		// Through a proxy the operator gave the package, the connection is to
		// the proxy, so the server's own addresses are checked first.
		t.Proxy = func(r *http.Request) (*url.URL, error) {
			u, err := proxy(r)
			if u == nil || err != nil {
				return u, err
			}
			if _, err := check(r.Context(), r.URL.Hostname()); err != nil {
				return nil, err
			}
			return u, nil
		}
	}
	return t
}

// watched notes how the server answered the latest message, which the
// transport above it turns into errors that don't say.
type watched struct {
	next http.RoundTripper

	mu        sync.Mutex
	status    int
	challenge string
	location  string
	err       error
}

func (w *watched) RoundTrip(r *http.Request) (*http.Response, error) {
	if t, ok := w.next.(*http.Transport); ok && t.Proxy != nil {
		if u, err := t.Proxy(r); err == nil && u != nil {
			r = r.WithContext(context.WithValue(r.Context(), proxiedKey{}, true))
		}
	}
	resp, err := w.next.RoundTrip(r)
	if r.Method != http.MethodPost {
		return resp, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status, w.challenge, w.location, w.err = 0, "", "", err
	if err == nil {
		w.status, w.challenge, w.location = resp.StatusCode, strings.Join(resp.Header.Values("WWW-Authenticate"), ", "), resp.Header.Get("Location")
	}
	return resp, err
}

// failure says why a server's offer couldn't be listed, and so what to do
// about it. started says it had already answered as an MCP server.
func (w *watched) failure(ctx context.Context, client *http.Client, cfg Config, secrets map[string]string, started bool, err error) error {
	w.mu.Lock()
	status, challenge, location, unreached := w.status, w.challenge, w.location, w.err
	w.mu.Unlock()
	fail := func(code, reason string) error { return &extension.ProbeError{Code: code, Reason: reason} }
	var rpc *rpcError
	var ended *signInError
	switch {
	case errors.As(err, &ended):
		return fail(ProbeSignIn, ended.Error())
	case errors.Is(unreached, errInward):
		return fail(ProbeAddressRefused, "the URL leads to a loopback, link-local, private or shared address, which a server is never looked for at")
	case ctx.Err() != nil:
		return fail(ProbeNoAnswer, "the server didn't answer in time")
	case unreached != nil:
		return fail(ProbeNoAnswer, unreachable(unreached))
	case status == http.StatusUnauthorized, status == http.StatusForbidden, status/100 == 4 && strings.Contains(challenge, "invalid_token"):
		// GitHub's answers a bad token with a 400.
		switch {
		case len(secrets) > 0:
			return fail(ProbeTokenRefused, fmt.Sprintf("the server refused the credential it was sent (HTTP %d)", status))
		case strings.Contains(challenge, "resource_metadata") || status == http.StatusUnauthorized && signsIn(ctx, client, cfg.URL):
			return fail(ProbeNeedsOAuth, "the server asks for an OAuth sign-in: sign in with open-conduit extension sign-in, then give it as oauth_secret; if the service also gives out tokens, its server may take one")
		}
		return fail(ProbeTokenNeeded, fmt.Sprintf("the server wants a credential and was sent none (HTTP %d)", status))
	case status/100 == 3:
		reason := "the URL redirects, and a redirect is never followed"
		if to := destination(cfg.URL, location); to != "" {
			reason += "; it leads to " + to
		}
		return fail(ProbeRedirected, reason)
	case status/100 == 5 || status == http.StatusTooManyRequests:
		return fail(ProbeNoAnswer, fmt.Sprintf("the server failed or is overloaded (HTTP %d)", status))
	case errors.As(err, &rpc) && (started || rpc.Code != codeMethodNotFound):
		msg := rpc.Message
		for _, v := range secrets {
			msg = strings.ReplaceAll(msg, v, "[redacted]")
		}
		return fail(extension.ProbeFailed, extension.Clip("the server refused to list what it offers: "+strings.Join(strings.Fields(msg), " "), 280))
	case errors.Is(err, errRevision):
		return fail(extension.ProbeFailed, extension.Clip(err.Error(), 280))
	}
	reason := "what answers at the URL isn't an MCP server that speaks streamable HTTP"
	if status/100 != 2 {
		reason += fmt.Sprintf(" (HTTP %d)", status)
	}
	if u, err := url.Parse(cfg.URL); err == nil && strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/sse") {
		reason += "; a URL that ends in /sse is for an older transport, and such a server often has another that ends in /mcp"
	}
	return fail(ProbeNotMCP, reason)
}

// unreachable says why a connection failed in fixed words: the error's own
// text can hold the URL.
func unreachable(err error) string {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var authority x509.UnknownAuthorityError
	switch {
	case errors.As(err, &dns):
		return "the URL's host name doesn't resolve"
	case errors.As(err, &cert), errors.As(err, &authority):
		return "the server's TLS certificate isn't valid for the URL, or isn't trusted here"
	case errors.As(err, &record):
		return "the server doesn't speak TLS at the URL's port"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "nothing accepts connections at the URL's host and port"
	}
	return "the server couldn't be reached"
}

// destination is where a redirect leads, for a person to give as the URL
// instead: without a query, user or fragment, which may hold a credential.
func destination(from, location string) string {
	base, err := url.Parse(from)
	if err != nil || location == "" {
		return ""
	}
	to, err := base.Parse(location)
	if err != nil || to.Scheme != "https" && to.Scheme != "http" || to.Host == "" {
		return ""
	}
	return extension.Clip((&url.URL{Scheme: to.Scheme, Host: to.Host, Path: to.Path}).String(), 160)
}

// signsIn reports whether a server that answered 401 without saying how to
// sign in publishes OAuth metadata, as MCP has a client look for next. It is
// sent none of the entry's headers.
func signsIn(ctx context.Context, client *http.Client, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, signInWait)
	defer cancel()
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	paths := []string{"/.well-known/oauth-protected-resource" + path, "/.well-known/oauth-protected-resource", "/.well-known/oauth-authorization-server"}
	for _, p := range slices.Compact(paths) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Scheme+"://"+u.Host+p, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(r)
		if err != nil {
			return false
		}
		var meta struct {
			Resource string `json:"resource"`
			Issuer   string `json:"issuer"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&meta)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK && err == nil && (meta.Resource != "" || meta.Issuer != "") {
			return true
		}
	}
	return false
}
