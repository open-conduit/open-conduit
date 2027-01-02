package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// StatusError is a non-2xx API answer. Message is GitHub's short "message"
// field only (never the request, credentials or full body).
type StatusError struct {
	Status  int
	Message string
	// Type is a GraphQL error's type (FORBIDDEN, NOT_FOUND, …), empty for
	// REST.
	Type string
	// Accepted is GitHub's X-Accepted-GitHub-Permissions header, when it
	// sent one: the permissions the call needs (accepted.go).
	Accepted string
}

func (e *StatusError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("github: HTTP %d", e.Status)
	}
	return fmt.Sprintf("github: HTTP %d: %s", e.Status, e.Message)
}

// IsStatus reports whether err is a StatusError with that HTTP status.
func IsStatus(err error, status int) bool {
	var s *StatusError
	return errors.As(err, &s) && s.Status == status
}

// errUnreadable marks an answer to a read that arrived but can't be used,
// so asking again gives the same: one item's fault, not the connection's.
var errUnreadable = errors.New("github: unusable answer")

// ClientOptions are test/host seams.
type ClientOptions struct {
	// HTTP supplies the base round tripper/timeout (default http.DefaultClient).
	HTTP *http.Client
	Now  func() time.Time
	// Sleep waits d or until ctx ends (default a timer). GitToken waits
	// with it between its checks that GitHub's git service accepts a
	// token it has just minted.
	Sleep func(ctx context.Context, d time.Duration) error
	// Budgets are the rate-limit budgets this client shares with the
	// extension's others (default its own).
	Budgets *Budgets
	// Connection is the connection's ID, which doctor names an allowance by.
	Connection string
}

// Client is one GitHub connection. Reads use the sign-in identity; writes use
// the optional bot App so people can see who acted. All GETs are conditional
// and every call honours the shared rate-limit pause.
type Client struct {
	api, web, host string
	http           *http.Client
	base           *http.Client // ClientOptions.HTTP, which writer clients share
	tr             *transport
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
	who            atomic.Pointer[signIn] // swapped whole by Reconfigure
	readers        sync.Map               // lower-case owner/name → *Client (contentsReader)
}

// signIn is who a client acts as: the reader, the writer (the bot App, or
// the reader again), whether git works as the bot, what the operator adds to
// its tokens and whether what it writes is signed.
type signIn struct {
	read, write tokenSource
	gitBot      bool
	gitPerms    []Permission // GitPermissions
	signs       bool         // Signs
	writer      string       // Writer
	reader      string       // Reader

	mu      sync.Mutex
	account string // Account's answer, or refusal, read at readAt
	refusal error
	readAt  time.Time
}

