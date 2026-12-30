// Package web is the operator's browser view over the unified run history,
// the web counterpart of the TUI. Like the TUI it uses only the public
// management client: it lists Work and turns, shows a run with its Work's
// context (annotations, Waits, hold) and its Work's turns as a timeline,
// tails logs and transcripts, and offers the operator controls and the
// actions extensions offer (claim, answer, …) by name, with no executor,
// work-kind or domain branches. A transcript in the Messages API's shape
// reads as a chat whichever executor wrote it (see conversation.go).
//
// It runs as its own process (open-conduit web) or inside the daemon's
// (serve --web), and either way is a client of the management socket, so
// the daemon never serves management over TCP. It holds the operator token
// and never hands it to the browser. It listens only on loopback, answers
// only to the names it was told it is served on (so a rebound DNS name
// cannot reach it), lets a browser in only through its sign-in URL (kept
// across restarts when Options.SignIn is set), and requires a CSRF token
// bound to the browser's session on every change. Behind a sign-in proxy
// it trusts to pass each person's own credential (Options.SubjectHeader),
// the proxy is the sign-in: the view has no sign-in URL, acts for that
// person on every call, never as itself, and binds each change's CSRF
// token to a nonce it keeps in the browser's own cookie.
package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
)

// DefaultAddr and DefaultHost are where the view is served unless told
// otherwise. Browsers resolve every *.localhost name to loopback without
// any setup (RFC 6761).
const (
	DefaultAddr = "127.0.0.1:7420"
	DefaultHost = "open-conduit.localhost"
)

