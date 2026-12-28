package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// The OAuth a server's sign-in speaks, as MCP 2026-07-28's authorization part
// has a client do it: find the server's authorization server, name ourselves
// to it, send the person there with PKCE and the server named as the
// resource, and exchange what comes back. signin.go keeps the result.

// ClientDocument is the client metadata document that names Open Conduit to an
// authorization server that takes one, for a sign-in that comes back to a
// loopback address. The site publishes it (site/public/oauth/client.json). An
// application with a web address of its own gives a document of its own.
const ClientDocument = "https://open-conduit.github.io/open-conduit/oauth/client.json"

// The codes a sign-in is refused with, besides extension.ProbeInvalidInput and
// the probe's ProbeNoAnswer and ProbeAddressRefused.
const (
	// SignInNotOffered: the server publishes no OAuth metadata.
	SignInNotOffered = "no_sign_in"
	// SignInUnsupported: its authorization server can't do what MCP requires
	// of one, or its metadata doesn't hold together.
	SignInUnsupported = "sign_in_unsupported"
	// SignInNeedsClient: it lets no client name itself, so somebody has to
	// register one there and give its ID.
	SignInNeedsClient = "needs_client"
	// SignInExpired: the return is for no sign-in under way.
	SignInExpired = "sign_in_expired"
	// SignInDeclined: the person, or the service, said no.
	SignInDeclined = "sign_in_declined"
	// SignInFailed: the authorization server refused the exchange, or didn't
	// answer it.
	SignInFailed = "sign_in_failed"
)

// oauthClient is who we are to an authorization server.
type oauthClient struct {
	ID     string `json:"id"`
	Secret string `json:"secret,omitempty"`
	// Method is how the client authenticates at the token endpoint: none,
	// client_secret_basic or client_secret_post.
	Method string `json:"method,omitempty"`
	// Given says a person gave it, rather than it registering itself.
	Given bool `json:"given,omitempty"`
	// Redirect is the address it was registered with.
	Redirect string `json:"redirect,omitempty"`
}

// service is a server and the authorization server that signs people in to it.
type service struct {
	// URL is the entry's, and Resource what the tokens are asked for.
	URL       string      `json:"url"`
	Resource  string      `json:"resource"`
	Issuer    string      `json:"issuer"`
	TokenURL  string      `json:"token_url"`
	RevokeURL string      `json:"revoke_url,omitempty"`
	Client    oauthClient `json:"client"`
	Scopes    []string    `json:"scopes,omitempty"`
	// Trusted says an applied entry already named the URL when it was signed
	// in to, so it may be inside the network, as that entry's calls may.
	Trusted bool `json:"trusted,omitempty"`
}

// authServer is what an authorization server publishes of itself (RFC 8414,
// or OpenID Connect Discovery, which has the same fields).
type authServer struct {
	Issuer          string   `json:"issuer"`
	Authorize       string   `json:"authorization_endpoint"`
	Token           string   `json:"token_endpoint"`
	Register        string   `json:"registration_endpoint"`
	Revoke          string   `json:"revocation_endpoint"`
	Challenges      []string `json:"code_challenge_methods_supported"`
	Scopes          []string `json:"scopes_supported"`
	AuthMethods     []string `json:"token_endpoint_auth_methods_supported"`
	ClientDocuments bool     `json:"client_id_metadata_document_supported"`
	NamesIssuer     bool     `json:"authorization_response_iss_parameter_supported"`
}

// maxMetadata bounds a document or an answer from an authorization server.
const maxMetadata = 256 << 10

func signInRefusal(code, msg string) error { return refuse(code, msg) }

// endpoint accepts an address a token, a code or a person may be sent to:
// https, or http to this machine for a server that is itself on it.
func endpoint(raw string, loopback bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && loopback && loopbackHost(u.Hostname())
}

func onLoopback(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && loopbackHost(u.Hostname())
}

