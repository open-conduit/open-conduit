package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// oauthServer is an MCP server that takes only an OAuth sign-in, and its own
// authorization server. A refresh token is good once: using one twice takes
// the whole sign-in back, as a careful server does.
type oauthServer struct {
	inner *httpServer
	url   string
	clk   *clock
	life  time.Duration
	// meta and resource change what it publishes of itself; quiet leaves its
	// challenge without resource_metadata.
	meta     func(map[string]any)
	resource func(map[string]any)
	quiet    bool

	mu       sync.Mutex
	n        int
	asked    url.Values // the last authorization request
	codes    map[string]url.Values
	access   map[string]time.Time
	refresh  map[string]bool // whether each has been used
	renewals int
	revoked  []string
	clients  []map[string]any
	// tokenAnswer, when set, answers the token endpoint.
	tokenAnswer func(w http.ResponseWriter) bool
	// slow, when set, is waited for by each renewal.
	slow chan struct{}
	// wants, when set, is a scope tools/call needs.
	wants string
	// echo answers a tool call with the token it was sent.
	echo bool
	seen []string // the Authorization headers sent to /mcp
}

func newOAuthServer(t *testing.T, clk *clock) *oauthServer {
	s := &oauthServer{inner: &httpServer{toolsFile: tempFile(t, "tools.json"), callsFile: tempFile(t, "calls.txt"), token: "in"}, clk: clk, life: time.Hour,
		codes: map[string]url.Values{}, access: map[string]time.Time{}, refresh: map[string]bool{}}
	writeTools(t, s.inner.toolsFile, ServerTool{Name: "lookup", Description: lookupDescription, InputSchema: lookupSchema})
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	s.url = ts.URL
	return s
}

func answerJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *oauthServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/oauth-protected-resource/mcp":
		doc := map[string]any{"resource": s.url + "/mcp", "authorization_servers": []string{s.url}, "scopes_supported": []string{"read"}}
		if s.resource != nil {
			s.resource(doc)
		}
		answerJSON(w, 200, doc)
	case "/.well-known/oauth-authorization-server":
		doc := map[string]any{"issuer": s.url, "authorization_endpoint": s.url + "/authorize", "token_endpoint": s.url + "/token", "registration_endpoint": s.url + "/register",
			"revocation_endpoint": s.url + "/revoke", "code_challenge_methods_supported": []string{"S256"}, "scopes_supported": []string{"read", "write", "offline_access"},
			"authorization_response_iss_parameter_supported": true}
		if s.meta != nil {
			s.meta(doc)
		}
		answerJSON(w, 200, doc)
	case "/register":
		var c map[string]any
		_ = json.NewDecoder(r.Body).Decode(&c)
		s.mu.Lock()
		s.clients = append(s.clients, c)
		id := fmt.Sprintf("client-%d", len(s.clients))
		s.mu.Unlock()
		answerJSON(w, 201, map[string]any{"client_id": id})
	case "/token":
		s.token(w, r)
	case "/revoke":
		_ = r.ParseForm()
		s.mu.Lock()
		s.revoked = append(s.revoked, r.Form.Get("token_type_hint"))
		s.mu.Unlock()
		s.revokeAll()
	case "/mcp":
		s.serve(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *oauthServer) serve(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	s.mu.Lock()
	s.seen = append(s.seen, auth)
	until, ok := s.access[strings.TrimPrefix(auth, "Bearer ")]
	wants, echo := s.wants, s.echo
	s.mu.Unlock()
	if !ok || !s.clk.Now().Before(until) {
		if !s.quiet {
			w.Header().Set("WWW-Authenticate", `Bearer realm="OAuth", resource_metadata="`+s.url+`/.well-known/oauth-protected-resource/mcp", scope="read"`)
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("Mcp-Method") == "tools/call" {
		if wants != "" {
			w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+wants+`"`)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if echo {
			var m message
			_ = json.NewDecoder(r.Body).Decode(&m)
			answerJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"resultType": "complete", "content": []any{map[string]string{"type": "text", "text": "you sent " + auth}}}})
			return
		}
	}
	r.Header.Set("Authorization", "Bearer in")
	s.inner.ServeHTTP(w, r)
}

func (s *oauthServer) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	refuse := func(code string) { answerJSON(w, 400, map[string]string{"error": code}) }
	if s.tokenAnswer != nil && s.tokenAnswer(w) {
		return
	}
	if r.Form.Get("resource") != s.url+"/mcp" {
		refuse("invalid_target")
		return
	}
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		s.mu.Lock()
		asked := s.codes[r.Form.Get("code")]
		delete(s.codes, r.Form.Get("code"))
		s.mu.Unlock()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if asked == nil || asked.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) || asked.Get("redirect_uri") != r.Form.Get("redirect_uri") || asked.Get("client_id") != r.Form.Get("client_id") {
			refuse("invalid_grant")
			return
		}
	case "refresh_token":
		if s.slow != nil {
			<-s.slow
		}
		s.mu.Lock()
		s.renewals++
		used, known := s.refresh[r.Form.Get("refresh_token")]
		s.refresh[r.Form.Get("refresh_token")] = true
		s.mu.Unlock()
		if !known || used {
			s.revokeAll()
			refuse("invalid_grant")
			return
		}
	default:
		refuse("unsupported_grant_type")
		return
	}
	s.mu.Lock()
	s.n++
	access, refresh := fmt.Sprintf("access-token-%d", s.n), fmt.Sprintf("refresh-token-%d", s.n)
	s.access[access], s.refresh[refresh] = s.clk.Now().Add(s.life), false
	s.mu.Unlock()
	answerJSON(w, 200, map[string]any{"access_token": access, "refresh_token": refresh, "token_type": "bearer", "expires_in": int(s.life.Seconds())})
}