// Source is the subset of the management client the view needs.
type Source interface {
	Runs(context.Context, url.Values) (client.Page[client.Run], error)
	Run(context.Context, string) (client.Run, error)
	ArtifactContent(ctx context.Context, id, byteRange string, w io.Writer) error
	RunLive(ctx context.Context, id string, tail int64) (client.LiveRun, error)
	Work(ctx context.Context, id string) (client.Work, error)
	WorkRuntime(ctx context.Context, id string) (client.Work, error)
	Waits(ctx context.Context, q url.Values) (client.Page[client.Wait], error)
	Scopes(ctx context.Context, q url.Values) (client.Page[client.Scope], error)
	Config(ctx context.Context) (client.Config, error)
	CancelExecution(ctx context.Context, id, revision, reason, key string) (client.ControlResult, error)
	SkipEvent(ctx context.Context, id, reason, key string) (client.ControlResult, error)
	RerouteEvent(ctx context.Context, id, reason, key string) (client.ControlResult, error)
	CancelWork(ctx context.Context, id, revision, reason, key string) (client.ControlResult, error)
	RetryWork(ctx context.Context, id, revision, reason, key string) (client.ControlResult, error)
	HoldWork(ctx context.Context, id, revision, reason, key string) (client.ControlResult, error)
	InterruptWork(ctx context.Context, id, revision, reason, key string) (client.ControlResult, error)
	ReleaseWork(ctx context.Context, id, revision, reason, key string) (client.ControlResult, error)
	Actions(ctx context.Context, t client.ActionTarget) ([]client.Action, error)
	Panels(ctx context.Context, t client.ActionTarget) ([]client.Panel, error)
	InvokeAction(ctx context.Context, t client.ActionTarget, provider, id, input, key string) (client.ActionResult, error)
	InvokeActionOpening(ctx context.Context, t client.ActionTarget, provider, id, input, opening, key string) (client.ActionResult, error)
	Health(ctx context.Context) (client.Health, error)
	Capacity(ctx context.Context) (client.Capacity, error)
	UsageTop(ctx context.Context, from, to string, n int) (client.UsageReport, error)
	UsagePerson(ctx context.Context, person string) (client.UsageReport, error)
	Works(ctx context.Context, q url.Values) (client.Page[client.Work], error)
	WorksWithActions(ctx context.Context, q url.Values) (client.Page[client.Work], error)
	WorksWithRuns(ctx context.Context, q url.Values, actions bool) (client.Page[client.Work], error)
	WorkFacets(ctx context.Context, q url.Values) (client.WorkFacets, error)
	WorkFlow(ctx context.Context, id string) (client.WorkFlow, error)
	Events(ctx context.Context, q url.Values) (client.Page[client.Event], error)
	EventsWithRoutes(ctx context.Context, q url.Values) (client.Page[client.Event], error)
	EventsDescribed(ctx context.Context, q url.Values) (client.Page[client.Event], error)
	SubmitEvent(ctx context.Context, r client.EventRequest, key string) (client.Event, error)
	EventRoute(ctx context.Context, id string) (client.EventRoute, error)
	TraceRoute(ctx context.Context, scope string, e client.TraceEvent) (client.RouteTrace, error)
	RouteSamples(ctx context.Context, scope string) ([]client.RouteSample, error)
	RebindWork(ctx context.Context, id, revision, binding, reason, key string) (client.ControlResult, error)
	AttachWork(ctx context.Context, id, key string) (client.AttachSpec, error)
	OpenTerminal(ctx context.Context, id string, o client.TerminalOptions) (*client.Terminal, error)
	ReconcileScope(ctx context.Context, id, revision, key string) (client.ReconcileResult, error)
	CreateWork(ctx context.Context, r client.WorkRequest, key string) (client.WorkCreated, error)
	Wake(ctx context.Context, id string, r client.WakeRequest, key string) (client.WakeResult, error)
	Doctor(ctx context.Context, checkSecrets bool) (client.Doctor, error)
	WorkConfigCandidate(ctx context.Context, work string) (client.ConfigCandidate, error)
	Pages(ctx context.Context) ([]client.ExtensionPage, error)
	Extensions(ctx context.Context) ([]client.ExtensionTitle, error)
	ApplyConfigText(ctx context.Context, text []byte, hash, generation, key string) (client.ConfigApplied, error)
	InstallRelease(ctx context.Context, version, key string) (client.ReleaseInstalled, error)
	Secrets(ctx context.Context) ([]client.Secret, error)
	SecretListing(ctx context.Context) (client.SecretListing, error)
	SetSecret(ctx context.Context, name, value, store string) (client.StoredSecret, error)
	DeleteSecret(ctx context.Context, name string) error
	Operators(ctx context.Context) ([]client.Operator, error)
	IssueOperator(ctx context.Context, req client.OperatorRequest) (client.IssuedOperator, error)
	Revoke(ctx context.Context, tokenID, reason, key string) (client.Revocation, error)
}

var _ Source = (*client.Client)(nil)