// getJSON reads a metadata document. found is false for an answer that isn't
// one, and err is for a server that couldn't be reached.
func getJSON(ctx context.Context, client *http.Client, from string, out any) (found bool, err error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return false, err
	}
	r.Header.Set("Accept", "application/json")
	r.Header.Set("MCP-Protocol-Version", ModernVersion)
	resp, err := client.Do(r)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata))
	return resp.StatusCode == http.StatusOK && err == nil && json.Unmarshal(raw, out) == nil, nil
}

// challenge is a WWW-Authenticate header's Bearer challenge.
type challenge struct{ metadata, scope, err string }

var authParam = regexp.MustCompile(`([A-Za-z0-9_-]+)\s*=\s*(?:"((?:[^"\\]|\\.)*)"|([^\s,"]+))|([A-Za-z0-9_-]+)(?:\s+|$)`)

func bearerChallenge(h http.Header) challenge {
	var c challenge
	bearer := false
	for _, m := range authParam.FindAllStringSubmatch(strings.Join(h.Values("WWW-Authenticate"), ", "), -1) {
		if m[1] == "" {
			// A word alone names the scheme of the parameters after it.
			bearer = strings.EqualFold(m[4], "Bearer")
			continue
		}
		v := m[3]
		if v == "" {
			v = regexp.MustCompile(`\\(.)`).ReplaceAllString(m[2], "$1")
		}
		if !bearer {
			continue
		}
		switch strings.ToLower(m[1]) {
		case "resource_metadata":
			c.metadata = v
		case "scope":
			c.scope = v
		case "error":
			c.err = v
		}
	}
	return c
}

// found is what discovery learnt of a server's sign-in.
type found struct {
	resource string
	scopes   []string
	as       authServer
}

// unreachedService is the refusal for a service that didn't answer.
func unreachedService(ctx context.Context, err error, what string) error {
	switch {
	case errors.Is(err, errInward):
		return signInRefusal(ProbeAddressRefused, what+" is at a loopback, link-local, private or shared address, which a sign-in never goes to")
	case ctx.Err() != nil:
		return signInRefusal(ProbeNoAnswer, what+" didn't answer in time")
	}
	return signInRefusal(ProbeNoAnswer, what+" didn't answer: "+unreachable(err))
}

// discoverSignIn finds how a server's people sign in: the protected resource
// metadata its challenge names, or its well-known place, then the metadata of
// the authorization server that names.
func discoverSignIn(ctx context.Context, client *http.Client, server string) (found, error) {
	var out found
	u, err := url.Parse(server)
	if err != nil {
		return out, signInRefusal(extension.ProbeInvalidInput, "url isn't a URL")
	}
	loopback := loopbackHost(u.Hostname())
	origin := u.Scheme + "://" + u.Host
	s := &session{modern: true, version: ModernVersion}
	body, headers := s.request(1, "server/discover", nil, false)
	resp, err := (&httpTransport{url: server, client: client}).do(ctx, body, headers, "")
	if err != nil {
		return out, unreachedService(ctx, err, "the server")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxMetadata))
	_ = resp.Body.Close()
	ch := bearerChallenge(resp.Header)

	var res struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
		Scopes   []string `json:"scopes_supported"`
	}
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	places := slices.Compact([]string{origin + "/.well-known/oauth-protected-resource" + path, origin + "/.well-known/oauth-protected-resource"})
	if ch.metadata != "" {
		if !endpoint(ch.metadata, loopback) {
			return out, signInRefusal(SignInUnsupported, "the server names a place for its sign-in that isn't https")
		}
		places = []string{ch.metadata}
	}
	var unread error
	for _, p := range places {
		res.Resource, res.Servers, res.Scopes = "", nil, nil
		ok, err := getJSON(ctx, client, p, &res)
		unread = errors.Join(unread, err)
		if ok && res.Resource != "" {
			break
		}
	}
	out.resource = resourceOf(server)
	switch {
	case res.Resource != "":
		// A document for another server would have its tokens sent here.
		if !covers(res.Resource, server) {
			return out, signInRefusal(SignInUnsupported, "the server's sign-in metadata is for another server")
		}
		out.resource = res.Resource
	case ctx.Err() != nil:
		return out, unreachedService(ctx, unread, "the server")
	case ch.metadata != "":
		return out, signInRefusal(SignInUnsupported, "the server names sign-in metadata that can't be read")
	}
	if len(res.Servers) == 0 {
		// A server of an earlier revision is its own authorization server.
		res.Servers = []string{origin}
	}
	out.scopes = strings.Fields(ch.scope)
	if len(out.scopes) == 0 {
		out.scopes = res.Scopes
	}
	unread = nil
	for _, issuer := range res.Servers {
		if !endpoint(issuer, loopback) {
			continue
		}
		for _, p := range issuerPlaces(issuer) {
			var as authServer
			ok, err := getJSON(ctx, client, p, &as)
			unread = errors.Join(unread, err)
			if !ok || as.Issuer == "" {
				continue
			}
			// It must be the one asked for: a document that claims another
			// issuer could have a person sign in there for whoever wrote it.
			if as.Issuer != issuer && !(res.Resource == "" && as.Issuer == issuer+"/") {
				return out, signInRefusal(SignInUnsupported, "the authorization server's metadata names another issuer")
			}
			out.as = as
			return out, checkAuthServer(as, loopback)
		}
	}
	if errors.Is(unread, errInward) || ctx.Err() != nil {
		return out, unreachedService(ctx, unread, "the server's authorization server")
	}
	if res.Resource == "" {
		return out, signInRefusal(SignInNotOffered, "the server offers no OAuth sign-in")
	}
	return out, signInRefusal(SignInUnsupported, "the server's authorization server publishes no metadata that can be read")
}