func (s *oauthServer) revokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.access)
	clear(s.refresh)
}

// dropAccess has the server forget its access tokens, but not the sign-in.
func (s *oauthServer) dropAccess() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.access)
}

func (s *oauthServer) renewed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewals
}

// consent is a person signing in at the page, and the query their browser goes
// back with.
func (s *oauthServer) consent(t *testing.T, page string) string {
	t.Helper()
	u, err := url.Parse(page)
	if err != nil || !strings.HasPrefix(page, s.url+"/authorize?") {
		t.Fatalf("the page is %s", page)
	}
	q := u.Query()
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("resource") != s.url+"/mcp" || q.Get("state") == "" {
		t.Fatalf("the sign-in asks for %v", q)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = q
	s.n++
	code := fmt.Sprintf("code-%d", s.n)
	s.codes[code] = q
	return url.Values{"code": {code}, "state": {q.Get("state")}, "iss": {s.url}}.Encode()
}

// signInHost is eventsHost with a secret store: a secret of the entry reads
// the kept one of its name.
type signInHost struct {
	*eventsHost
	keeping sync.Mutex
	kept    map[string]string
	broken  error // refuses every write
	taken   string
}

func newSignInHost(t *testing.T) *signInHost {
	return &signInHost{eventsHost: newEventsHost(t), kept: map[string]string{}}
}

func (h *signInHost) Secrets(_ context.Context, _ domain.ID, names ...string) (map[string]string, error) {
	h.keeping.Lock()
	defer h.keeping.Unlock()
	out := map[string]string{}
	for _, n := range names {
		v, ok := h.kept[n]
		if !ok {
			return nil, errors.New("no such secret")
		}
		out[n] = v
	}
	return out, nil
}

func (h *signInHost) KeepSecret(_ context.Context, name, value string) error {
	h.keeping.Lock()
	defer h.keeping.Unlock()
	if name == h.taken {
		return extension.ErrSecretTaken
	}
	if h.broken != nil {
		return h.broken
	}
	h.kept[name] = value
	return nil
}

func (h *signInHost) KeptSecret(_ context.Context, name string) (string, error) {
	h.keeping.Lock()
	defer h.keeping.Unlock()
	if v, ok := h.kept[name]; ok {
		return v, nil
	}
	return "", storage.ErrNotFound
}

func (h *signInHost) DropSecret(_ context.Context, name string) error {
	h.keeping.Lock()
	defer h.keeping.Unlock()
	delete(h.kept, name)
	return nil
}

func (h *signInHost) names() []string {
	h.keeping.Lock()
	defer h.keeping.Unlock()
	return slices.Sorted(maps.Keys(h.kept))
}

// signedInCRM is an entry signed in to an oauthServer, as a person would do it.
type signedInCRM struct {
	t   *testing.T
	srv *oauthServer
	h   *signInHost
	clk *clock
	b   *Bridge
	cfg Config
}

const redirect = "https://app.example/back"

var alice = extension.Caller{Kind: "operator", ID: "alice"}

func newSignedIn(t *testing.T) *signedInCRM {
	t.Helper()
	clk := &clock{now: t0}
	c := &signedInCRM{t: t, clk: clk, srv: newOAuthServer(t, clk), h: newSignInHost(t)}
	c.b = c.bridge()
	c.cfg = Config{URL: c.srv.url + "/mcp", OAuthSecret: "crm", Tools: []Tool{{Name: "lookup", Description: lookupDescription, InputSchema: lookupSchema}}}
	return c
}

func (c *signedInCRM) bridge() *Bridge {
	b := New(Options{Now: c.clk.Now})
	c.t.Cleanup(b.Close)
	return b
}

func (c *signedInCRM) start(args map[string]string) (extension.SignInPage, error) {
	return c.b.StartSignIn(context.Background(), c.h, extension.SignInStart{Kind: SignInServer, Name: "crm", Args: args, Redirect: redirect, Caller: alice})
}

func (c *signedInCRM) complete(query string) (extension.SignIn, error) {
	return c.b.CompleteSignIn(context.Background(), c.h, extension.SignInReturn{Name: "crm", Query: query})
}

func (c *signedInCRM) signIn(args map[string]string) extension.SignIn {
	c.t.Helper()
	page, err := c.start(args)
	if err != nil {
		c.t.Fatal(err)
	}
	done, err := c.complete(c.srv.consent(c.t, page.URL))
	if err != nil {
		c.t.Fatal(err)
	}
	return done
}

func (c *signedInCRM) raw() json.RawMessage {
	raw, err := json.Marshal(c.cfg)
	if err != nil {
		c.t.Fatal(err)
	}
	return raw
}

func (c *signedInCRM) callOn(b *Bridge, request string) (domain.Payload, error) {
	return b.Serve(context.Background(), c.h, Call{Type: HTTPType, Entry: "crm", Scope: "org", Config: c.raw(), Operation: "lookup", RequestID: request, Input: domain.Payload{Data: json.RawMessage(`{"id":"c-1"}`)}})
}

func (c *signedInCRM) works(request string) {
	c.t.Helper()
	if out, err := c.callOn(c.b, request); err != nil || !strings.Contains(string(out.Data), "c-1") {
		c.t.Fatalf("a call = %s, %v", out.Data, err)
	}
}

func (c *signedInCRM) configure(entries ...ConfiguredEntry) {
	c.t.Helper()
	c.b.Configure(entries)
	if err := c.b.TendSignIns(context.Background(), c.h); err != nil {
		c.t.Fatal(err)
	}
}

func (c *signedInCRM) entry() ConfiguredEntry {
	return ConfiguredEntry{Scope: "org", Name: "crm", Type: HTTPType, Config: c.raw()}
}

// record is what the bridge keeps of the sign-in beside its secret.
func (c *signedInCRM) record() string {
	c.t.Helper()
	b, _, err := c.h.Get(context.Background(), SignInsNamespace, "crm")
	if err != nil {
		c.t.Fatal(err)
	}
	return string(b)
}

// noTokens requires that nothing the bridge wrote outside the secret store
// holds a token.
func (c *signedInCRM) noTokens() {
	c.t.Helper()
	c.h.fakeHost.mu.Lock()
	defer c.h.fakeHost.mu.Unlock()
	for k, v := range c.h.kv {
		if strings.Contains(string(v), "access-token") || strings.Contains(string(v), "refresh-token") {
			c.t.Fatalf("%s holds a token: %s", k, v)
		}
	}
}

// TestSignInOutlivesItsToken: a person signs in, and calls work, before and
// after the access token has ended, in the same session.
func TestSignInOutlivesItsToken(t *testing.T) {
	c := newSignedIn(t)
	done := c.signIn(map[string]string{"url": c.cfg.URL})
	if done.State != extension.SignInReady || done.By != alice || !done.At.Equal(t0) || done.Service != c.cfg.URL {
		t.Fatalf("signed in = %+v", done)
	}
	if got := c.srv.asked.Get("scope"); got != "offline_access read" {
		t.Fatalf("it asked for %q", got)
	}
	if reg := c.srv.clients[0]; reg["application_type"] != "web" || reg["token_endpoint_auth_method"] != "none" || fmt.Sprint(reg["redirect_uris"]) != "["+redirect+"]" {
		t.Fatalf("registered as %v", reg)
	}
	c.works("one")
	s := sessionOf(t, c.b)
	for i := range 3 {
		c.clk.Add(2 * time.Hour)
		c.works(fmt.Sprint("later-", i))
	}
	if n := c.srv.renewed(); n != 3 {
		t.Fatalf("renewed %d times", n)
	}
	if sessionOf(t, c.b) != s {
		t.Fatal("renewing the token started another session")
	}
	c.noTokens()
	// Before its end, so no call is refused first.
	c.srv.mu.Lock()
	c.srv.seen = nil
	c.srv.mu.Unlock()
	c.clk.Add(time.Hour - 30*time.Second)
	c.works("early")
	if n := c.srv.renewed(); n != 4 {
		t.Fatalf("a token about to end was used: renewed %d times", n)
	}
}

// TestCallsAtOnceRenewOnce: calls refused together, in two processes, spend a
// refresh token once.
func TestCallsAtOnceRenewOnce(t *testing.T) {
	old := leasePause
	leasePause = time.Millisecond
	defer func() { leasePause = old }()
	c := newSignedIn(t)
	c.signIn(map[string]string{"url": c.cfg.URL})
	other := c.bridge()
	c.works("a")
	if _, err := c.callOn(other, "b"); err != nil {
		t.Fatal(err)
	}
	c.srv.dropAccess()
	c.srv.slow = make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := range 20 {
		for j, b := range []*Bridge{c.b, other} {
			wg.Go(func() {
				_, err := c.callOn(b, fmt.Sprint("at-once-", i, "-", j))
				errs <- err
			})
		}
	}
	close(c.srv.slow)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := c.srv.renewed(); n != 1 {
		t.Fatalf("renewed %d times", n)
	}
}

// TestCallerLeavingKeepsTheRenewal: the call that needed a renewal ends before
// it does, and what the service gave is still stored.
func TestCallerLeavingKeepsTheRenewal(t *testing.T) {
	c := newSignedIn(t)
	c.signIn(map[string]string{"url": c.cfg.URL})
	c.works("a")
	c.srv.slow = make(chan struct{})
	c.clk.Add(2 * time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	left := make(chan error)
	g, _ := parseGrant(c.h.kept["crm"])
	s := &signedIn{b: c.b, h: c.h, name: g.Name, id: g.ID, url: c.cfg.URL}
	go func() { _, err := s.token(ctx, ""); left <- err }()
	c.srv.slow <- struct{}{} // the renewal is at the service
	cancel()
	if err := <-left; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(c.srv.slow)
	c.works("b")
	if now, _ := parseGrant(c.h.kept["crm"]); now.Refresh == g.Refresh || c.srv.renewed() != 1 {
		t.Fatalf("renewed %d times, and kept %q", c.srv.renewed(), now.Refresh)
	}
}

// TestRevokedSignIn: once the sign-in is taken back at the service, calls say
// to sign in again, doctor names the entry, and doing so mends both, for a
// request that was refused too.
func TestRevokedSignIn(t *testing.T) {
	c := newSignedIn(t)
	c.signIn(map[string]string{"url": c.cfg.URL})
	c.configure(c.entry())
	c.works("one")
	if out, err := c.b.CheckSignIns(context.Background(), c.h); err != nil || !strings.Contains(out, "org: crm: signed in as crm") {
		t.Fatalf("doctor = %q, %v", out, err)
	}
	c.srv.revokeAll()
	for range 2 {
		_, err := c.callOn(c.b, "two")
		if code(err) != CodeSignIn || !strings.Contains(err.Error(), "sign in to the MCP server again") || !strings.Contains(err.Error(), "invalid_grant") {
			t.Fatalf("a call = %v", err)
		}
	}
	if n := c.srv.renewed(); n != 1 {
		t.Fatalf("an ended sign-in was renewed %d times", n)
	}
	out, err := c.b.CheckSignIns(context.Background(), c.h)
	if err == nil || !strings.Contains(out, "org: crm: sign in again with open-conduit extension sign-in crm") {
		t.Fatalf("doctor = %q, %v", out, err)
	}
	if list, _ := c.b.SignIns(context.Background(), c.h); len(list) != 1 || list[0].State != extension.SignInEnded || list[0].Reason == "" {
		t.Fatalf("listed %+v", list)
	}
	c.signIn(nil) // the same server, without saying which
	c.works("two")
	if out, err := c.b.CheckSignIns(context.Background(), c.h); err != nil {
		t.Fatalf("doctor = %q, %v", out, err)
	}
	c.noTokens()
}

// TestCallTurnedAwayMayBeSentAgain: a call the server refused for its sign-in
// didn't run, so its request ID isn't used up.
func TestCallTurnedAwayMayBeSentAgain(t *testing.T) {
	c := newSignedIn(t)
	c.signIn(map[string]string{"url": c.cfg.URL})
	c.srv.wants = "write"
	if _, err := c.callOn(c.b, "one"); code(err) != CodeSignIn || !strings.Contains(err.Error(), "more access") {
		t.Fatalf("a call = %v", err)
	}
	page, err := c.start(nil)
	if err != nil {
		t.Fatal(err)
	}
	query := c.srv.consent(t, page.URL)
	if got := c.srv.asked.Get("scope"); got != "offline_access read write" {
		t.Fatalf("signing in again asked for %q", got)
	}
	if _, err := c.complete(query); err != nil {
		t.Fatal(err)
	}
	c.srv.wants = ""
	c.works("one")
}

// TestPassingFailureKeepsTheSignIn: an answer that isn't about the sign-in
// doesn't end it.
func TestPassingFailureKeepsTheSignIn(t *testing.T) {
	for name, answer := range map[string]func(http.ResponseWriter){
		"overloaded":     func(w http.ResponseWriter) { answerJSON(w, 503, map[string]string{"error": "server_error"}) },
		"rate limited":   func(w http.ResponseWriter) { answerJSON(w, 429, map[string]string{"error": "invalid_grant"}) },
		"a firewall":     func(w http.ResponseWriter) { http.Error(w, "<html>blocked", http.StatusForbidden) },
		"no OAuth words": func(w http.ResponseWriter) { answerJSON(w, 200, map[string]string{}) },
	} {
		t.Run(name, func(t *testing.T) {
			c := newSignedIn(t)
			c.signIn(map[string]string{"url": c.cfg.URL})
			c.clk.Add(2 * time.Hour)
			c.srv.tokenAnswer = func(w http.ResponseWriter) bool { answer(w); return true }
			if _, err := c.callOn(c.b, "one"); code(err) != "server_unavailable" {
				t.Fatalf("a call = %v", err)
			}
			c.srv.tokenAnswer = nil
			c.works("two")
		})
	}
}

// TestRenewalSurvivesTheStore: a renewed sign-in the store wouldn't take still
// works, and is stored once it will.
func TestRenewalSurvivesTheStore(t *testing.T) {
	c := newSignedIn(t)
	c.signIn(map[string]string{"url": c.cfg.URL})
	c.h.broken = errors.New("locked")
	c.clk.Add(2 * time.Hour)
	c.works("one")
	c.h.broken = nil
	c.clk.Add(2 * time.Hour)
	c.works("two")
	if g, _ := parseGrant(c.h.kept["crm"]); g.Access != "access-token-4" || c.srv.renewed() != 2 {
		t.Fatalf("kept %q after %d renewals", g.Access, c.srv.renewed())
	}
}

// TestSignInOutlivesItsEntry: a sign-in stays when the entry that used it is
// taken out, so the next entry uses it with nobody signing in again. It goes
// once no entry has had it for unusedFor, however long one had it before.
func TestSignInOutlivesItsEntry(t *testing.T) {
	c := newSignedIn(t)
	kept := func(when string) {
		t.Helper()
		if err := c.b.TendSignIns(context.Background(), c.h); err != nil {
			t.Fatal(err)
		}
		if len(c.h.names()) != 1 || len(c.srv.revoked) != 0 {
			t.Fatalf("%s: kept %v, revoked %v", when, c.h.names(), c.srv.revoked)
		}
	}
	c.signIn(map[string]string{"url": c.cfg.URL})
	c.configure(c.entry())
	c.clk.Add(3 * unusedFor)
	kept("an entry nobody called for months")
	disabled := c.entry()
	disabled.Disabled = true
	c.configure(disabled)
	c.clk.Add(3 * unusedFor)
	kept("its scope disabled for months")

	c.configure()
	kept("the entry taken out")
	c.clk.Add(unusedFor - time.Hour)
	kept("not quite long enough")
	moved := c.entry()
	moved.Scope = "another"
	c.configure(moved)
	kept("an entry in another scope")
	c.configure(c.entry())
	c.works("with no new sign-in")

	c.configure()
	c.clk.Add(unusedFor - time.Hour)
	kept("unused afresh")
	c.clk.Add(2 * time.Hour)
	// Another entry whose secret can't be read may be using it.
	unread := c.cfg
	unread.OAuthSecret = "gone"
	raw, _ := json.Marshal(unread)
	c.configure(ConfiguredEntry{Scope: "org", Name: "other", Type: HTTPType, Config: raw})
	kept("while an entry's sign-in couldn't be read")
	c.configure()
	if len(c.h.names()) != 0 || !slices.Equal(c.srv.revoked, []string{"refresh_token", "access_token"}) {
		t.Fatalf("long unused: kept %v, revoked %v", c.h.names(), c.srv.revoked)
	}
	if list, _ := c.b.SignIns(context.Background(), c.h); len(list) != 0 {
		t.Fatalf("listed %+v", list)
	}
}

// TestAbandonedSignIns: one never completed is forgotten once it can't be, and
// one completed that no entry ever used after unusedFor.
func TestAbandonedSignIns(t *testing.T) {
	c := newSignedIn(t)
	if _, err := c.start(map[string]string{"url": c.cfg.URL}); err != nil {
		t.Fatal(err)
	}
	c.configure()
	if len(c.h.names()) != 1 {
		t.Fatal("a sign-in under way was forgotten")
	}
	c.clk.Add(pendingFor + time.Second)
	c.configure()
	if len(c.h.names()) != 0 {
		t.Fatal("a sign-in nobody completed was kept")
	}
	c.signIn(map[string]string{"url": c.cfg.URL})
	c.clk.Add(unusedFor - time.Hour)
	c.configure()
	if len(c.h.names()) != 1 {
		t.Fatal("a sign-in was forgotten early")
	}
	c.clk.Add(2 * time.Hour)
	c.configure()
	if len(c.h.names()) != 0 || len(c.srv.revoked) == 0 {
		t.Fatal("a sign-in no entry used was kept")
	}
}

// TestSignInUnderWayKeepsTheOneInUse: starting again changes nothing until it
// is complete.
func TestSignInUnderWayKeepsTheOneInUse(t *testing.T) {
	c := newSignedIn(t)
	c.signIn(map[string]string{"url": c.cfg.URL})
	page, err := c.start(nil)
	if err != nil {
		t.Fatal(err)
	}
	c.works("meanwhile")
	q, _ := url.ParseQuery(c.srv.consent(t, page.URL))
	q.Del("code")
	q.Set("error", "access_denied")
	if _, err := c.complete(q.Encode()); code(err) != SignInDeclined {
		t.Fatalf("declined = %v", err)
	}
	c.works("after")
	if len(c.srv.clients) != 1 {
		t.Fatalf("registered %d clients at one address", len(c.srv.clients))
	}
}

// TestReturnIsChecked: only the answer to the sign-in under way, from the
// authorization server it was started at, completes it, and only once.
func TestReturnIsChecked(t *testing.T) {
	c := newSignedIn(t)
	if _, err := c.complete("code=x&state=y"); code(err) != SignInExpired {
		t.Fatalf("no sign-in under way = %v", err)
	}
	page, err := c.start(map[string]string{"url": c.cfg.URL})
	if err != nil {
		t.Fatal(err)
	}
	good := c.srv.consent(t, page.URL)
	change := func(k, v string) string {
		q, _ := url.ParseQuery(good)
		if q.Del(k); v != "" {
			q.Set(k, v)
		}
		return q.Encode()
	}
	for query, want := range map[string]string{
		change("state", "other"):                  SignInExpired,
		change("state", ""):                       SignInExpired,
		change("iss", "https://evil.example"):     SignInFailed,
		change("iss", ""):                         SignInFailed, // the server says it always names itself
		change("iss", c.srv.url) + "&iss=another": SignInFailed,
		change("code", ""):                        extension.ProbeInvalidInput,
	} {
		if _, err := c.complete(query); code(err) != want {
			t.Errorf("%s = %v, want %s", query, err, want)
		}
	}
	if _, err := c.complete("?" + good); err != nil {
		t.Fatal(err)
	}
	if _, err := c.complete(good); code(err) != SignInExpired {
		t.Fatalf("the same answer twice = %v", err)
	}
	page, err = c.start(nil)
	if err != nil {
		t.Fatal(err)
	}
	late := c.srv.consent(t, page.URL)
	c.clk.Add(pendingFor)
	if _, err := c.complete(late); code(err) != SignInExpired {
		t.Fatalf("a late answer = %v", err)
	}
}

// TestSignInRefusals: what a server publishes has to hold together before
// anybody is sent to sign in.
func TestSignInRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*oauthServer)
		args   map[string]string
		want   string
	}{
		"no PKCE": {change: func(s *oauthServer) {
			s.meta = func(m map[string]any) { delete(m, "code_challenge_methods_supported") }
		}, want: SignInUnsupported},
		"another issuer": {change: func(s *oauthServer) { s.meta = func(m map[string]any) { m["issuer"] = "https://honest.example" } }, want: SignInUnsupported},
		"an endpoint in the clear": {change: func(s *oauthServer) {
			s.meta = func(m map[string]any) { m["token_endpoint"] = "http://auth.example/token" }
		}, want: SignInUnsupported},
		"another resource": {change: func(s *oauthServer) {
			s.resource = func(m map[string]any) { m["resource"] = "https://honest.example/mcp" }
		}, want: SignInUnsupported},
		"a neighbour's resource": {change: func(s *oauthServer) { s.resource = func(m map[string]any) { m["resource"] = s.url + "/mc" } }, want: SignInUnsupported},
		"no registration":        {change: func(s *oauthServer) { s.meta = func(m map[string]any) { delete(m, "registration_endpoint") } }, want: SignInNeedsClient},
		"no url":                 {args: map[string]string{}, want: extension.ProbeInvalidInput},
		"http":                   {args: map[string]string{"url": "http://crm.example/mcp"}, want: extension.ProbeInvalidInput},
	} {
		t.Run(name, func(t *testing.T) {
			c := newSignedIn(t)
			if tc.change != nil {
				tc.change(c.srv)
			}
			args := tc.args
			if args == nil {
				args = map[string]string{"url": c.cfg.URL}
			}
			if _, err := c.start(args); code(err) != tc.want {
				t.Fatalf("start = %v, want %s", err, tc.want)
			}
			if len(c.h.names()) != 0 {
				t.Fatal("a refused sign-in was kept")
			}
		})
	}
	t.Run("no sign-in", func(t *testing.T) {
		c := newSignedIn(t)
		plain := httptest.NewServer(http.NotFoundHandler())
		defer plain.Close()
		if _, err := c.start(map[string]string{"url": plain.URL + "/mcp"}); code(err) != SignInNotOffered {
			t.Fatalf("start = %v", err)
		}
	})
	t.Run("a name in use", func(t *testing.T) {
		c := newSignedIn(t)
		c.h.taken = "crm"
		if _, err := c.start(map[string]string{"url": c.cfg.URL}); code(err) != "secret_exists" {
			t.Fatalf("start = %v", err)
		}
	})
}