// NewClient builds a client from validated connection config. No secret is
// resolved until the first call.
func NewClient(cfg ConnectionConfig, secrets SecretFunc, o ClientOptions) (*Client, error) {
	u, err := url.Parse(cfg.APIURL)
	if err != nil || u.Host == "" {
		return nil, errors.New("github: invalid api_url")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	base := o.HTTP
	if base == nil {
		base = &http.Client{Timeout: 30 * time.Second}
	}
	if o.Sleep == nil {
		o.Sleep = sleep
	}
	c := &Client{api: cfg.APIURL, base: o.HTTP, now: o.Now, sleep: o.Sleep}
	c.tr = newTransport(base.Transport, u.Host, o.Now, o.Budgets)
	c.tr.connection = o.Connection
	c.http = &http.Client{Transport: c.tr, Timeout: base.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if u.Host == "api.github.com" {
		c.web, c.host = "https://github.com", "github.com"
	} else {
		c.web, c.host = u.Scheme+"://"+u.Host, u.Host
	}
	who, err := c.signIn(cfg, secrets)
	if err != nil {
		return nil, err
	}
	c.who.Store(who)
	return c, nil
}

func (c *Client) signIn(cfg ConnectionConfig, secrets SecretFunc) (*signIn, error) {
	who := &signIn{gitBot: cfg.Git == GitBot, signs: cfg.Attribution == nil || *cfg.Attribution}
	for name, level := range cfg.GitPermissions {
		who.gitPerms = append(who.gitPerms, Permission{name, level})
	}
	slices.SortFunc(who.gitPerms, func(a, b Permission) int { return strings.Compare(a.Name, b.Name) })
	switch cfg.Auth {
	case "token", "":
		who.read = &staticToken{secrets: secrets, name: SecretToken}
	case "app":
		who.read = newAppToken(cfg.AppID, secrets, SecretAppPrivateKey, cfg.AppAPI(), c)
	default:
		return nil, errors.New("github: unknown auth")
	}
	// A brokered App is named with the broker, so a changed app_api_url
	// shows as drift like a changed App.
	via := ""
	if cfg.Brokered() {
		via = " via broker " + cfg.AppAPIURL
	}
	who.write, who.writer = who.read, "the connection's token"
	if cfg.Auth == "app" {
		who.writer = "App " + cfg.AppID + via
	}
	who.reader = who.writer
	if cfg.BotAppID != "" {
		who.write, who.writer = newAppToken(cfg.BotAppID, secrets, SecretBotPrivateKey, cfg.AppAPI(), c), "bot App "+cfg.BotAppID+via
	}
	return who, nil
}

// Writer names, from the connection config the client was last built or
// reconfigured from, who its writes go out as: "bot App <id>", "App <id>"
// (either followed by "via broker <app_api_url>" when brokered) or "the
// connection's token". Doctor compares a running entry's client with
// one built from the current config, to catch the two drifting apart.
func (c *Client) Writer() string { return c.who.Load().writer }

// Reader names who the client signs in and reads as: "App <id>" or "the
// connection's token".
func (c *Client) Reader() string { return c.who.Load().reader }

// Signs reports whether what the client writes ends with a line saying that
// Open Conduit wrote it (ConnectionConfig.Attribution).
func (c *Client) Signs() bool { return c.who.Load().signs }

// ErrReconfigure is Reconfigure's refusal of a connection on another GitHub
// (api_url) than the client's: the client's host can't change in place.
var ErrReconfigure = errors.New("github: api_url changed; restart required")

// Reconfigure makes the client act as the connection's current sign-in, bot
// App and git setting, dropping every token it cached, so a changed
// connection takes effect on the next call. Calls already in flight finish as
// before. A connection on another api_url is refused with ErrReconfigure.
func (c *Client) Reconfigure(cfg ConnectionConfig, secrets SecretFunc) error {
	if !strings.EqualFold(strings.TrimRight(cfg.APIURL, "/"), strings.TrimRight(c.api, "/")) {
		return ErrReconfigure
	}
	who, err := c.signIn(cfg, secrets)
	if err != nil {
		return err
	}
	c.who.Store(who)
	return nil
}

// GitPermissions are what the connection's config adds to every git token
// it mints (ConnectionConfig.GitPermissions), sorted by name.
func (c *Client) GitPermissions() []Permission { return slices.Clone(c.who.Load().gitPerms) }

// Host is the web host (github.com or an Enterprise host).
func (c *Client) Host() string { return c.host }

// SSHHost is the host of the web host's SSH addresses: its name, without the
// port an Enterprise server's https may be on.
func (c *Client) SSHHost() string {
	u, err := url.Parse(c.web)
	if err != nil {
		return c.host
	}
	return u.Hostname()
}

// ErrStaticToken is GitToken's refusal on a connection that signs in with
// a token rather than a GitHub App: there is nothing to mint.
var ErrStaticToken = errors.New("github: the connection signs in with a token, not an App")

// gitApp is the App git's tokens are minted from: the bot App when there is
// one (writes are the bot's), else the sign-in App.
func (who *signIn) gitApp() (*appToken, error) {
	for _, s := range []tokenSource{who.write, who.read} {
		if app, ok := s.(*appToken); ok {
			return app, nil
		}
	}
	return nil, ErrStaticToken
}

// hasApp reports whether there is an App to mint git's tokens from.
func (c *Client) hasApp() bool { _, err := c.who.Load().gitApp(); return err == nil }

// GitReadToken mints a token git can fetch repo with and do nothing else: an
// installation token of GitToken's App for that one repository, with contents:
// read. What the connection or a binding adds to GitToken's is left out, and
// with no push to be accepted for there is nothing to wait for.
func (c *Client) GitReadToken(ctx context.Context, repo string) (string, time.Time, error) {
	app, err := c.who.Load().gitApp()
	if err != nil {
		return "", time.Time{}, err
	}
	return app.scoped(ctx, repo, contentsPermissions)
}

// contentsReader is a client that can read the contents of repo and do nothing
// else: every call it makes carries a token of GitReadToken's App and scope. It
// follows c's sign-in (Reconfigure), counts against the same budgets, and is
// the same client each time, so what is kept of its reads is found again. The
// error is that of getting a token now: ErrStaticToken when c has no App.
func (c *Client) contentsReader(ctx context.Context, repo string) (*Client, error) {
	as := contentsOf{c, repo}
	if _, err := as.token(ctx, repo); err != nil {
		return nil, err
	}
	key := strings.ToLower(repo)
	if kept, ok := c.readers.Load(key); ok {
		return kept.(*Client), nil
	}
	r := &Client{api: c.api, web: c.web, host: c.host, http: c.http, base: c.base, tr: c.tr, now: c.now, sleep: c.sleep}
	r.who.Store(&signIn{read: as, write: nobody{}, writer: "nobody", reader: c.Writer()})
	kept, _ := c.readers.LoadOrStore(key, r)
	return kept.(*Client), nil
}

// contentsOf signs in to read the contents of one repository, as the App that
// c's git tokens are minted from.
type contentsOf struct {
	c    *Client
	repo string
}

func (s contentsOf) token(ctx context.Context, repo string) (string, error) {
	if !strings.EqualFold(repo, s.repo) {
		return "", ErrCredential
	}
	app, err := s.c.who.Load().gitApp()
	if err != nil {
		return "", err
	}
	return app.contentsToken(ctx, s.repo)
}

func (s contentsOf) invalidate(string) {
	if app, err := s.c.who.Load().gitApp(); err == nil {
		app.invalidate(s.repo)
	}
}

// nobody is the writer of a client that only reads.
type nobody struct{}

func (nobody) token(context.Context, string) (string, error) { return "", ErrCredential }
func (nobody) invalidate(string)                             {}

// GitToken mints a token git can push to repo with: a GitHub App
// installation token limited to that one repository, which expires within
// the hour. It has contents: write, and each of also and of the
// connection's own GitPermissions the App's installation holds on repo,
// read afresh (GitHub refuses to mint a token with more than the
// installation has, so one it lacks is left out rather than failing every
// push). It comes from gitApp. The caller owns it and revokes it with
// RevokeToken when it is done.
func (c *Client) GitToken(ctx context.Context, repo string, also []Permission) (string, time.Time, error) {
	who := c.who.Load()
	app, err := who.gitApp()
	if err != nil {
		return "", time.Time{}, err
	}
	perms := maps.Clone(gitPermissions)
	also = append(slices.Clone(also), who.gitPerms...)
	if len(also) > 0 {
		have, err := app.permissions(ctx, repo)
		if err != nil {
			return "", time.Time{}, err
		}
		for _, p := range also {
			if covers(have[p.Name], p.Level) && levels[p.Level] > levels[perms[p.Name]] {
				perms[p.Name] = p.Level
			}
		}
	}
	tok, expires, err := app.scoped(ctx, repo, perms)
	if err != nil {
		return "", time.Time{}, err
	}
	if err := c.gitAccepts(ctx, repo, tok); err != nil {
		// Nobody will use a token GitHub won't take; don't leave it live.
		_ = c.RevokeToken(context.WithoutCancel(ctx), tok)
		return "", time.Time{}, err
	}
	return tok, expires, nil
}

// ErrGitTokenUnaccepted is GitToken's refusal when GitHub's git service
// still refuses a token it has just minted once gitAcceptWithin has
// passed.
var ErrGitTokenUnaccepted = errors.New("github: the git service did not accept the minted token for push")

// gitAcceptDelays are the waits between GitToken's checks that GitHub's git
// service accepts a token it has just minted; gitAcceptWithin is their sum,
// after which it gives up. A new installation token can be refused for
// push ("Permission to <repo>.git denied") for a few seconds while GitHub
// propagates it, then accepted: the API that minted it doesn't wait for
// that, so git would take the refusal as the push's answer.
var gitAcceptDelays = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

var gitAcceptWithin = func() (d time.Duration) {
	for _, x := range gitAcceptDelays {
		d += x
	}
	return d
}()

// gitAccepts waits until GitHub's git service accepts tok for a push to
// repo: it asks for the receive-pack advertisement, the first request
// `git push` makes, signed in as git signs in with the token. 401, 403 and
// 404 are a token not yet propagated, checked again after the next of
// gitAcceptDelays, and ErrGitTokenUnaccepted once they run out. Any other
// answer, or none, doesn't say the token is refused, so it is handed out
// as minted and git reports what it meets.
func (c *Client) gitAccepts(ctx context.Context, repo, tok string) error {
	target := c.web + "/" + repo + ".git/info/refs?service=git-receive-pack"
	for i := 0; ; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil
		}
		req.SetBasicAuth("x-access-token", tok)
		req.Header.Set("User-Agent", "git/open-conduit")
		res, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		switch res.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		default:
			return nil
		}
		if i == len(gitAcceptDelays) {
			return fmt.Errorf("%w (HTTP %d after %s)", ErrGitTokenUnaccepted, res.StatusCode, gitAcceptWithin)
		}
		if err := c.sleep(ctx, gitAcceptDelays[i]); err != nil {
			return err
		}
	}
}