func checkAuthServer(as authServer, loopback bool) error {
	switch {
	case !endpoint(as.Authorize, loopback) || !endpoint(as.Token, loopback) ||
		as.Register != "" && !endpoint(as.Register, loopback) || as.Revoke != "" && !endpoint(as.Revoke, loopback):
		return signInRefusal(SignInUnsupported, "the authorization server has an endpoint that is missing or isn't https")
	case !slices.Contains(as.Challenges, "S256"):
		return signInRefusal(SignInUnsupported, "the authorization server doesn't say that it supports PKCE (S256), which MCP requires")
	}
	return nil
}

// issuerPlaces are where an issuer's metadata may be, in the order MCP has a
// client look.
func issuerPlaces(issuer string) []string {
	u, err := url.Parse(issuer)
	if err != nil {
		return nil
	}
	origin, path := u.Scheme+"://"+u.Host, strings.TrimSuffix(u.EscapedPath(), "/")
	out := []string{origin + "/.well-known/oauth-authorization-server" + path, origin + "/.well-known/openid-configuration" + path}
	if path != "" {
		out = append(out, origin+path+"/.well-known/openid-configuration")
	}
	return out
}

// resourceOf is a server's URL as the resource indicator names it.
func resourceOf(server string) string {
	u, err := url.Parse(server)
	if err != nil {
		return server
	}
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if u.Path == "/" {
		u.Path = ""
	}
	return u.String()
}

// covers reports whether a protected resource is the server, or the part of
// its host that the server is in.
func covers(resource, server string) bool {
	r, err1 := url.Parse(resource)
	s, err2 := url.Parse(server)
	if err1 != nil || err2 != nil || r.Fragment != "" || !strings.EqualFold(r.Scheme, s.Scheme) || !strings.EqualFold(r.Host, s.Host) {
		return false
	}
	if r.RawQuery != "" && r.RawQuery != s.RawQuery {
		return false
	}
	under := strings.TrimSuffix(r.EscapedPath(), "/") + "/"
	return strings.HasPrefix(strings.TrimSuffix(s.EscapedPath(), "/")+"/", under)
}

