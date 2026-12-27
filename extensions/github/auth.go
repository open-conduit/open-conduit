package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SecretFunc resolves a connection secret by name (a key of the connection's
// secret_refs) immediately before use. Implementations must not log values.
type SecretFunc func(ctx context.Context, name string) (string, error)

// ErrCredential is returned for missing/invalid credentials; it never carries
// secret material or provider error text.
var ErrCredential = errors.New("github credential unavailable")

// tokenSource hands out a bearer token for calls on a repo ("" = app itself).
type tokenSource interface {
	token(ctx context.Context, repo string) (string, error)
	invalidate(repo string)
}

// staticToken resolves a token secret lazily and again after a 401, so a
// rotated reference (or `cmd:gh auth token`) is picked up without restart.
type staticToken struct {
	secrets SecretFunc
	name    string
	mu      sync.Mutex
	tok     string
}

func (s *staticToken) token(ctx context.Context, _ string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok != "" {
		return s.tok, nil
	}
	if s.secrets == nil {
		return "", ErrCredential
	}
	v, err := s.secrets(ctx, s.name)
	if err != nil || strings.TrimSpace(v) == "" {
		return "", ErrCredential
	}
	s.tok = strings.TrimSpace(v)
	return s.tok, nil
}

func (s *staticToken) invalidate(string) {
	s.mu.Lock()
	s.tok = ""
	s.mu.Unlock()
}

// appToken is a GitHub App: an RS256 JWT for the app itself and installation
// tokens per repository, cached until five minutes before they expire.
//
// The calls that authenticate as the App (appCall) go to api: GitHub's API,
// or a broker the operator runs (connection app_api_url). With a broker, id
// and the key are the daemon's own, which the broker registered: it checks
// the JWT, limits the daemon to its installations and makes the call to
// GitHub with the App's real key. Every call with an installation token
// goes to GitHub either way.
type appToken struct {
	id      string
	secrets SecretFunc
	keyName string
	api     string
	c       *Client

	mu    sync.Mutex
	key   *rsa.PrivateKey
	inst  map[string]int64
	cache map[string]cachedToken
	ident GitIdentity
}

type cachedToken struct {
	tok     string
	expires time.Time
}

func newAppToken(id string, secrets SecretFunc, keyName, api string, c *Client) *appToken {
	return &appToken{id: id, secrets: secrets, keyName: keyName, api: strings.TrimRight(api, "/"), c: c, inst: map[string]int64{}, cache: map[string]cachedToken{}}
}

// appCall is one call authenticated as the App itself, sent to a.api.
func (a *appToken) appCall(ctx context.Context, jwt, method, path string, body, out any) error {
	_, err := a.c.raw(ctx, "Bearer "+jwt, method, a.api+path, body, out)
	return err
}

// parseKey reads an App's PEM private key. It also takes the key as two
// stores hand back a multi-line value: hex (macOS Keychain's `security
// find-generic-password -w`, which is how a `keyring:` reference reads it
// there) and with its line breaks written as `\n` (an environment variable).
func parseKey(text string) (*rsa.PrivateKey, error) {
	text = strings.TrimSpace(text)
	if !strings.Contains(text, "-----BEGIN") {
		if raw, err := hex.DecodeString(text); err == nil {
			text = strings.TrimSpace(string(raw))
		}
	}
	if !strings.Contains(text, "\n") {
		text = strings.ReplaceAll(text, `\n`, "\n")
	}
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, ErrCredential
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, ErrCredential
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, ErrCredential
	}
	return rk, nil
}

func (a *appToken) privateKey(ctx context.Context) (*rsa.PrivateKey, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.key != nil {
		return a.key, nil
	}
	if a.secrets == nil {
		return nil, ErrCredential
	}
	pemText, err := a.secrets(ctx, a.keyName)
	if err != nil {
		return nil, ErrCredential
	}
	if a.key, err = parseKey(pemText); err != nil {
		return nil, err
	}
	return a.key, nil
}

// jwtHeader begins every token jwt signs.
var jwtHeader = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))

