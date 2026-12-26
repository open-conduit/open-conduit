package github

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// cacheSize bounds the GET answers kept for conditional requests, and
// cacheBytes what their bodies take: a listing of a repository's files is
// up to 7 MB, and there is one for each commit read. Both are for each client
// that shares them (answers).
const (
	cacheSize  = 4096
	cacheBytes = 128 << 20
)

// RateLimitError means GitHub rate limited the credential; calls made with it
// are refused locally until Until, without reaching the network.
type RateLimitError struct {
	Until     time.Time
	Secondary bool
}

func (e *RateLimitError) Error() string {
	kind := "primary"
	if e.Secondary {
		kind = "secondary"
	}
	return fmt.Sprintf("github %s rate limit until %s", kind, e.Until.UTC().Format(time.RFC3339))
}

// maxBudgetTokens bounds the tokens Budgets remembers the installation of.
const maxBudgetTokens = 4096

// maxUsedBudgets bounds the budgets one client remembers calling on.
const maxUsedBudgets = 256

// Budgets is what GitHub's rate limits are counted against, shared by every
// client of one extension: an App's installation, whichever of its tokens made
// the call, or a plain token on its own. Credentials are held by digest only.
// What was read on a budget is kept here too, so that entries on the same one
// pay for an answer once between them.
type Budgets struct {
	mu     sync.Mutex
	tokens map[string]budgetToken
	// paused are the limits no counter's headers tell of (limited).
	paused     map[string]*RateLimitError
	allowances map[string]map[string]allowance // by budget and endpoint
	// spent is what each budget's counters have counted (spending), and since
	// when the first answer came.
	spent map[string][]*spent
	since time.Time

	kept    *answers
	commits commits
}

type budgetToken struct {
	budget  string
	expires time.Time
}

// NewBudgets returns an empty set of budgets.
func NewBudgets() *Budgets {
	return &Budgets{tokens: map[string]budgetToken{}, paused: map[string]*RateLimitError{}, allowances: map[string]map[string]allowance{}, spent: map[string][]*spent{},
		kept: &answers{order: list.New(), cache: map[string]*list.Element{}}}
}

// signedInAs is what kind of credential draws on budget, for doctor.
func signedInAs(budget string) string {
	if of, ok := strings.CutPrefix(budget, "installation "); ok {
		return "App installation " + of[strings.LastIndexByte(of, ' ')+1:]
	}
	return "token"
}

// installation records that token draws on installation id of the App API at
// api, until it expires.
func (b *Budgets) installation(token, api string, id int64, expires, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.tokens) >= maxBudgetTokens {
		for k, t := range b.tokens {
			if !now.Before(t.expires) {
				delete(b.tokens, k)
			}
		}
		if len(b.tokens) >= maxBudgetTokens {
			b.tokens = map[string]budgetToken{}
		}
	}
	b.tokens[tokenDigest(token)] = budgetToken{budget: "installation " + api + " " + strconv.FormatInt(id, 10), expires: expires}
}

// of is the budget a credential digest draws on.
func (b *Budgets) of(cred string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t, ok := b.tokens[cred]; ok {
		return t.budget
	}
	return cred
}

// transport sits under every call. GETs to the API are conditional, so an
// unchanged poll returns 304 and does not count against the rate limit. Once a
// budget is rate limited (primary reset or secondary Retry-After) calls on it
// are refused until the limit lifts, whichever of its tokens they carry; a
// primary limit is of one counter, and stops only what is counted there.
type transport struct {
	base    http.RoundTripper
	apiHost string
	now     func() time.Time
	budgets *Budgets
	// connection is ClientOptions.Connection.
	connection string

	mu sync.Mutex
	// used are the budgets this client has called on, for its doctor line.
	used map[string]bool
}

// answers are the GET answers the clients of one Budgets keep, by budget and
// URL, for the next client to ask with. Each client brings room for its own,
// so that many entries polled each minute don't push each other's out.
type answers struct {
	mu      sync.Mutex
	clients int
	order   *list.List
	cache   map[string]*list.Element
	bytes   int // of the bodies in cache
}

func (a *answers) join() { a.mu.Lock(); a.clients++; a.mu.Unlock() }

func (a *answers) leave() { a.mu.Lock(); a.clients--; a.mu.Unlock() }