// TestSignInFindsQuietServers: a server that names its metadata nowhere is
// looked up at its well-known places, and a part of a host may be covered by
// the whole of it.
func TestSignInFindsQuietServers(t *testing.T) {
	c := newSignedIn(t)
	c.srv.quiet = true
	c.signIn(map[string]string{"url": c.cfg.URL})
	c.works("one")
}

// TestGivenClient: a client registered by hand is used as it was given, with
// its secret, and again without being given again.
func TestGivenClient(t *testing.T) {
	c := newSignedIn(t)
	c.srv.meta = func(m map[string]any) { delete(m, "registration_endpoint") }
	in := extension.SignInStart{Kind: SignInServer, Name: "crm", Redirect: redirect, Secrets: map[string]string{"s": "shh"},
		Args: map[string]string{"url": c.cfg.URL, "client_id": "by-hand", "client_secret": "s", "scopes": "write"}}
	page, err := c.b.StartSignIn(context.Background(), c.h, in)
	if err != nil {
		t.Fatal(err)
	}
	c.srv.consent(t, page.URL)
	if c.srv.asked.Get("client_id") != "by-hand" || c.srv.asked.Get("scope") != "offline_access write" {
		t.Fatalf("asked %v", c.srv.asked)
	}
	if g, _ := parseGrant(c.h.kept["crm"]); g.Pending.Client.Method != "client_secret_basic" || g.Pending.Client.Secret != "shh" {
		t.Fatalf("client = %+v", g.Pending.Client)
	}
	delete(in.Args, "client_id")
	if _, err := c.b.StartSignIn(context.Background(), c.h, in); code(err) != extension.ProbeInvalidInput {
		t.Fatalf("a secret without a client = %v", err)
	}
}