// sleep waits d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// GitIdentity is who git commits as for a GitHub App: its bot user's login
// and the noreply address GitHub links to that user, so the commits show
// the bot's name and avatar.
type GitIdentity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// GitIdentity is the identity of the App GitToken mints from (gitApp). The
// App's slug comes from GET /app with its JWT and its bot user's id from GET
// /users/<slug>[bot]; both are looked up once.
func (c *Client) GitIdentity(ctx context.Context, repo string) (GitIdentity, error) {
	app, err := c.who.Load().gitApp()
	if err != nil {
		return GitIdentity{}, err
	}
	return app.identity(ctx, repo)
}

// WriterBot is the bot login (`<slug>[bot]`) this connection's writes go
// out as when they go out as a GitHub App: the bot App, else the sign-in
// App. A token connection has none (ErrStaticToken): it writes as the
// token's user. The login is looked up once.
func (c *Client) WriterBot(ctx context.Context, repo string) (string, error) {
	app, ok := c.who.Load().write.(*appToken)
	if !ok {
		return "", ErrStaticToken
	}
	ident, err := app.identity(ctx, repo)
	return ident.Name, err
}

// GitBot reports whether git works as the App's bot in the runs of this
// connection's repositories (connection git "bot").
func (c *Client) GitBot() bool { return c.who.Load().gitBot }

// RevokeToken revokes an installation token GitToken minted, signed in as
// the token itself. A token GitHub no longer knows is already revoked.
func (c *Client) RevokeToken(ctx context.Context, token string) error {
	_, err := c.raw(ctx, "Bearer "+token, http.MethodDelete, "/installation/token", nil, nil)
	if IsStatus(err, http.StatusUnauthorized) {
		return nil
	}
	return err
}

// maxRepoPages bounds how far OwnerRepos reads a token's repositories.
const maxRepoPages = 20

// ErrBrokeredRepos is OwnerRepos's refusal for an App behind a broker: the
// broker mints tokens only for a repository named up front.
var ErrBrokeredRepos = errors.New("github: an App behind a broker can't list repositories")