// Options configure a Server.
type Options struct {
	// Addr is the loopback host:port to listen on (DefaultAddr when empty).
	Addr string
	// Host is the name the view is served on (DefaultHost when empty).
	// Requests naming any other host than it, localhost or the listening
	// IP are refused.
	Host string
	// NewKey returns a fresh Idempotency-Key for each change.
	NewKey func() string
	// Now is the clock (time.Now when nil).
	Now func() time.Time
	// SignIn is the sign-in to accept (see LoadSignIn); nil makes one that
	// lasts as long as the process.
	SignIn *SignIn
	// SaveSignIn keeps a changed sign-in (a new session key, after signing
	// out everywhere) where SignIn came from; nil keeps it in this process
	// only.
	SaveSignIn func(SignIn) error
	// Updates checks for releases, for the status line's notice and the
	// update page, which asks the daemon to install one; nil (updates off,
	// for a binary managed some other way) leaves both out, and /update
	// answers 404.
	Updates Updates
	// FirstStart says what the first start of a release will do that takes a
	// while, "" for nothing; nil never says.
	FirstStart func(context.Context, upgrade.Release) string
	// Service restarts the background service after an update; nil (or
	// one that isn't running) leaves the restart to the operator.
	Service Service
	// SubjectHeader is the request header a sign-in proxy in front of the
	// view puts the signed-in person's own credential in: an identity
	// provider's token (oauth2-proxy's X-Forwarded-Access-Token, say), or
	// "Authorization" for one sent as a bearer. When it is set, every call
	// the view makes for a request acts for that person
	// (client.WithSubjectToken), so the daemon records and authorises it
	// as them, through the view's credential, which needs --act-for
	// operator; a request without the header is refused, never served as
	// the view. The proxy is then the sign-in: the view needs no session
	// of its own and serves no sign-in URL. Empty acts as the view's own
	// credential, for everyone.
	SubjectHeader string
	// Name names the deployment beside the wordmark and in each page's
	// title ("Acme agents"), for a view a company fronts with its own
	// portal; the Open Conduit wordmark stays. Empty shows none.
	Name string
	// PortalURL links back to the portal in front of the view, shown in
	// the header as PortalLabel ("Portal" when empty). It is an https://
	// URL or a path on the view's own origin; empty shows no link.
	PortalURL, PortalLabel string
	// ThemeDomain shares the light or dark choice with the host's own site:
	// the view's page keeps it in a cookie on this domain, oc-theme=light
	// or oc-theme=dark, which that site reads and writes too. It is Host or
	// a domain above it; empty keeps the choice to the view's own origin.
	ThemeDomain string
	// NoShell says the people who use the view can't run commands on the
	// daemon's machine, because someone else hosts it: the view leaves out
	// the commands it would otherwise suggest. It changes nothing anyone
	// may do.
	NoShell bool
	// BarScript is a script the host serves on the view's own origin, by
	// its path ("/host/bar.js"), that draws the host's bar in place of the
	// view's (hostbar.go). Empty keeps the view's own bar and status bar.
	BarScript string
}

const (
	sessionCookie = "oc_session"
	flashCookie   = "oc_flash"
	callTimeout   = 15 * time.Second
)

//go:embed templates/*.html static/*
var assets embed.FS

// Server serves the view. Its CSRF secret, from which each session's form
// token is made, lives only as long as the process; its login token and
// session key do too unless Options.SignIn keeps them.
type Server struct {
	src   Source
	opts  Options
	login string
	csrf  string
	// smu guards sess, the key that signs session cookies.
	smu    sync.Mutex
	sess   string
	pages  map[string]*template.Template
	static http.Handler

	mu     sync.Mutex
	labels map[string]string
	// updating is the update under way (update.go).
	updating updating

	// wmu guards the short-lived read of the open Work (cachedWorld).
	wmu    sync.Mutex
	wcache world
	wat    time.Time
	// fmu guards the short-lived facets of closed Work (closedFacets).
	fmu    sync.Mutex
	fcache client.WorkFacets
	fat    time.Time
	// pmu guards the short-lived list of extension pages (navPages).
	pmu    sync.Mutex
	pcache []navPage
	pat    time.Time
	// tmu guards the short-lived extension titles (sourceTitles).
	tmu    sync.Mutex
	tcache map[string]string
	tat    time.Time

	// receipts are each session's interventions, newest first (actions.go).
	receipts receiptLog
}