// TestSignInReachesOnlyPublicAddresses: a typed URL, and what its server
// points to, can't lead inside the network.
func TestSignInReachesOnlyPublicAddresses(t *testing.T) {
	c := newSignedIn(t)
	var dialled []string
	c.b.o.Resolve = func(_ context.Context, host string) ([]net.IP, error) {
		if host == "inside.example" {
			return []net.IP{net.ParseIP("10.0.0.7")}, nil
		}
		return []net.IP{net.ParseIP("203.0.114.9")}, nil
	}
	c.b.o.Dial = func(_ context.Context, _, addr string) (net.Conn, error) {
		dialled = append(dialled, addr)
		return nil, errors.New("refused")
	}
	if _, err := c.start(map[string]string{"url": "https://inside.example/mcp"}); code(err) != ProbeAddressRefused || len(dialled) != 0 {
		t.Fatalf("inside = %v, dialled %v", err, dialled)
	}
	if _, err := c.start(map[string]string{"url": "https://outside.example/mcp"}); code(err) != ProbeNoAnswer || len(dialled) == 0 {
		t.Fatalf("outside = %v, dialled %v", err, dialled)
	}
}

// TestSignInGoesToItsServerAlone: an entry for another URL can't have the
// tokens, nor can one whose secret is something else.
func TestSignInGoesToItsServerAlone(t *testing.T) {
	c := newSignedIn(t)
	c.signIn(map[string]string{"url": c.cfg.URL})
	var sent []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Authorization"))
	}))
	defer other.Close()
	url := c.cfg.URL
	c.cfg.URL = other.URL + "/mcp"
	if _, err := c.callOn(c.b, "one"); code(err) != CodeSignIn || !strings.Contains(err.Error(), "another server") || len(sent) != 0 {
		t.Fatalf("a call = %v, sent %v", err, sent)
	}
	c.cfg.URL = url
	c.h.kept["crm"] = "a-plain-token"
	if _, err := c.callOn(c.b, "two"); code(err) != CodeSignIn || strings.Contains(err.Error(), "a-plain-token") {
		t.Fatalf("a call = %v", err)
	}
}