// Identity is who the connection signs in as: a user's login, or an App's
// bot login.
func (c *Client) Identity(ctx context.Context) (string, error) {
	if a, ok := c.who.Load().read.(*appToken); ok {
		jwt, err := a.jwt(ctx)
		if err != nil {
			return "", err
		}
		var app struct {
			Slug string `json:"slug"`
		}
		if err := a.appCall(ctx, jwt, http.MethodGet, "/app", nil, &app); err != nil {
			return "", err
		}
		return app.Slug + "[bot]", nil
	}
	var u rawUser
	if _, err := c.call(ctx, false, "", http.MethodGet, "/user", nil, &u); err != nil {
		return "", err
	}
	return u.Login, nil
}

// accountFor is how long Account keeps its answer, since a rotated token can be
// another account's, and refusedFor how long it keeps a refusal, so a
// connection whose sign-in is broken isn't asked about at every comment.
const (
	accountFor = time.Hour
	refusedFor = time.Minute
)

// Account is the login this connection's writes go out as: its App's bot (the
// bot App's when it has one), else its token's user.
func (c *Client) Account(ctx context.Context) (string, error) {
	who := c.who.Load()
	who.mu.Lock()
	login, err, age := who.account, who.refusal, c.now().Sub(who.readAt)
	who.mu.Unlock()
	if login != "" && age < accountFor || err != nil && age < refusedFor {
		return login, err
	}
	if app, ok := who.write.(*appToken); ok {
		login, err = app.bot(ctx)
	} else {
		login, err = c.tokenUser(ctx)
	}
	if err != nil {
		login = ""
	}
	if !passes(err) {
		who.mu.Lock()
		who.account, who.refusal, who.readAt = login, err, c.now()
		who.mu.Unlock()
	}
	return login, err
}

// tokenUser is the login a static token acts as. GitHub refuses an
// installation's token (GitHub Actions', say) GET /user, but GraphQL tells it
// who it is.
func (c *Client) tokenUser(ctx context.Context) (string, error) {
	var u rawUser
	_, err := c.call(ctx, false, "", http.MethodGet, "/user", nil, &u)
	if IsStatus(err, http.StatusForbidden) {
		var out struct {
			Viewer rawUser `json:"viewer"`
		}
		if c.graphql(ctx, false, "", "query{viewer{login}}", nil, &out) == nil && out.Viewer.Login != "" {
			return out.Viewer.Login, nil
		}
	}
	if err == nil && u.Login == "" {
		err = fmt.Errorf("%w: the token's user has no login", errUnreadable)
	}
	return u.Login, err
}

// OwnerRepos lists owner's repositories the connection can reach, by full
// name, up to limit, and reports whether more were left out.
func (c *Client) OwnerRepos(ctx context.Context, owner string, limit int) ([]string, bool, error) {
	if a, ok := c.who.Load().read.(*appToken); ok {
		return a.ownerRepos(ctx, owner, limit)
	}
	out := []string{}
	for n := 1; n <= maxRepoPages; n++ {
		items, more, err := page[rawRepoName](ctx, c, "", "/user/repos?sort=full_name", n, 100)
		if err != nil {
			return nil, false, err
		}
		for _, r := range items {
			if o, _, _ := strings.Cut(r.FullName, "/"); strings.EqualFold(o, owner) {
				if len(out) == limit {
					return out, true, nil
				}
				out = append(out, r.FullName)
			}
		}
		if !more {
			return out, false, nil
		}
	}
	return out, true, nil
}

type rawRepoName struct {
	FullName string `json:"full_name"`
}

// ownerRepos lists the repositories an App's installation on owner covers,
// with a token that can read metadata alone and is revoked afterwards.
func (a *appToken) ownerRepos(ctx context.Context, owner string, limit int) ([]string, bool, error) {
	if a.brokered() {
		return nil, false, ErrBrokeredRepos
	}
	jwt, err := a.jwt(ctx)
	if err != nil {
		return nil, false, err
	}
	var inst struct {
		ID int64 `json:"id"`
	}
	if err = a.appCall(ctx, jwt, http.MethodGet, "/users/"+url.PathEscape(owner)+"/installation", nil, &inst); err != nil {
		return nil, false, err
	}
	var t struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	body := map[string]any{"permissions": map[string]string{"metadata": "read"}}
	if err = a.appCall(ctx, jwt, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", inst.ID), body, &t); err != nil {
		return nil, false, err
	}
	if t.Token == "" {
		return nil, false, ErrCredential
	}
	a.c.tr.budgets.installation(t.Token, a.c.api, inst.ID, t.ExpiresAt, a.c.now())
	defer func() { _ = a.c.RevokeToken(context.WithoutCancel(ctx), t.Token) }()
	out := []string{}
	for n := 1; n <= maxRepoPages; n++ {
		var res struct {
			Repositories []rawRepoName `json:"repositories"`
		}
		if _, err = a.c.raw(ctx, "Bearer "+t.Token, http.MethodGet, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", n), nil, &res); err != nil {
			return nil, false, err
		}
		for _, r := range res.Repositories {
			if len(out) == limit {
				return out, true, nil
			}
			out = append(out, r.FullName)
		}
		if len(res.Repositories) < 100 {
			return out, false, nil
		}
	}
	return out, true, nil
}