// New makes a Server over src.
func New(src Source, opts Options) (*Server, error) {
	if opts.Addr == "" {
		opts.Addr = DefaultAddr
	}
	if opts.Host == "" {
		opts.Host = DefaultHost
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewKey == nil {
		opts.NewKey = func() string { return "web-" + secret() }
	}
	if err := checkLoopback(opts.Addr); err != nil {
		return nil, err
	}
	if strings.ContainsAny(opts.Host, ":/ ") {
		return nil, fmt.Errorf("host %q must be a bare name, without a port or scheme", opts.Host)
	}
	if h := opts.SubjectHeader; h != "" && (strings.ContainsAny(h, ": \t") || http.CanonicalHeaderKey(h) == "Cookie") {
		return nil, fmt.Errorf("subject header %q must be a header name, such as X-Forwarded-Access-Token", h)
	}
	if err := checkBranding(&opts); err != nil {
		return nil, err
	}
	if err := checkThemeDomain(&opts); err != nil {
		return nil, err
	}
	in := SignIn{Login: secret(), Session: secret()}
	if opts.SignIn != nil {
		in = *opts.SignIn
	}
	s := &Server{src: src, opts: opts, login: in.Login, sess: in.Session, csrf: secret(), labels: map[string]string{}}
	if err := s.parse(); err != nil {
		return nil, err
	}
	sub, _ := fs.Sub(assets, "static")
	s.static = http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
	return s, nil
}

func secret() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// checkLoopback refuses an address that is not on this machine only.
func checkLoopback(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return fmt.Errorf("address %q must be host:port", addr)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("address %q is not loopback: the web view serves this machine only", addr)
}

// LoginURLs are the URLs that sign a browser in: by name, then by address
// for a browser that does not resolve *.localhost.
func (s *Server) LoginURLs(addr string) []string {
	return SignInURLs(SignIn{Login: s.login}, addr, s.opts.Host)
}

// Listen binds addr for a view to be served on (Serve), refusing an address
// that is not on this machine only. A caller that must know the view's
// address before it can make the Server, or keep it across Servers, binds
// it here and keeps the listener: a port found free and released can be
// another process's by the time it is bound again.
func Listen(addr string) (net.Listener, error) {
	if err := checkLoopback(addr); err != nil {
		return nil, err
	}
	return net.Listen("tcp", addr)
}

// Run listens on the configured address and serves until ctx ends. It
// writes the login URLs to out once it is listening.
func (s *Server) Run(ctx context.Context, out io.Writer) error {
	l, err := Listen(s.opts.Addr)
	if err != nil {
		return err
	}
	return s.Serve(ctx, l, out)
}

// Serve serves on l until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener, out io.Writer) error {
	addr := l.Addr().String()
	if err := checkLoopback(addr); err != nil {
		l.Close()
		return err
	}
	if h := s.opts.SubjectHeader; h != "" {
		fmt.Fprintf(out, "Open Conduit web view on http://%s\nIt acts for the person your sign-in proxy passes the credential of in %s, and refuses a request without it.\n", net.JoinHostPort(s.opts.Host, portOf(addr)), h)
	} else {
		urls := s.LoginURLs(addr)
		fmt.Fprintf(out, "Open Conduit web view on http://%s\nOpen this to sign in:\n  %s\nor, if your browser does not resolve %s (%s):\n  %s\n", net.JoinHostPort(s.opts.Host, portOf(addr)), urls[0], s.opts.Host, AddressWarning, urls[1])
	}
	srv := &http.Server{Handler: s.Handler(addr), ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(l) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func portOf(addr string) string {
	_, port, _ := net.SplitHostPort(addr)
	return port
}

// Handler is the view's HTTP handler for a listener on addr.
func (s *Server) Handler(addr string) http.Handler {
	port := portOf(addr)
	allowed := map[string]bool{
		net.JoinHostPort(s.opts.Host, port): true,
		net.JoinHostPort("localhost", port): true,
		addr:                                true,
		// Browsers leave the default port out of Host, so the view's own
		// name arrives bare from a reverse proxy on 443 that passes Host
		// through. Only the operator chooses that name, so it can't be a
		// rebound one.
		s.opts.Host: true,
	}
	if port == "80" {
		allowed["localhost"] = true
	}
	mux := http.NewServeMux()
	if s.opts.SubjectHeader == "" {
		mux.HandleFunc("GET /login", s.loginPage)
		mux.HandleFunc("POST /signout", s.authed(s.changed(s.signOutEverywhere)))
	} else {
		// The proxy signs people in and out; an old sign-in link just
		// opens the view.
		mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/", http.StatusSeeOther) })
	}
	mux.Handle("GET /static/", s.static)
	mux.HandleFunc("GET /{$}", s.authed(s.runsPage))
	// Work and run IDs contain slashes, so IDs travel in the query and form.
	mux.HandleFunc("GET /work", s.authed(s.workPage))
	mux.HandleFunc("GET /run", s.authed(s.runRedirect))
	mux.HandleFunc("GET /run/activity", s.authed(s.runActivity))
	mux.HandleFunc("GET /output", s.authed(s.outputPage))
	mux.HandleFunc("GET /attention", s.authed(s.attentionPage))
	mux.HandleFunc("GET /spend", s.authed(s.spendPage))
	mux.HandleFunc("GET /config", s.authed(s.configPage))
	mux.HandleFunc("GET /scopes", s.authed(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/config", http.StatusMovedPermanently)
	}))
	mux.HandleFunc("GET /pages/{id}", s.authed(s.extPage))
	mux.HandleFunc("GET /update", s.authed(s.updatePage))
	mux.HandleFunc("POST /update", s.authed(s.changed(s.update)))
	mux.HandleFunc("GET /secrets", s.authed(s.secretsPage))
	mux.HandleFunc("POST /secrets", s.authed(s.secretForm(s.changed(s.storeSecret))))
	mux.HandleFunc("POST /secrets/remove", s.authed(s.changed(s.removeSecret)))
	mux.HandleFunc("GET /operators", s.authed(s.operatorsPage))
	mux.HandleFunc("POST /operators", s.authed(s.changed(s.issueOperator)))
	mux.HandleFunc("POST /operators/revoke", s.authed(s.changed(s.revokeOperator)))
	mux.HandleFunc("GET /doctor", s.authed(s.doctorPage))
	mux.HandleFunc("POST /doctor", s.authed(s.changed(s.checkDoctor)))
	if s.opts.BarScript != "" {
		mux.HandleFunc("GET /status", s.authed(s.statusPage))
	}
	mux.HandleFunc("GET /palette.json", s.authed(s.palette))
	mux.HandleFunc("GET /work/confirm", s.authed(s.confirmPage))
	mux.HandleFunc("GET /work/start", s.authed(s.startPage))
	mux.HandleFunc("POST /work/start", s.authed(limitStartForm(s.changed(s.startWork))))
	mux.HandleFunc("GET /work/terminal", s.authed(s.terminalPage))
	mux.HandleFunc("GET /work/terminal/stream", s.authed(s.terminalStream))
	mux.HandleFunc("POST /work/bulk/{control}", s.authed(s.changed(s.bulkControl)))
	mux.HandleFunc("POST /work/message", s.authed(limitStartForm(s.changed(s.sendMessage))))
	mux.HandleFunc("POST /work/{control}", s.authed(s.changed(s.workControl)))
	mux.HandleFunc("POST /run/cancel", s.authed(s.changed(s.cancelRun)))
	mux.HandleFunc("POST /events/{control}", s.authed(s.changed(s.eventControl)))
	mux.HandleFunc("POST /actions", s.authed(s.changed(s.invokeAction)))
	mux.HandleFunc("POST /actions/secret", s.authed(s.secretForm(s.changed(s.answerSecret))))
	mux.HandleFunc("POST /pages/apply", s.authed(s.changed(s.applyChanges)))
	mux.HandleFunc("POST /pages/end", s.authed(s.changed(s.endSession)))
	mux.HandleFunc("POST /scopes/reconcile", s.authed(s.changed(s.reconcileScope)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		// same-origin, not no-referrer: under no-referrer a browser sends
		// "Origin: null" with our own form posts, and changed refuses them.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if !allowed[strings.ToLower(r.Host)] {
			// A name that is not ours: a rebound DNS name or a typo.
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		if port != "80" && strings.EqualFold(r.Host, s.opts.Host) {
			// The bare name off port 80 came through an HTTPS proxy, so
			// the browser must never send these cookies over plain HTTP.
			w = &secureCookies{ResponseWriter: w}
			r = r.WithContext(context.WithValue(r.Context(), secureKey{}, true))
		}
		// A traced request (a platform in front of the view, say) passes
		// its traceparent on to every call the page makes, so a run it
		// starts links to the caller's trace.
		if tp := r.Header.Get("traceparent"); tp != "" {
			r = r.WithContext(client.WithTraceParent(r.Context(), tp))
		}
		mux.ServeHTTP(w, r)
	})
}

// secureCookies marks every cookie it sets Secure, just before the
// headers go out.
type secureCookies struct {
	http.ResponseWriter
	done bool
}

func (w *secureCookies) mark() {
	if w.done {
		return
	}
	w.done = true
	h := w.Header()
	for i, c := range h["Set-Cookie"] {
		h["Set-Cookie"][i] = c + "; Secure"
	}
}

func (w *secureCookies) WriteHeader(code int) { w.mark(); w.ResponseWriter.WriteHeader(code) }

func (w *secureCookies) Write(b []byte) (int, error) { w.mark(); return w.ResponseWriter.Write(b) }

func (w *secureCookies) Flush() {
	w.mark()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *secureCookies) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// loginPage trades the printed token for a new session cookie on this
// name. The cookie is host-only, so it goes back only to the name the
// browser signed in on.
func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if !same(r.URL.Query().Get("token"), s.login) {
		http.Error(w, s.signInHint("sign in with"), http.StatusUnauthorized)
		return
	}
	s.setSession(w, s.newSession())
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// signInHint is do ("open") and the sign-in URL, with the command that
// prints it for someone who can run it.
func (s *Server) signInHint(do string) string {
	if s.opts.NoShell {
		return do + " the sign-in URL you were given"
	}
	return do + " the sign-in URL open-conduit web url prints"
}

// newSession is a fresh sign-in's cookie value, signed with the current key.
func (s *Server) newSession() string {
	now := s.opts.Now()
	s.smu.Lock()
	defer s.smu.Unlock()
	return webSession{issued: now, seen: now, nonce: secret()}.encode(s.sess)
}

func (s *Server) setSession(w http.ResponseWriter, value string) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: value, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func (s *Server) authed(next http.HandlerFunc) http.HandlerFunc {
	if s.opts.SubjectHeader != "" {
		return s.proxied(next)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		now := s.opts.Now()
		s.smu.Lock()
		key := s.sess
		s.smu.Unlock()
		c, err := r.Cookie(sessionCookie)
		var v webSession
		ok := err == nil
		if ok {
			v, ok = decodeSession(key, c.Value, now)
		}
		if !ok {
			http.Error(w, s.signInHint("not signed in, or signed in too long ago: open"), http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), sessionKey{}, v.nonce)
		if now.Sub(v.seen) >= sessionRefresh {
			// Seen again: the idle expiry starts over, the absolute one
			// does not.
			v.seen = now
			s.setSession(w, v.encode(key))
		}
		next(w, r.WithContext(ctx))
	}
}

// proxied lets a request in behind a sign-in proxy: the proxy is the
// sign-in, so the view needs no session of its own, and every call acts
// for the person whose credential the proxy passes. Without it there is
// no one to act for, and the view never falls back to its own. Each
// browser still gets a nonce of its own, in a cookie the view sets, that
// its form token is bound to (formToken), so a change still needs a page
// this browser loaded.
func (s *Server) proxied(next http.HandlerFunc) http.HandlerFunc {
	h := s.opts.SubjectHeader
	bearer := strings.EqualFold(http.CanonicalHeaderKey(h), "Authorization")
	return func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(r.Header.Get(h))
		if bearer {
			token = strings.TrimSpace(strings.TrimPrefix(token, "Bearer "))
		}
		if token == "" {
			http.Error(w, "the sign-in proxy sent no credential for you in "+h+": this view acts only for the person signed in", http.StatusUnauthorized)
			return
		}
		name := browserCookieName(r)
		nonce := ""
		if c, err := r.Cookie(name); err == nil && validNonce(c.Value) {
			nonce = c.Value
		} else {
			nonce = secret()
			// Lax, not Strict: a person arrives from their identity
			// provider's redirect, a cross-site navigation, and a Strict
			// cookie left behind then would be replaced, voiding the form
			// tokens of the browser's other tabs. It authorises nothing,
			// so a cross-site GET carrying it gains nothing.
			http.SetCookie(w, &http.Cookie{Name: name, Value: nonce, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
		}
		ctx := context.WithValue(r.Context(), sessionKey{}, nonce)
		ctx = client.WithSubjectToken(ctx, token)
		next(w, r.WithContext(ctx))
	}
}

// browserCookie is the cookie holding a browser's nonce behind a sign-in
// proxy. Over HTTPS it takes the __Host- prefix, so that a sibling name
// under the same domain can't plant one of its own choosing.
const browserCookie = "oc_browser"

// secureKey marks a request that came through an HTTPS proxy, whose
// cookies Handler marks Secure.
type secureKey struct{}

func browserCookieName(r *http.Request) string {
	if secure, _ := r.Context().Value(secureKey{}).(bool); secure {
		return "__Host-" + browserCookie
	}
	return browserCookie
}

// validNonce reports whether v has the shape secret makes.
func validNonce(v string) bool {
	if len(v) != 48 {
		return false
	}
	_, err := hex.DecodeString(v)
	return err == nil
}

// sessionKey carries the signed-in session's nonce on a request's context.
type sessionKey struct{}

// sessionNonce is the nonce of the session r was signed in with, or of its
// browser behind a sign-in proxy; "" outside authed.
func sessionNonce(ctx context.Context) string {
	n, _ := ctx.Value(sessionKey{}).(string)
	return n
}

// formToken is the CSRF token of the session r was signed in with (or,
// behind a sign-in proxy, of its browser's nonce): the process's secret
// bound to it, so a token one browser's page shows never works for
// another's.
func (s *Server) formToken(r *http.Request) string {
	return sessionMAC(s.csrf, "form."+sessionNonce(r.Context()))
}

// shared reports whether what a call reads is the same for every browser,
// so the view may cache it: not when it acts for each person signed in.
func (s *Server) shared() bool { return s.opts.SubjectHeader == "" }

// signOutEverywhere voids every session by changing the key that signs
// them, keeping the new key for the next process too. The sign-in URL
// still works.
func (s *Server) signOutEverywhere(w http.ResponseWriter, r *http.Request) {
	s.smu.Lock()
	old := s.sess
	s.sess = secret()
	next := SignIn{Login: s.login, Session: s.sess}
	var err error
	if s.opts.SaveSignIn != nil {
		err = s.opts.SaveSignIn(next)
	}
	if err != nil {
		s.sess = old
	}
	s.smu.Unlock()
	if err != nil {
		flash(w, "Could not sign out everywhere: "+err.Error(), true)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintln(w, "Signed out every browser. To sign in again, "+s.signInHint("open")+".")
}

// changed guards a change: the form's CSRF token, and an Origin, when the
// browser sends one, naming the host the request came to.
func (s *Server) changed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" {
			if u, err := url.Parse(o); err != nil || !strings.EqualFold(u.Host, r.Host) {
				http.Error(w, "cross-origin request refused", http.StatusForbidden)
				return
			}
		}
		if sessionNonce(r.Context()) == "" || !same(r.PostFormValue("csrf"), s.formToken(r)) {
			http.Error(w, "stale or missing form token: reload the page", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// flashNote is a change's outcome shown on the next page as a toast: what
// happened, the call made and the event the daemon accepted.
type flashNote struct {
	Text  string `json:"t"`
	Call  string `json:"c,omitempty"`
	Event string `json:"e,omitempty"`
	Err   bool   `json:"x,omitempty"`
}

// flash shows text on the next page this browser loads.
func flash(w http.ResponseWriter, text string, failed bool) {
	flashWith(w, flashNote{Text: text, Err: failed})
}

func flashWith(w http.ResponseWriter, n flashNote) {
	b, _ := json.Marshal(n)
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: url.QueryEscape(string(b)), Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 60})
}

// takeFlash reads and clears the pending flash.
func takeFlash(w http.ResponseWriter, r *http.Request) (*flashNote, bool) {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil, false
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	v, _ := url.QueryUnescape(c.Value)
	var n flashNote
	if json.Unmarshal([]byte(v), &n) != nil || n.Text == "" {
		return nil, false
	}
	return &n, n.Err
}
