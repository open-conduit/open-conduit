package github

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// clientRoom is what the GET answers kept for conditional requests may take
// for each client that shares them (answers), and totalRoom for them all.
// Most are about one commit and never asked for again, so on a busy repository
// they fill whatever room there is: without these limits they alone outgrow a
// machine with 512 MB, which then kills the extension or the daemon (#1674).
// Packed, clientRoom holds over 100 MB of GitHub's JSON.
const (
	clientRoom = 8 << 20
	totalRoom  = 64 << 20
)

// maxReadToKeep is the longest body read whole to be kept. A longer one goes
// to its caller as it comes.
const maxReadToKeep = 64 << 20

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
// so that many entries polled each minute don't push each other's out, until
// they reach totalRoom between them.
type answers struct {
	mu      sync.Mutex
	clients int
	order   *list.List
	cache   map[string]*list.Element
	bytes   int // what the answers in cache weigh
}

func (a *answers) join() { a.mu.Lock(); a.clients++; a.mu.Unlock() }

func (a *answers) leave() { a.mu.Lock(); a.clients--; a.mu.Unlock() }

// room is what the answers may weigh now. a.mu is held.
func (a *answers) room() int { return min(a.clients*clientRoom, totalRoom) }

// cached is one answer, packed: GitHub's JSON says the same things over and
// over, and takes a tenth of the room or less. The header is packed with the
// body because a short answer's is most of it.
type cached struct {
	key    string
	etag   string
	status int
	packed []byte // the header as it is sent, then the body, gzipped
	header int    // bytes of packed that are the header, once unpacked
	body   int    // and the body
	// portable says etag is the digest revalidationTag computes, so the tag
	// for another token of the same budget can be worked out from the body.
	portable bool
	weak     bool
}

// cachedOverhead is roughly what keeping an answer takes besides its text: the
// cached itself, its place in the order and its slot in the map.
const cachedOverhead = 200

// weight is roughly the bytes keeping c takes.
func (c *cached) weight() int { return len(c.key) + len(c.etag) + len(c.packed) + cachedOverhead }

// packers are gzip writers to use again: each takes about half a megabyte.
var packers = sync.Pool{New: func() any {
	w, err := gzip.NewWriterLevel(nil, gzip.BestSpeed)
	if err != nil {
		panic(err) // only for a level that doesn't exist
	}
	return w
}}

// pack gives c its header and body to keep.
func (c *cached) pack(header http.Header, body []byte) {
	var head, out bytes.Buffer
	_ = header.Write(&head) // neither a Buffer nor a gzip.Writer on one fails
	head.WriteString("\r\n")
	c.header, c.body = head.Len(), len(body)
	w := packers.Get().(*gzip.Writer)
	defer packers.Put(w)
	w.Reset(&out)
	_, _ = w.Write(head.Bytes())
	_, _ = w.Write(body)
	_ = w.Close()
	w.Reset(io.Discard)                 // so the pool doesn't keep out
	c.packed = bytes.Clone(out.Bytes()) // without the room out grew
}

// unpack returns c's header as it was sent, and its body to read.
func (c *cached) unpack() ([]byte, io.Reader, error) {
	r, err := gzip.NewReader(bytes.NewReader(c.packed))
	if err != nil {
		return nil, nil, fmt.Errorf("github: reading a kept answer: %w", err)
	}
	head := make([]byte, c.header)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, nil, fmt.Errorf("github: reading a kept answer: %w", err)
	}
	return head, r, nil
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
func revalidationTag(h http.Header, body io.Reader) (string, error) {
	sum := sha256.New()
	for _, name := range []string{"Accept", "Authorization", "Cookie"} {
		for _, v := range h.Values(name) {
			sum.Write([]byte(v))
			sum.Write([]byte{':'})
		}
	}
	if _, err := io.Copy(sum, body); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// etagFor is the tag to revalidate c with on req.
func (c *cached) etagFor(req *http.Request) (string, error) {
	if !c.portable {
		return c.etag, nil
	}
	_, body, err := c.unpack()
	if err != nil {
		return "", err
	}
	tag, err := revalidationTag(req.Header, body)
	if err != nil {
		return "", err
	}
	tag = `"` + tag + `"`
	if c.weak {
		tag = "W/" + tag
	}
	return tag, nil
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
			etag, err := hit.etagFor(req)
			if err != nil {
				return nil, err
			}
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
		return hit.response(req)
	}
	etag := res.Header.Get("ETag")
	if res.StatusCode != http.StatusOK || etag == "" {
		return res, nil
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxReadToKeep+1))
	if err != nil {
		res.Body.Close()
		return nil, err
	}
	if len(body) > maxReadToKeep {
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), res.Body), res.Body}
		return res, nil
	}
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(body))
	digest, err := revalidationTag(req.Header, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	tag, weak := strings.CutPrefix(etag, "W/")
	c := &cached{key: key, etag: etag, status: res.StatusCode, portable: tag == `"`+digest+`"`, weak: weak}
	c.pack(res.Header, body)
	t.budgets.kept.store(c)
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

// response is c as the answer to req, its body unpacked as it is read.
func (c *cached) response(req *http.Request) (*http.Response, error) {
	head, body, err := c.unpack()
	if err != nil {
		return nil, err
	}
	header, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(head))).ReadMIMEHeader()
	if err != nil {
		return nil, fmt.Errorf("github: reading a kept answer: %w", err)
	}
	return &http.Response{Status: strconv.Itoa(c.status) + " " + http.StatusText(c.status), StatusCode: c.status,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header(header),
		Body: io.NopCloser(body), ContentLength: int64(c.body), Request: req}, nil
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
	if c.weight() > clientRoom {
		return
	}
	a.cache[c.key] = a.order.PushFront(c)
	a.bytes += c.weight()
	for a.bytes > a.room() {
		a.forget(a.order.Back())
	}
}

// forget drops one kept answer. a.mu is held.
func (a *answers) forget(el *list.Element) {
	c := el.Value.(*cached)
	a.order.Remove(el)
	delete(a.cache, c.key)
	a.bytes -= c.weight()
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