type cached struct {
	key    string
	etag   string
	status int
	header http.Header
	body   []byte
	// portable says etag is the digest revalidationTag computes, so the tag
	// for another token of the same budget can be worked out from body.
	portable bool
	weak     bool
}

func newTransport(base http.RoundTripper, apiHost string, now func() time.Time, budgets *Budgets) *transport {
	if base == nil {
		base = http.DefaultTransport
	}
	if budgets == nil {
		budgets = NewBudgets()
	}
	t := &transport{base: base, apiHost: apiHost, now: now, budgets: budgets, used: map[string]bool{}}
	budgets.kept.join()
	runtime.AddCleanup(t, (*answers).leave, budgets.kept)
	return t
}

// revalidationTag is the ETag GitHub gives body for this request's headers.
// GitHub's tag covers the Accept, Authorization and Cookie headers, so a
// rotated token gets a different tag for an unchanged response, and sending
// the old one is a full-price 200. GitHub doesn't document this: store only
// marks an answer portable when the tag it came with matches this digest, and
// a wrong guess costs what no guess would, a 200.
func revalidationTag(h http.Header, body []byte) string {
	sum := sha256.New()
	for _, name := range []string{"Accept", "Authorization", "Cookie"} {
		for _, v := range h.Values(name) {
			sum.Write([]byte(v))
			sum.Write([]byte{':'})
		}
	}
	sum.Write(body)
	return hex.EncodeToString(sum.Sum(nil))
}

// etagFor is the tag to revalidate c with on req.
func (c *cached) etagFor(req *http.Request) string {
	if !c.portable {
		return c.etag
	}
	tag := `"` + revalidationTag(req.Header, c.body) + `"`
	if c.weak {
		tag = "W/" + tag
	}
	return tag
}

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16])
}

// bearer is the token a request carries.
func bearer(req *http.Request) string {
	auth := req.Header.Get("Authorization")
	if _, t, ok := strings.Cut(auth, " "); ok {
		return t
	}
	return auth
}

func credential(req *http.Request) string { return tokenDigest(bearer(req)) }

// revoking is a token's own revocation, which GitHub doesn't take off the
// allowance (seen on a real App, #1610) and which must still go out during a
// pause, or the token stays live until it expires.
func revoking(req *http.Request) bool {
	return req.Method == http.MethodDelete && strings.HasSuffix(req.URL.Path, "/installation/token")
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	cred := t.budgets.of(credential(req))
	t.mu.Lock()
	if len(t.used) >= maxUsedBudgets && !t.used[cred] {
		// An App's JWTs each count as one, so this set must not grow forever.
		clear(t.used)
	}
	t.used[cred] = true
	t.mu.Unlock()
	to := endpoint(req.URL)
	if limit := t.budgets.limited(cred, to, t.now()); limit != nil && !revoking(req) {
		return nil, limit
	}
	key := cred + " " + req.URL.String()
	conditional := req.Method == http.MethodGet && req.URL.Host == t.apiHost && req.Header.Get("If-None-Match") == ""
	var hit *cached
	if conditional {
		if hit = t.budgets.kept.lookup(key); hit != nil {
			etag := hit.etagFor(req)
			req = req.Clone(req.Context())
			req.Header.Set("If-None-Match", etag)
		}
	}
	res, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if limit := t.answered(req, res, cred, to); limit != nil {
		res.Body.Close()
		if limit.Secondary || t.budgets.limited(cred, to, t.now()) == nil {
			t.pause(cred, limit)
		}
		return nil, limit
	}
	if !conditional {
		return res, nil
	}
	if res.StatusCode == http.StatusNotModified && hit != nil {
		res.Body.Close()
		return hit.response(req), nil
	}
	etag := res.Header.Get("ETag")
	if res.StatusCode != http.StatusOK || etag == "" {
		return res, nil
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	res.Body.Close()
	if err != nil {
		return nil, err
	}
	tag, weak := strings.CutPrefix(etag, "W/")
	portable := tag == `"`+revalidationTag(req.Header, body)+`"`
	t.budgets.kept.store(&cached{key: key, etag: etag, status: res.StatusCode, header: res.Header.Clone(), body: body, portable: portable, weak: weak})
	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
}

// answered notes where res says the counter of req's budget stands, and
// returns the limit GitHub refused req for, nil for none. What it says to an
// App signed in as itself isn't kept: each JWT is a budget of its own that is
// soon gone, and many would push out the ones that last.
func (t *transport) answered(req *http.Request, res *http.Response, budget, to string) *RateLimitError {
	limit := t.rateLimited(res)
	a, ok := allowanceIn(res.Header)
	if token := bearer(req); ok && token != "" && !strings.HasPrefix(token, jwtHeader+".") && req.URL.Host == t.apiHost {
		t.budgets.note(budget, asked{endpoint: to, connection: t.connection, purpose: purposeOf(req.Context()),
			counted: limit == nil && res.StatusCode != http.StatusNotModified && !revoking(req)}, a, t.now())
	}
	return limit
}

// fetching carries a fetch (Client.openFetch), whose redirects leave GitHub:
// it keeps and refuses nothing, and only notes what GitHub's API answers.
type fetching struct{ t *transport }

func (f fetching) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := f.t.base.RoundTrip(req)
	if err == nil {
		f.t.answered(req, res, f.t.budgets.of(credential(req)), endpoint(req.URL))
	}
	return res, err
}