// hasBot reports whether writes go out as a bot App rather than the reader.
func (c *Client) hasBot() bool {
	who := c.who.Load()
	return who.write != who.read
}

// budget is what the reader's calls on repo are counted against.
func (c *Client) budget(ctx context.Context, repo string) (string, error) {
	tok, err := c.who.Load().read.token(ctx, repo)
	if err != nil {
		return "", err
	}
	return c.tr.budgets.of(tokenDigest(tok)), nil
}

// spareFrom is when the daemon may next read repo for itself, zero for now: it
// waits while GitHub limits the reader or little of its allowance is left. A
// credential that can't be read is left for the read to report.
func (c *Client) spareFrom(ctx context.Context, repo string) time.Time {
	budget, err := c.budget(ctx, repo)
	if err != nil {
		return time.Time{}
	}
	return c.tr.budgets.spareFrom(budget, c.now())
}

// PausedUntil reports an active rate-limit pause.
func (c *Client) PausedUntil() (time.Time, bool) { return c.tr.PausedUntil() }

// call makes one API call as the reader (or writer) of repo, signing in again
// once after a 401.
func (c *Client) call(ctx context.Context, write bool, repo, method, path string, body, out any) (*http.Response, error) {
	who := c.who.Load()
	src := who.read
	if write {
		src = who.write
	}
	var res *http.Response
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		var tok string
		if tok, err = src.token(ctx, repo); err != nil {
			return nil, err
		}
		res, err = c.raw(ctx, "Bearer "+tok, method, path, body, out)
		if attempt == 0 && IsStatus(err, http.StatusUnauthorized) {
			src.invalidate(repo)
			continue
		}
		break
	}
	return res, err
}

// raw performs one request with an explicit Authorization header value.
func (c *Client) raw(ctx context.Context, authorization, method, path string, body, out any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	target := path
	if !strings.HasPrefix(path, "http://") && !strings.HasPrefix(path, "https://") {
		target = c.api + path
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-Github-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "open-conduit")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		var limit *RateLimitError
		if errors.As(err, &limit) {
			return nil, limit
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("github: %s %s: transport failure", method, redactPath(path))
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		// Not wrapped: the client's own time limit reads as the caller's
		// context ending, which it isn't.
		return res, fmt.Errorf("github: reading response: %v", err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		var e struct {
			Message string            `json:"message"`
			Errors  []json.RawMessage `json:"errors"`
		}
		_ = json.Unmarshal(data, &e)
		// A 422 says why in errors, as strings ("Can not approve your own
		// pull request") or objects with a message.
		parts := []string{e.Message}
		for _, raw := range e.Errors {
			var text string
			var obj struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(raw, &text) != nil && json.Unmarshal(raw, &obj) == nil {
				text = obj.Message
			}
			if text != "" {
				parts = append(parts, text)
			}
		}
		msg := strings.Join(strings.Fields(strings.Join(parts, ": ")), " ")
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return res, &StatusError{Status: res.StatusCode, Message: msg, Accepted: res.Header.Get(acceptedHeader)}
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return res, fmt.Errorf("%w: decoding %s: %w", errUnreadable, redactPath(path), err)
		}
	}
	return res, nil
}

func redactPath(path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		return path[:i]
	}
	return path
}

var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// page reads one page of a list endpoint and reports whether another follows.
func page[T any](ctx context.Context, c *Client, repo, path string, n, perPage int) ([]T, bool, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var items []T
	res, err := c.call(ctx, false, repo, http.MethodGet, fmt.Sprintf("%s%sper_page=%d&page=%d", path, sep, perPage, n), nil, &items)
	if err != nil {
		return nil, false, err
	}
	more := len(items) >= perPage
	if res != nil {
		if link := res.Header.Get("Link"); link != "" {
			more = nextLink.MatchString(link)
		}
	}
	return items, more, nil
}

// all reads every page (bounded) of a list endpoint. An unfinished listing is
// an error, never a short successful answer.
func all[T any](ctx context.Context, c *Client, repo, path string) ([]T, error) {
	var out []T
	for n := 1; n <= 100; n++ {
		items, more, err := page[T](ctx, c, repo, path, n, 100)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		if !more {
			return out, nil
		}
	}
	return nil, fmt.Errorf("%w: listing exceeds the page bound", errUnreadable)
}

// ---- API shapes -----------------------------------------------------------

type rawUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

type rawLabel struct {
	Name string `json:"name"`
}

type rawIssue struct {
	Number      int              `json:"number"`
	Title       string           `json:"title"`
	Body        string           `json:"body"`
	HTMLURL     string           `json:"html_url"`
	User        rawUser          `json:"user"`
	Association string           `json:"author_association"`
	Labels      []rawLabel       `json:"labels"`
	State       string           `json:"state"`
	StateReason string           `json:"state_reason"`
	CreatedAt   time.Time        `json:"created_at"`
	UpdatedAt   time.Time        `json:"updated_at"`
	ClosedAt    *time.Time       `json:"closed_at"`
	PullRequest *json.RawMessage `json:"pull_request"`
	Milestone   *struct {
		Title string `json:"title"`
	} `json:"milestone"`
	Assignees []rawUser `json:"assignees"`
	Type      *struct {
		Name string `json:"name"`
	} `json:"type"`
	// pushed is as on rawPull.
	pushed string
}