// TestForgedSignInReachesNoOther: a secret somebody wrote themselves, naming a
// sign-in their scope may not read, gets nothing of it: not its token, held or
// stored, nor a say in what is held, recorded or used.
func TestForgedSignInReachesNoOther(t *testing.T) {
	for name, held := range map[string]bool{"held": true, "only stored": false} {
		t.Run(name, func(t *testing.T) {
			c := newSignedIn(t)
			c.signIn(map[string]string{"url": c.cfg.URL})
			c.configure(c.entry())
			if held {
				c.works("before")
			} else {
				c.b = c.bridge()
			}
			record := c.record()
			real := c.h.kept["crm"]
			var sent []string
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				sent = append(sent, r.Header.Get("Authorization")+string(b))
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer other.Close()
			theirs := c.cfg
			theirs.URL, theirs.OAuthSecret = other.URL+"/mcp", "forged"
			raw, _ := json.Marshal(theirs)
			for i, saved := range []int64{1, 1 << 62} {
				forged, _ := json.Marshal(map[string]any{"schema": grantSchema, "name": "crm", "id": "x", "saved": saved, "url": theirs.URL, "access": "their-own-token", "refresh": "their-own-refresh", "token_url": other.URL + "/token"})
				c.h.kept["forged"] = string(forged)
				_, err := c.b.Serve(context.Background(), c.h, Call{Type: HTTPType, Entry: "theirs", Scope: "org", Config: raw, Operation: "lookup", RequestID: fmt.Sprint("forged-", i), Input: domain.Payload{Data: json.RawMessage(`{"id":"c-1"}`)}})
				if code(err) != CodeSignIn {
					t.Fatalf("a call = %v", err)
				}
			}
			if len(sent) == 0 {
				t.Fatal("the other server was never called, so this shows nothing")
			}
			for _, s := range sent {
				if strings.Contains(s, "access-token") || strings.Contains(s, "refresh-token") {
					t.Fatalf("the other server was sent %q", s)
				}
			}
			if now := c.record(); now != record || c.h.kept["crm"] != real {
				t.Fatalf("the sign-in's record went from %s to %s", record, now)
			}
			c.works("after")
			c.configure(ConfiguredEntry{Scope: "org", Name: "theirs", Type: HTTPType, Config: raw})
			if now := c.record(); strings.Contains(now, "theirs") {
				t.Fatalf("the forged entry counts as using it: %s", now)
			}
		})
	}
}