// chooseClient is who we are to the authorization server: the client a person
// gave, else a metadata document where it takes one, else one that registers
// itself. earlier is the client the last sign-in there used, which is used
// again when it can be.
func chooseClient(ctx context.Context, client *http.Client, as authServer, given oauthClient, earlier *oauthClient, redirect string, scopes []string) (oauthClient, error) {
	document := ""
	switch {
	case strings.HasPrefix(given.ID, "https://"):
		document = given.ID
	case given.ID != "":
		given.Given, given.Redirect = true, redirect
		given.Method = "none"
		if given.Secret != "" {
			given.Method = secretMethod(as)
		}
		return given, nil
	case onLoopback(redirect):
		document = ClientDocument
	}
	public := len(as.AuthMethods) == 0 || slices.Contains(as.AuthMethods, "none")
	if document != "" && as.ClientDocuments && public {
		var doc struct {
			ID string `json:"client_id"`
		}
		// The authorization server will read it too. One it couldn't would
		// fail in the person's browser, where nothing can try another way.
		if ok, _ := getJSON(ctx, client, document, &doc); ok && doc.ID == document || given.ID != "" {
			return oauthClient{ID: document, Method: "none", Given: given.ID != "", Redirect: redirect}, nil
		}
	}
	if earlier != nil && !earlier.Given && earlier.Redirect == redirect && !strings.HasPrefix(earlier.ID, "https://") {
		return *earlier, nil
	}
	if as.Register == "" {
		return oauthClient{}, signInRefusal(SignInNeedsClient, "the service lets no client register itself: register one there with the redirect address "+redirect+", and give its client_id (and client_secret, if it has one)")
	}
	return register(ctx, client, as, redirect, scopes, public)
}

func secretMethod(as authServer) string {
	if len(as.AuthMethods) > 0 && !slices.Contains(as.AuthMethods, "client_secret_basic") && slices.Contains(as.AuthMethods, "client_secret_post") {
		return "client_secret_post"
	}
	return "client_secret_basic"
}

// register is dynamic client registration (RFC 7591).
func register(ctx context.Context, client *http.Client, as authServer, redirect string, scopes []string, public bool) (oauthClient, error) {
	ask := map[string]any{"client_name": "Open Conduit", "client_uri": "https://open-conduit.github.io/open-conduit/", "redirect_uris": []string{redirect},
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "token_endpoint_auth_method": "none", "application_type": "web"}
	if onLoopback(redirect) {
		ask["application_type"] = "native"
	}
	if !public {
		ask["token_endpoint_auth_method"] = secretMethod(as)
	}
	if len(scopes) > 0 {
		ask["scope"] = strings.Join(scopes, " ")
	}
	body, _ := json.Marshal(ask)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, as.Register, bytes.NewReader(body))
	if err != nil {
		return oauthClient{}, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	resp, err := client.Do(r)
	if err != nil {
		return oauthClient{}, unreachedService(ctx, err, "the authorization server")
	}
	defer resp.Body.Close()
	var got struct {
		ID     string `json:"client_id"`
		Secret string `json:"client_secret"`
		Method string `json:"token_endpoint_auth_method"`
		Error  string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxMetadata)).Decode(&got)
	if resp.StatusCode/100 != 2 || got.ID == "" {
		return oauthClient{}, signInRefusal(SignInNeedsClient, fmt.Sprintf("the service refused to register a client (HTTP %d%s): register one there with the redirect address %s, and give its client_id", resp.StatusCode, oauthCode(got.Error), redirect))
	}
	c := oauthClient{ID: got.ID, Secret: got.Secret, Method: got.Method, Redirect: redirect}
	switch {
	case c.Secret == "":
		c.Method = "none"
	case c.Method != "client_secret_basic" && c.Method != "client_secret_post" && c.Method != "none":
		c.Method = secretMethod(as)
	}
	return c, nil
}

// oauthCode is an authorization server's error code to show, or "" for one
// that isn't a plain code: its words are never shown.
func oauthCode(code string) string {
	if code == "" || len(code) > 64 || strings.Trim(code, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
		return ""
	}
	return ", " + code
}