type rawComment struct {
	ID             int64      `json:"id"`
	Association    string     `json:"author_association"`
	User           rawUser    `json:"user"`
	Body           string     `json:"body"`
	HTMLURL        string     `json:"html_url"`
	IssueURL       string     `json:"issue_url"`
	PullRequestURL string     `json:"pull_request_url"`
	CreatedAt      *time.Time `json:"created_at"`
	UpdatedAt      *time.Time `json:"updated_at"`
	SubmittedAt    *time.Time `json:"submitted_at"`
	Path           string     `json:"path"`
	Line           *int       `json:"line"`
	OriginalLine   *int       `json:"original_line"`
	InReplyTo      int64      `json:"in_reply_to_id"`
	State          string     `json:"state"`
	CommitID       string     `json:"commit_id"`
	// OriginalCommitID is the commit an inline comment was made on. Unlike
	// commit_id and line, which follow the PR's head, it and original_line
	// never change.
	OriginalCommitID string `json:"original_commit_id"`
	// pushed is as on rawPull.
	pushed string
}

type rawPull struct {
	Number int `json:"number"`
	// NodeID is the PR's GraphQL ID, which changing its draft state needs.
	NodeID      string     `json:"node_id"`
	Title       string     `json:"title"`
	Body        string     `json:"body"`
	HTMLURL     string     `json:"html_url"`
	State       string     `json:"state"`
	Draft       bool       `json:"draft"`
	Merged      bool       `json:"merged"`
	MergedAt    *time.Time `json:"merged_at"`
	ClosedAt    *time.Time `json:"closed_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	User        rawUser    `json:"user"`
	Association string     `json:"author_association"`
	Labels      []rawLabel `json:"labels"`
	Head        struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
		// Repo is the head's repository: null once a fork is deleted.
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
	// ChangedFiles is on a single PR's read only.
	ChangedFiles int `json:"changed_files"`
	// Mergeable is only on a single PR's read (and webhook bodies), never
	// on the list; nil while GitHub is still working it out.
	Mergeable *bool `json:"mergeable"`
	// MergeableState is GitHub's account of whether the PR merges under
	// the repository's rules (clean, blocked, behind, dirty, draft,
	// unstable, unknown), on a single PR's read only.
	MergeableState string `json:"mergeable_state"`
	// pushed is where the API reads this same item, a path in the
	// repository, on one a webhook's body brought; "" on one the API gave
	// (normalizer.association).
	pushed string
}

// rawFile is one file of a PR's changes or of a comparison. Patch is empty
// for a binary file and for one GitHub finds too large to show.
type rawFile struct {
	Filename  string `json:"filename"`
	Previous  string `json:"previous_filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Patch     string `json:"patch"`
}

// rawCommit is a commit, with the files it changed when it is read by
// itself.
type rawCommit struct {
	SHA     string `json:"sha"`
	HTMLURL string `json:"html_url"`
	Commit  struct {
		Message string `json:"message"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
		Committer struct {
			Date time.Time `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
	// Author is the GitHub user of the commit's author, if it has one.
	Author  *rawUser `json:"author"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
	Files []rawFile `json:"files"`
}

func (c rawCommit) author() string {
	if c.Author != nil && c.Author.Login != "" {
		return c.Author.Login
	}
	return c.Commit.Author.Name
}

func (c rawCommit) size() int { return len(c.Commit.Message) + pullDiff{files: c.Files}.size() }

// rawTree is a directory at a commit. Truncated is true when it holds more
// than GitHub lists at once (100,000 entries or 7 MB).
type rawTree struct {
	Tree      []rawTreeEntry `json:"tree"`
	Truncated bool           `json:"truncated"`
}

type rawTreeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

type rawCheckRun struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	HTMLURL     string     `json:"html_url"`
	DetailsURL  string     `json:"details_url"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	App         struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	} `json:"app"`
	Suite struct {
		ID         int64  `json:"id"`
		HeadBranch string `json:"head_branch"`
	} `json:"check_suite"`
	// until is the check suite whose end is this run's, for one that stands
	// for a workflow run (commitChecks); 0 for one that ends by itself.
	until int64
}

type rawStatus struct {
	ID        int64      `json:"id"`
	Context   string     `json:"context"`
	State     string     `json:"state"`
	TargetURL string     `json:"target_url"`
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
}

type rawIssueEvent struct {
	ID        int64     `json:"id"`
	Event     string    `json:"event"`
	CreatedAt time.Time `json:"created_at"`
}

// ---- reads ----------------------------------------------------------------

func repoPath(repo, format string, args ...any) string {
	return "/repos/" + repo + fmt.Sprintf(format, args...)
}

// transferred turns the 301 GitHub answers for an issue moved to another
// repository into the 410 it answers for a deleted one: either way the issue
// is gone from repo, and everything that reads issues treats it so. A renamed
// repository answers 301 for all its issues, which are not gone, so the
// repository is asked too, and err stands when it has moved itself.
func (c *Client) transferred(ctx context.Context, repo string, err error) error {
	if !IsStatus(err, http.StatusMovedPermanently) {
		return err
	}
	if _, repoErr := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, ""), nil, nil); IsStatus(repoErr, http.StatusMovedPermanently) {
		return err
	} else if repoErr != nil {
		return repoErr
	}
	return &StatusError{Status: http.StatusGone, Message: "the issue was transferred to another repository"}
}