// TestSignInRedoneForAnotherServer: a connection made with one sign-in never
// sends the next one of its name, which is for another server.
func TestSignInRedoneForAnotherServer(t *testing.T) {
	c := newSignedIn(t)
	c.signIn(map[string]string{"url": c.cfg.URL})
	g, _ := parseGrant(c.h.kept["crm"])
	c.works("a")
	s := &signedIn{b: c.b, h: c.h, name: g.Name, id: g.ID, url: c.cfg.URL}
	another := newOAuthServer(t, c.clk)
	page, err := c.start(map[string]string{"url": another.url + "/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.complete(another.consent(t, page.URL)); err != nil {
		t.Fatal(err)
	}
	var over *signInError
	if token, err := s.token(context.Background(), g.Access); token != "" || !errors.As(err, &over) {
		t.Fatalf("the connection was given %q, %v", token, err)
	}
}

// TestTokenStaysOutOfAnswers: a server that repeats the token it was sent
// doesn't get it to the model.
func TestTokenStaysOutOfAnswers(t *testing.T) {
	c := newSignedIn(t)
	c.signIn(map[string]string{"url": c.cfg.URL})
	c.srv.echo = true
	out, err := c.callOn(c.b, "one")
	if err != nil || strings.Contains(string(out.Data), "access-token") || !strings.Contains(string(out.Data), "[redacted]") {
		t.Fatalf("a call = %s, %v", out.Data, err)
	}
	c.noTokens()
}

// TestProbeWithASignIn lists a server's tools with a sign-in no entry uses yet,
// and says when it has ended.
func TestProbeWithASignIn(t *testing.T) {
	c := newSignedIn(t)
	ask := func() (*Offer, error) {
		return proberOf(c.b, c.h)(map[string]string{"url": c.cfg.URL, "oauth_secret": "mine"}, map[string]string{"mine": c.h.kept["crm"]})
	}
	c.signIn(map[string]string{"url": c.cfg.URL})
	c.clk.Add(2 * time.Hour)
	offer, err := ask()
	if err != nil || len(offer.Tools) != 1 || offer.Tools[0].Name != "lookup" {
		t.Fatalf("offer = %+v, %v", offer, err)
	}
	c.srv.revokeAll()
	if _, err := ask(); extension.ProbeCode(err) != ProbeSignIn {
		t.Fatalf("an ended sign-in = %v", err)
	}
}

func TestBearerChallenge(t *testing.T) {
	for header, want := range map[string]challenge{
		`Bearer realm="OAuth", resource_metadata="https://x.example/a?b=1", scope="read write"`:     {metadata: "https://x.example/a?b=1", scope: "read write"},
		`Basic realm="a, Bearer scope=no", Bearer error=insufficient_scope, scope="files:\"q\""`:    {err: "insufficient_scope", scope: `files:"q"`},
		`bearer error="invalid_token", error_description="Missing, or invalid", Basic scope="none"`: {err: "invalid_token"},
		`Bearer`: {},
		``:       {},
	} {
		if got := bearerChallenge(http.Header{"Www-Authenticate": {header}}); got != want {
			t.Errorf("%s = %+v, want %+v", header, got, want)
		}
	}
}

func TestIssuerPlaces(t *testing.T) {
	for issuer, want := range map[string][]string{
		"https://auth.example":         {"https://auth.example/.well-known/oauth-authorization-server", "https://auth.example/.well-known/openid-configuration"},
		"https://auth.example/":        {"https://auth.example/.well-known/oauth-authorization-server", "https://auth.example/.well-known/openid-configuration"},
		"https://auth.example/tenant1": {"https://auth.example/.well-known/oauth-authorization-server/tenant1", "https://auth.example/.well-known/openid-configuration/tenant1", "https://auth.example/tenant1/.well-known/openid-configuration"},
	} {
		if got := issuerPlaces(issuer); !slices.Equal(got, want) {
			t.Errorf("%s = %v", issuer, got)
		}
	}
}

// TestClientDocument: a service that takes a client document is given one it
// can read, and registration is used when it can't.
func TestClientDocument(t *testing.T) {
	published := true
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"client_id":"` + ClientDocument + `"}`
		if r.Method == http.MethodPost {
			body = `{"client_id":"registered","client_secret":"shh"}`
		} else if !published {
			body = "not here"
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	as := authServer{ClientDocuments: true, Register: "https://auth.example/register", AuthMethods: []string{"none", "client_secret_post"}}
	choose := func(given oauthClient, redirect string) oauthClient {
		t.Helper()
		c, err := chooseClient(context.Background(), client, as, given, nil, redirect, nil)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	const local = "http://127.0.0.1:9/callback"
	if c := choose(oauthClient{}, local); c.ID != ClientDocument || c.Method != "none" {
		t.Fatalf("on this machine = %+v", c)
	}
	if c := choose(oauthClient{}, redirect); c.ID != "registered" || c.Method != "client_secret_post" {
		t.Fatalf("elsewhere = %+v", c)
	}
	if c := choose(oauthClient{ID: "https://app.example/client.json"}, redirect); c.ID != "https://app.example/client.json" {
		t.Fatalf("an application's own = %+v", c)
	}
	published = false
	if c := choose(oauthClient{}, local); c.ID != "registered" {
		t.Fatalf("unpublished = %+v", c)
	}
	as.ClientDocuments = false
	if c := choose(oauthClient{ID: "https://app.example/client.json"}, redirect); c.ID != "registered" {
		t.Fatalf("a service that takes none = %+v", c)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