// jwt signs a short-lived token that authenticates as the app itself.
func (a *appToken) jwt(ctx context.Context) (string, error) {
	key, err := a.privateKey(ctx)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	now := a.c.now()
	claims, _ := json.Marshal(map[string]any{"iat": now.Add(-60 * time.Second).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": a.id})
	unsigned := jwtHeader + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", ErrCredential
	}
	return unsigned + "." + enc.EncodeToString(sig), nil
}

// installation is the App's installation on repo, looked up once.
func (a *appToken) installation(ctx context.Context, jwt, repo string) (int64, error) {
	a.mu.Lock()
	id, ok := a.inst[repo]
	a.mu.Unlock()
	if ok {
		return id, nil
	}
	var inst struct {
		ID int64 `json:"id"`
	}
	if err := a.appCall(ctx, jwt, http.MethodGet, "/repos/"+repo+"/installation", nil, &inst); err != nil {
		return 0, fmt.Errorf("github app installation for %s: %w", repo, err)
	}
	a.mu.Lock()
	a.inst[repo] = inst.ID
	a.mu.Unlock()
	return inst.ID, nil
}

// brokered reports whether the App's calls go to a broker (app_api_url).
func (a *appToken) brokered() bool { return a.api != a.c.api }

// cacheKey is what a's installation token for repo is cached under: the
// installation, whose token covers every repository it is installed on,
// or for a brokered App the one repository its token is minted for.
func (a *appToken) cacheKey(id int64, repo string) string {
	if a.brokered() {
		return "repo:" + strings.ToLower(repo)
	}
	return strconv.FormatInt(id, 10)
}

// token is the installation token calls on repo are made with. With a
// local key it covers the whole installation, which the daemon could mint
// anyway. A brokered App's names repo alone: the broker limits the daemon
// to its repositories, and an installation shared with other daemons
// covers theirs too, so it refuses a mint that names none.
func (a *appToken) token(ctx context.Context, repo string) (string, error) {
	if repo == "" && a.brokered() {
		// A brokered App's JWT is the daemon's, which GitHub doesn't take.
		return "", ErrCredential
	}
	jwt, err := a.jwt(ctx)
	if err != nil || repo == "" {
		return jwt, err
	}
	id, err := a.installation(ctx, jwt, repo)
	if err != nil {
		return "", err
	}
	key := a.cacheKey(id, repo)
	a.mu.Lock()
	cached, ok := a.cache[key]
	a.mu.Unlock()
	if ok && cached.expires.Sub(a.c.now()) > 5*time.Minute {
		return cached.tok, nil
	}
	var t struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	var body any
	if a.brokered() {
		_, name, _ := strings.Cut(repo, "/")
		body = map[string]any{"repositories": []string{name}}
	}
	if err := a.appCall(ctx, jwt, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", id), body, &t); err != nil {
		return "", fmt.Errorf("github installation token for %s: %w", repo, err)
	}
	if t.Token == "" {
		return "", ErrCredential
	}
	a.mu.Lock()
	a.cache[key] = cachedToken{t.Token, t.ExpiresAt}
	a.mu.Unlock()
	a.c.tr.budgets.installation(t.Token, a.c.api, id, t.ExpiresAt, a.c.now())
	return t.Token, nil
}

// permissions reads the App installation's permissions on repo afresh
// (GET /repos/<repo>/installation as the App), so a permission the owner
// has just granted counts at once: pull_requests → write, contents → read.
// GET /repos/<repo> can't answer this: GitHub gives an installation token
// a user-role permissions object there that is all false.
func (a *appToken) permissions(ctx context.Context, repo string) (map[string]string, error) {
	jwt, err := a.jwt(ctx)
	if err != nil {
		return nil, err
	}
	var inst struct {
		ID          int64             `json:"id"`
		Permissions map[string]string `json:"permissions"`
	}
	if err := a.appCall(ctx, jwt, http.MethodGet, "/repos/"+repo+"/installation", nil, &inst); err != nil {
		return nil, fmt.Errorf("github app installation for %s: %w", repo, err)
	}
	return inst.Permissions, nil
}

func (a *appToken) invalidate(repo string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if id, ok := a.inst[repo]; ok {
		delete(a.cache, a.cacheKey(id, repo))
	}
	delete(a.cache, contentsKey(repo))
	delete(a.inst, repo)
	a.key = nil
}

// gitPermissions is what every git token is minted with: contents: write.
// GitToken adds what the execution's granted operations need
// (gitOpPermissions).
var gitPermissions = map[string]string{"contents": "write"}

// readPermissions is what a fetch token is minted with: read-only access
// to the files, issues and pull requests (and their attachments) of the
// one repository a link is under.
var readPermissions = map[string]string{"contents": "read", "issues": "read", "pull_requests": "read"}

// contentsPermissions is what a token for a repository read_repos lists is
// minted with, whether git reads it or an operation does.
var contentsPermissions = map[string]string{"contents": "read"}

// contentsKey is what contentsToken's token for repo is cached under.
func contentsKey(repo string) string { return "contents:" + strings.ToLower(repo) }

// contentsToken is a token that can read repo's contents and do nothing else,
// there or anywhere (contentsPermissions). It is a's own to hand out again
// while it lasts, as token's are, and never leaves the host.
func (a *appToken) contentsToken(ctx context.Context, repo string) (string, error) {
	a.mu.Lock()
	cached, ok := a.cache[contentsKey(repo)]
	a.mu.Unlock()
	if ok && cached.expires.Sub(a.c.now()) > 5*time.Minute {
		return cached.tok, nil
	}
	tok, expires, err := a.scoped(ctx, repo, contentsPermissions)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	a.cache[contentsKey(repo)] = cachedToken{tok, expires}
	a.mu.Unlock()
	return tok, nil
}

// scoped mints an installation token for one repository with only perms
// (gitPermissions for git, readPermissions for a fetch): it is never
// cached here, so the caller owns it and revokes it
// (revokeInstallationToken).
func (a *appToken) scoped(ctx context.Context, repo string, perms map[string]string) (string, time.Time, error) {
	return a.scopedTo(ctx, []string{repo}, perms)
}

// scopedTo is scoped for several repositories of one owner (a comment
// attachment's tracker and code repository) in one token. The
// installation is the first repository's.
func (a *appToken) scopedTo(ctx context.Context, repos []string, perms map[string]string) (string, time.Time, error) {
	repo := repos[0]
	owner, _, _ := strings.Cut(repo, "/")
	var names []string
	for _, r := range repos {
		o, name, _ := strings.Cut(r, "/")
		if !strings.EqualFold(o, owner) {
			return "", time.Time{}, fmt.Errorf("github scoped token: %s and %s have different owners", repo, r)
		}
		names = append(names, name)
	}
	jwt, err := a.jwt(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	id, err := a.installation(ctx, jwt, repo)
	if err != nil {
		return "", time.Time{}, err
	}
	body := map[string]any{"repositories": names, "permissions": perms}
	var t struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := a.appCall(ctx, jwt, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", id), body, &t); err != nil {
		return "", time.Time{}, fmt.Errorf("github scoped token for %s: %w", repo, err)
	}
	if t.Token == "" {
		return "", time.Time{}, ErrCredential
	}
	a.c.tr.budgets.installation(t.Token, a.c.api, id, t.ExpiresAt, a.c.now())
	return t.Token, t.ExpiresAt, nil
}

// identity is the App's bot user as git's author and committer, looked up
// once: the slug from GET /app (as the App), then the bot user's id from
// GET /users/<slug>[bot] (with an installation token for repo).
func (a *appToken) identity(ctx context.Context, repo string) (GitIdentity, error) {
	a.mu.Lock()
	ident := a.ident
	a.mu.Unlock()
	if ident.Name != "" {
		return ident, nil
	}
	login, err := a.bot(ctx)
	if err != nil {
		return GitIdentity{}, err
	}
	tok, err := a.token(ctx, repo)
	if err != nil {
		return GitIdentity{}, err
	}
	var user struct {
		ID int64 `json:"id"`
	}
	if _, err := a.c.raw(ctx, "Bearer "+tok, http.MethodGet, "/users/"+url.PathEscape(login), nil, &user); err != nil {
		return GitIdentity{}, fmt.Errorf("github app bot user: %w", err)
	}
	if user.ID == 0 {
		return GitIdentity{}, errors.New("github app bot user: no id")
	}
	ident = GitIdentity{Name: login, Email: fmt.Sprintf("%d+%s@users.noreply.%s", user.ID, login, a.c.host)}
	a.mu.Lock()
	a.ident = ident
	a.mu.Unlock()
	return ident, nil
}

// bot is the App's bot login, `<slug>[bot]`, which GitHub says without the
// App being installed anywhere.
func (a *appToken) bot(ctx context.Context) (string, error) {
	jwt, err := a.jwt(ctx)
	if err != nil {
		return "", err
	}
	var app struct {
		Slug string `json:"slug"`
	}
	if err := a.appCall(ctx, jwt, http.MethodGet, "/app", nil, &app); err != nil {
		return "", fmt.Errorf("github app: %w", err)
	}
	if app.Slug == "" || strings.ContainsAny(app.Slug, "/?#%\n\x00<>") {
		return "", fmt.Errorf("%w: the app has no slug", errUnreadable)
	}
	return app.Slug + "[bot]", nil
}