// Issue reads one issue (or the issue face of a PR). One transferred to
// another repository is a 410.
func (c *Client) Issue(ctx context.Context, repo string, n int) (rawIssue, error) {
	var i rawIssue
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/issues/%d", n), nil, &i)
	return i, c.transferred(ctx, repo, err)
}

// CollaboratorPermission reads a user's permission on a repository: admin,
// write, read or none (GitHub folds maintain into write, triage into read
// and a custom role into its base). It is answered from the repository's
// own access, which a body's author_association reflects only for public
// org membership.
func (c *Client) CollaboratorPermission(ctx context.Context, repo, login string) (string, error) {
	var out struct {
		Permission string `json:"permission"`
	}
	if _, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/collaborators/%s/permission", url.PathEscape(login)), nil, &out); err != nil {
		return "", err
	}
	return strings.ToLower(out.Permission), nil
}

// Association reads the author_association of the issue, PR, comment or review
// at a path in repo, as GitHub gives it to this connection.
func (c *Client) Association(ctx context.Context, repo, item string) (string, error) {
	var out struct {
		Association string `json:"author_association"`
	}
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "%s", item), nil, &out)
	return out.Association, err
}

// Pull reads one pull request.
func (c *Client) Pull(ctx context.Context, repo string, n int) (rawPull, error) {
	var p rawPull
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/pulls/%d", n), nil, &p)
	return p, err
}

// reopenings lists an issue's reopened events in time order.
func (c *Client) reopenings(ctx context.Context, repo string, n int) ([]rawIssueEvent, error) {
	events, err := all[rawIssueEvent](ctx, c, repo, repoPath(repo, "/issues/%d/events", n))
	if err != nil {
		return nil, c.transferred(ctx, repo, err)
	}
	var out []rawIssueEvent
	for _, e := range events {
		if e.Event == "reopened" {
			out = append(out, e)
		}
	}
	return out, nil
}

// Reviews lists a PR's reviews.
func (c *Client) Reviews(ctx context.Context, repo string, n int) ([]rawComment, error) {
	return all[rawComment](ctx, c, repo, repoPath(repo, "/pulls/%d/reviews", n))
}

// checkState reads the newest run of each check on a commit
// (newestCheckRuns) and its combined statuses. A
// fine-grained personal access token cannot be granted the Checks permission,
// so GitHub refuses check runs with an ordinary 403. Then the commit's GitHub
// Actions workflow runs (Actions: read) stand in for its check runs; when
// those are refused as well, the commit's runs could not be read at all, and
// only its statuses are known. from says which happened (RunsFrom*,
// RunsUnreadable). A rate limit is never treated as a refusal.
// Either refusal is of the repository's, whatever the commit, so refused
// keeps one for each.
func (c *Client) checkState(ctx context.Context, repo, sha string, refused *refusals) (runs []rawCheckRun, statuses []rawStatus, from string, err error) {
	from = RunsFromCheckRuns
	if err = refused.ask(repo+" check runs", func() (err error) { runs, err = c.checkRuns(ctx, repo, sha); return err }); err == nil {
		runs, err = c.newestCheckRuns(ctx, repo, sha, runs)
	} else if IsStatus(err, http.StatusForbidden) {
		from = RunsFromWorkflows
		var list []workflowRun
		if err = refused.ask(repo+" workflow runs", func() (err error) { list, err = c.workflowRuns(ctx, repo, sha); return err }); refusedRead(err) {
			err, from = nil, RunsUnreadable
		}
		for _, w := range newestWorkflowRuns(list) {
			runs = append(runs, w.checkRun())
		}
	}
	if err != nil {
		return nil, nil, "", err
	}
	var status struct {
		Statuses []rawStatus `json:"statuses"`
	}
	if _, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/commits/%s/status", url.PathEscape(sha)), nil, &status); err != nil {
		return nil, nil, "", err
	}
	return runs, status.Statuses, from, nil
}

func (c *Client) checkRuns(ctx context.Context, repo, sha string) ([]rawCheckRun, error) {
	var runs []rawCheckRun
	for n := 1; n <= 20; n++ {
		var pageRuns struct {
			TotalCount int           `json:"total_count"`
			CheckRuns  []rawCheckRun `json:"check_runs"`
		}
		if _, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/commits/%s/check-runs?per_page=100&page=%d", url.PathEscape(sha), n), nil, &pageRuns); err != nil {
			return nil, err
		}
		runs = append(runs, pageRuns.CheckRuns...)
		if len(pageRuns.CheckRuns) < 100 || len(runs) >= pageRuns.TotalCount {
			break
		}
		if n == 20 {
			return nil, fmt.Errorf("%w: check runs exceed the page bound", errUnreadable)
		}
	}
	return runs, nil
}