func (c *cached) response(req *http.Request) *http.Response {
	return &http.Response{Status: strconv.Itoa(c.status) + " " + http.StatusText(c.status), StatusCode: c.status,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: c.header.Clone(),
		Body: io.NopCloser(bytes.NewReader(c.body)), ContentLength: int64(len(c.body)), Request: req}
}

func (a *answers) lookup(key string) *cached {
	a.mu.Lock()
	defer a.mu.Unlock()
	el, ok := a.cache[key]
	if !ok {
		return nil
	}
	a.order.MoveToFront(el)
	return el.Value.(*cached)
}

func (a *answers) store(c *cached) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if el, ok := a.cache[c.key]; ok {
		a.forget(el)
	}
	if len(c.body) > cacheBytes {
		return
	}
	a.cache[c.key] = a.order.PushFront(c)
	a.bytes += len(c.body)
	for a.order.Len() > a.clients*cacheSize || a.bytes > a.clients*cacheBytes {
		a.forget(a.order.Back())
	}
}

// forget drops one kept answer. a.mu is held.
func (a *answers) forget(el *list.Element) {
	c := el.Value.(*cached)
	a.order.Remove(el)
	delete(a.cache, c.key)
	a.bytes -= len(c.body)
}

func (t *transport) pause(budget string, limit *RateLimitError) {
	b := t.budgets
	b.mu.Lock()
	defer b.mu.Unlock()
	if prev, ok := b.paused[budget]; ok && t.now().Before(prev.Until) && !limit.Until.After(prev.Until) {
		return
	}
	out := *limit
	b.paused[budget] = &out
}

// PausedUntil reports the latest active pause on a budget this client has
// called on (for doctor).
func (t *transport) PausedUntil() (time.Time, bool) {
	t.mu.Lock()
	used := make([]string, 0, len(t.used))
	for k := range t.used {
		used = append(used, k)
	}
	t.mu.Unlock()
	var until time.Time
	for _, k := range used {
		if l := t.budgets.limited(k, "", t.now()); l != nil && l.Until.After(until) {
			until = l.Until
		}
	}
	return until, !until.IsZero()
}

// rateLimited recognizes GitHub's primary and secondary rate limits. A 403
// that is neither (no access, say) stays an ordinary error with its body.
func (t *transport) rateLimited(res *http.Response) *RateLimitError {
	if res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusTooManyRequests {
		return nil
	}
	now := t.now()
	var until time.Time
	secondary := false
	if s := res.Header.Get("Retry-After"); s != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			until, secondary = now.Add(time.Duration(secs)*time.Second), true
		}
	}
	if until.IsZero() && res.Header.Get("X-Ratelimit-Remaining") == "0" {
		if secs, err := strconv.ParseInt(res.Header.Get("X-Ratelimit-Reset"), 10, 64); err == nil {
			until = time.Unix(secs, 0)
		}
	}
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(data))
	var body struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &body)
	if until.IsZero() && (res.StatusCode == http.StatusTooManyRequests || strings.Contains(strings.ToLower(body.Message), "rate limit")) {
		// A 429 is a limit whatever else it says. GitHub's advice when a
		// secondary limit gives no duration: wait a minute.
		until, secondary = now.Add(time.Minute), true
	}
	if until.IsZero() {
		return nil
	}
	if !until.After(now) {
		until = now.Add(time.Second)
	}
	return &RateLimitError{Until: until, Secondary: secondary}
}