func randomText() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// authorizeURL is the page a person signs in at.
func authorizeURL(as authServer, p pending) (string, error) {
	u, err := url.Parse(as.Authorize)
	if err != nil {
		return "", signInRefusal(SignInUnsupported, "the authorization server's sign-in page isn't a URL")
	}
	sum := sha256.Sum256([]byte(p.Verifier))
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", p.Client.ID)
	q.Set("redirect_uri", p.Redirect)
	q.Set("state", p.State)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	q.Set("resource", p.Resource)
	if len(p.Scopes) > 0 {
		q.Set("scope", strings.Join(p.Scopes, " "))
	}
	if slices.Contains(p.Scopes, "offline_access") {
		// OpenID Connect gives a refresh token only to a consent it asked for.
		q.Set("prompt", "consent")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// tokens is what a token endpoint gives.
type tokens struct {
	Access  string
	Refresh string
	Life    time.Duration
	Scopes  []string
}

// tokenError is a token endpoint's refusal, with its OAuth code. ended says
// it is final: the same request won't be answered later.
type tokenError struct {
	status int
	code   string
	ended  bool
}

func (e *tokenError) Error() string {
	return fmt.Sprintf("the authorization server refused (HTTP %d%s)", e.status, oauthCode(e.code))
}

// askToken sends a token or revocation request, authenticated as the client.
func askToken(ctx context.Context, client *http.Client, to string, c oauthClient, form url.Values) (*http.Response, error) {
	if c.Method == "none" || c.Method == "client_secret_post" || c.Method == "" {
		form.Set("client_id", c.ID)
	}
	if c.Method == "client_secret_post" {
		form.Set("client_secret", c.Secret)
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, to, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Accept", "application/json")
	if c.Method == "client_secret_basic" {
		r.SetBasicAuth(url.QueryEscape(c.ID), url.QueryEscape(c.Secret))
	}
	return client.Do(r)
}

// exchange sends a grant to the token endpoint. Any error that isn't a
// tokenError says nothing of the grant: it couldn't be sent, or wasn't
// answered.
func exchange(ctx context.Context, client *http.Client, s service, form url.Values) (tokens, error) {
	form.Set("resource", s.Resource)
	resp, err := askToken(ctx, client, s.TokenURL, s.Client, form)
	if err != nil {
		return tokens{}, err
	}
	defer resp.Body.Close()
	var got struct {
		Access  string      `json:"access_token"`
		Type    string      `json:"token_type"`
		Refresh string      `json:"refresh_token"`
		Expires json.Number `json:"expires_in"`
		Scope   string      `json:"scope"`
		Error   string      `json:"error"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata))
	if err != nil {
		return tokens{}, errors.New("the authorization server's answer broke off")
	}
	_ = json.Unmarshal(raw, &got)
	if resp.StatusCode != http.StatusOK || got.Access == "" || got.Error != "" {
		// Only an answer in OAuth's words is about the grant. A gateway's 403
		// or a rate limit isn't, and must not end a sign-in.
		final := got.Error != "" && resp.StatusCode/100 != 5 && resp.StatusCode != http.StatusTooManyRequests &&
			got.Error != "temporarily_unavailable" && got.Error != "server_error" && got.Error != "slow_down"
		return tokens{}, &tokenError{status: resp.StatusCode, code: got.Error, ended: final}
	}
	if got.Type != "" && !strings.EqualFold(got.Type, "bearer") {
		return tokens{}, &tokenError{status: resp.StatusCode, code: "unsupported_token_type", ended: true}
	}
	out := tokens{Access: got.Access, Refresh: got.Refresh, Scopes: strings.Fields(got.Scope)}
	if n, err := got.Expires.Float64(); err == nil && n > 0 && n < 1e9 {
		out.Life = time.Duration(n * float64(time.Second))
	}
	return out, nil
}

// revoke takes a sign-in back at a service that lets a client (RFC 7009).
func revoke(ctx context.Context, client *http.Client, s service, access, refresh string) {
	if s.RevokeURL == "" {
		return
	}
	for _, t := range []struct{ token, hint string }{{refresh, "refresh_token"}, {access, "access_token"}} {
		if t.token == "" {
			continue
		}
		if resp, err := askToken(ctx, client, s.RevokeURL, s.Client, url.Values{"token": {t.token}, "token_type_hint": {t.hint}}); err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxMetadata))
			_ = resp.Body.Close()
		}
	}
}