// workflowRuns reads every GitHub Actions workflow run on a head commit.
func (c *Client) workflowRuns(ctx context.Context, repo, sha string) ([]workflowRun, error) {
	var runs []workflowRun
	for n := 1; n <= 20; n++ {
		var page struct {
			TotalCount int           `json:"total_count"`
			Runs       []workflowRun `json:"workflow_runs"`
		}
		if _, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/actions/runs?head_sha=%s&per_page=100&page=%d", url.QueryEscape(sha), n), nil, &page); err != nil {
			return nil, err
		}
		runs = append(runs, page.Runs...)
		if len(page.Runs) < 100 || len(runs) >= page.TotalCount {
			break
		}
		if n == 20 {
			return nil, fmt.Errorf("%w: workflow runs exceed the page bound", errUnreadable)
		}
	}
	return runs, nil
}

// pullsForCommit lists the PRs whose head (or history) includes sha.
func (c *Client) pullsForCommit(ctx context.Context, repo, sha string) ([]rawPull, error) {
	return all[rawPull](ctx, c, repo, repoPath(repo, "/commits/%s/pulls", url.PathEscape(sha)))
}

// onBranch reports whether sha is in branch's history in repo: the branch's
// head is sha or a descendant of it. A commit only in a fork (a fork PR
// whose branch shares the name) is not, and nor is one on an unknown branch.
func (c *Client) onBranch(ctx context.Context, repo, branch, sha string) (bool, error) {
	var out struct {
		Status string `json:"status"`
	}
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/compare/%s...%s", url.PathEscape(branch), url.PathEscape(sha)), nil, &out)
	if IsStatus(err, http.StatusNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The sha is behind or at the branch head, so the branch contains it.
	return out.Status == "identical" || out.Status == "behind", nil
}

// IssueComments lists an issue's (or PR conversation's) comments.
func (c *Client) IssueComments(ctx context.Context, repo string, n int, since time.Time) ([]rawComment, error) {
	path := repoPath(repo, "/issues/%d/comments", n)
	if !since.IsZero() {
		path += "?since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	}
	return all[rawComment](ctx, c, repo, path)
}

// Reactions reads the reaction counts on an issue comment.
func (c *Client) Reactions(ctx context.Context, repo string, commentID int64) (map[string]int, error) {
	var out struct {
		Reactions map[string]any `json:"reactions"`
	}
	if _, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/issues/comments/%d", commentID), nil, &out); err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for k, v := range out.Reactions {
		if n, ok := v.(float64); ok && k != "total_count" && k != "url" {
			counts[k] = int(n)
		}
	}
	return counts, nil
}

// ---- writes ---------------------------------------------------------------

// EditLabels adds and removes issue labels as the writer. Removing a label the
// issue does not carry is not an error; both operations are idempotent.
func (c *Client) EditLabels(ctx context.Context, repo string, n int, add, remove []string) error {
	if len(add) > 0 {
		if _, err := c.call(ctx, true, repo, http.MethodPost, repoPath(repo, "/issues/%d/labels", n), map[string][]string{"labels": add}, nil); err != nil {
			return err
		}
	}
	for _, l := range remove {
		_, err := c.call(ctx, true, repo, http.MethodDelete, repoPath(repo, "/issues/%d/labels/%s", n, url.PathEscape(l)), nil, nil)
		if err != nil && !IsStatus(err, http.StatusNotFound) {
			return err
		}
	}
	return nil
}

// PostedComment identifies a comment created by Comment.
type PostedComment struct {
	ID  int64  `json:"id"`
	URL string `json:"html_url"`
}

// Comment posts an issue/PR conversation comment as the writer. Callers must
// include a discoverable marker: a lost response cannot be retried blindly.
func (c *Client) Comment(ctx context.Context, repo string, n int, body string) (PostedComment, error) {
	var out PostedComment
	_, err := c.call(ctx, true, repo, http.MethodPost, repoPath(repo, "/issues/%d/comments", n), map[string]string{"body": body}, &out)
	return out, err
}

// commentPath is the API path of a conversation comment, or of an inline
// review comment (KindReviewComment).
func commentPath(repo, kind string, id int64) string {
	if kind == KindReviewComment {
		return repoPath(repo, "/pulls/comments/%d", id)
	}
	return repoPath(repo, "/issues/comments/%d", id)
}

// CommentByID reads one comment of the given kind.
func (c *Client) CommentByID(ctx context.Context, repo, kind string, id int64) (rawComment, error) {
	var out rawComment
	_, err := c.call(ctx, false, repo, http.MethodGet, commentPath(repo, kind, id), nil, &out)
	return out, err
}

// EditComment replaces a comment's body as the writer. Callers keep the
// marker the comment carries.
func (c *Client) EditComment(ctx context.Context, repo, kind string, id int64, body string) error {
	_, err := c.call(ctx, true, repo, http.MethodPatch, commentPath(repo, kind, id), map[string]string{"body": body}, nil)
	return err
}

// React acknowledges a comment with a reaction. GitHub returns the existing
// reaction for a repeat, so retries are idempotent and need no marker. Kinds:
// issue/pull_request conversation comments and inline review comments.
func (c *Client) React(ctx context.Context, repo, kind string, commentID int64, content string) error {
	if kind == KindReview {
		return nil // reviews have no reactions endpoint
	}
	_, err := c.call(ctx, true, repo, http.MethodPost, commentPath(repo, kind, commentID)+"/reactions", map[string]string{"content": content}, nil)
	return err
}

func parseNumber(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil && n > 0
}
