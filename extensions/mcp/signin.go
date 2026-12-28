package mcp

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Sign-ins. An entry whose server takes only an OAuth sign-in names, in
// oauth_secret, a secret that holds one: a person's, made through the host's
// sign-in routes (extension.SignInProvider), before or after the entry exists.
// The whole of it is one stored secret (grant), which the bridge replaces each
// time it renews the access token, so nothing of it is anywhere else. What
// doctor and the list of sign-ins say comes from a record beside it that holds
// no secret (signInRecord).
//
// A refresh token is often good for one use, so only one process at a time may
// renew a sign-in: it holds the lease in the record while it reads the secret,
// uses it and stores what it got. Calls in one process wait for the one
// renewal under way.

const (
	// SignInServer is the sign-in's name within the package.
	SignInServer = "server"
	// SignInsNamespace holds each sign-in's record, by name.
	SignInsNamespace = Name + ".sign_ins"
	// SignInsTask notes which entry uses which sign-in, and forgets those
	// long unused.
	SignInsTask = Name + "-sign-ins"
	// CodeSignIn is what a call is refused with while somebody has to sign in
	// again.
	CodeSignIn = "sign_in_needed"

	grantSchema = "mcp.sign_in.v1"
)

const (
	// pendingFor is how long a person has to sign in.
	pendingFor = 10 * time.Minute
	// unusedFor is how long a sign-in is kept while no entry names it. Taking
	// an entry out of the config is no reason to disconnect anybody, who may
	// be about to put it in another scope.
	unusedFor = 28 * 24 * time.Hour
	// renewWait bounds one renewal, and leaseFor how long one that never
	// finished keeps others out.
	renewWait = 45 * time.Second
	leaseFor  = time.Minute
	// renewEarly is how long before it ends an access token is renewed, or a
	// tenth of its life when that is sooner.
	renewEarly = time.Minute
	// renewAgain is how soon after a renewal a server's refusal of the new
	// token is taken for a refusal of the sign-in.
	renewAgain = time.Minute
)

// leasePause is how often a process looks whether another has finished.
var leasePause = 100 * time.Millisecond

// SignInHost is what sign-ins ask of Open Conduit besides.
type SignInHost interface {
	EventHost
	extension.KeptSecrets
}

// grant is a sign-in as it is stored.
type grant struct {
	Schema string `json:"schema"`
	// Name is the stored secret it is kept under, and ID this sign-in's own,
	// random and new each time a person completes one. An entry's secret may
	// say any name, so what it may use is found by ID, which only the sign-in
	// itself tells (signedIn).
	Name string `json:"name"`
	ID   string `json:"id,omitempty"`
	// Saved orders the versions of it.
	Saved int64 `json:"saved"`
	service
	Access  string        `json:"access,omitempty"`
	Refresh string        `json:"refresh,omitempty"`
	Expires time.Time     `json:"expires,omitzero"`
	Life    time.Duration `json:"life,omitempty"`
	// Ended says why it no longer works.
	Ended   string   `json:"ended,omitempty"`
	Pending *pending `json:"pending,omitempty"`
}

// pending is a sign-in a person has been sent to make.
type pending struct {
	service
	State       string           `json:"state"`
	Verifier    string           `json:"verifier"`
	Redirect    string           `json:"redirect"`
	NamesIssuer bool             `json:"names_issuer,omitempty"`
	Expires     time.Time        `json:"expires"`
	By          extension.Caller `json:"by,omitzero"`
}

func parseGrant(raw string) (grant, bool) {
	var g grant
	return g, json.Unmarshal([]byte(raw), &g) == nil && g.Schema == grantSchema && g.Name != ""
}

func (g grant) works() bool { return g.ID != "" && g.Ended == "" && g.Access != "" }

func (g grant) expiring(now time.Time) bool {
	if g.Expires.IsZero() {
		return false
	}
	early := renewEarly
	if g.Life > 0 {
		early = min(early, g.Life/10)
	}
	return !now.Before(g.Expires.Add(-early))
}

// signInRecord is what is known of a sign-in without reading it.
type signInRecord struct {
	URL string `json:"url"`
	// ID is the completed sign-in's (grant.ID).
	ID    string           `json:"id,omitempty"`
	Since time.Time        `json:"since"`
	At    time.Time        `json:"at,omitzero"`
	By    extension.Caller `json:"by,omitzero"`
	// Pending is when a sign-in under way runs out.
	Pending time.Time `json:"pending,omitzero"`
	// Problem is why somebody has to sign in again, and Wants the scopes the
	// server asked for that it wasn't given.
	Problem string   `json:"problem,omitempty"`
	Wants   []string `json:"wants,omitempty"`
	// Entries are those that use it, by session key, and Unused is since when
	// none has, zero for one that none ever did.
	Entries []string  `json:"entries,omitempty"`
	Unused  time.Time `json:"unused,omitzero"`
	// Lease is whoever is changing the secret now.
	Lease      string    `json:"lease,omitempty"`
	LeaseUntil time.Time `json:"lease_until,omitzero"`
}

// signInError is a sign-in that no longer works. Whatever was asked of the
// server wasn't done.
type signInError struct{ why string }

func (e *signInError) Error() string {
	return "somebody has to sign in to the MCP server again: " + e.why + ". Nothing was run. An admin can put it right with open-conduit extension sign-in NAME (open-conduit doctor names it)"
}

// unreached is the refusal of a call that a sign-in, or the server, stopped.
func unreached(err error, what string) error {
	var ended *signInError
	if errors.As(err, &ended) {
		return refuse(CodeSignIn, ended.Error())
	}
	return refuse("server_unavailable", what+": "+limit(err.Error()))
}

// signIns are the sign-ins the bridge has read, by ID.
type signIns struct {
	mu   sync.Mutex
	held map[string]*heldGrant
}

type heldGrant struct {
	g grant
	// unsaved says g is newer than the store, which couldn't be written.
	unsaved bool
	// renewing is the renewal under way, closed once it is over with err.
	renewing chan struct{}
	err      error
	// renewed is when g's access token was renewed here.
	renewed time.Time
	// problem says the record names one.
	problem bool
}

// saw takes a sign-in as it was just read, unless a newer one is held.
func (x *signIns) saw(g grant) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.held == nil {
		x.held = map[string]*heldGrant{}
	}
	e := x.held[g.ID]
	if e == nil {
		// Whether its record names a problem isn't known: the first answer
		// the server gives clears one.
		x.held[g.ID] = &heldGrant{g: g, problem: true}
	} else if g.Saved > e.g.Saved {
		e.g, e.unsaved = g, false
	}
}

func (x *signIns) forget(name string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	maps.DeleteFunc(x.held, func(_ string, e *heldGrant) bool { return e.g.Name == name })
}

// keep forgets every sign-in but those the records say are current, and any
// still being renewed.
func (x *signIns) keep(records map[string]signInRecord) {
	x.mu.Lock()
	defer x.mu.Unlock()
	maps.DeleteFunc(x.held, func(id string, e *heldGrant) bool { return e.renewing == nil && records[e.g.Name].ID != id })
}

// signedIn is a sign-in as one entry's connection uses it: the one whose ID
// the entry's secret holds, for the server at the entry's URL, and no other
// that is kept under the same name.
type signedIn struct {
	b             *Bridge
	h             SignInHost
	name, id, url string
}

func (s *signedIn) is(g grant) bool {
	return g.ID == s.id && g.Name == s.name && resourceOf(g.URL) == resourceOf(s.url)
}

// held is the sign-in as the bridge holds it, nil when it doesn't. The caller
// has locked signIns.
func (s *signedIn) held() *heldGrant {
	if e := s.b.signIns.held[s.id]; e != nil && s.is(e.g) {
		return e
	}
	return nil
}

// notKept is why an entry can't use the sign-in its secret holds.
const notKept = "the sign-in the entry's secret holds has been removed or replaced"

// token is an access token that works, as far as is known: the one held, or a
// new one when it is about to end or is the one the server refused.
func (s *signedIn) token(ctx context.Context, refused string) (string, error) {
	x := &s.b.signIns
	for waited := false; ; waited = true {
		x.mu.Lock()
		e := s.held()
		if e == nil {
			x.mu.Unlock()
			return "", &signInError{notKept}
		}
		now := s.b.o.Now()
		usable := e.g.works() && e.g.Access != refused
		switch {
		case e.g.Ended != "":
			defer x.mu.Unlock()
			return "", &signInError{e.g.Ended}
		case usable && !e.g.expiring(now):
			defer x.mu.Unlock()
			return e.g.Access, nil
		case waited && e.renewing == nil:
			// The renewal didn't work, for a reason that may pass.
			defer x.mu.Unlock()
			if usable && (e.g.Expires.IsZero() || now.Before(e.g.Expires)) {
				return e.g.Access, nil
			}
			if e.err == nil {
				return "", errors.New("the sign-in couldn't be renewed")
			}
			return "", e.err
		case refused != "" && e.g.Access == refused && !e.renewed.IsZero() && now.Sub(e.renewed) < renewAgain:
			x.mu.Unlock()
			return "", s.rejected(ctx, "the server refuses the sign-in though it was just renewed", nil)
		}
		if e.renewing == nil {
			e.renewing, e.err = make(chan struct{}), nil
			// The renewal belongs to the sign-in, not to the call that needs
			// it: cut off between using a refresh token and storing the next,
			// it would lose both.
			go func(done chan struct{}) {
				defer close(done)
				rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewWait)
				defer cancel()
				err := s.renew(rctx, refused)
				x.mu.Lock()
				defer x.mu.Unlock()
				e.renewing, e.err = nil, err
			}(e.renewing)
		}
		done := e.renewing
		x.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// renew replaces the access token of the sign-in that was held, unless another
// process already has.
func (s *signedIn) renew(ctx context.Context, refused string) error {
	return s.b.withSignIn(ctx, s.h, s.name, func(g grant, found bool) error {
		if !found {
			s.b.signIns.forget(s.name)
			return &signInError{notKept}
		}
		if !s.is(g) {
			return &signInError{notKept}
		}
		s.b.signIns.saw(g)
		// What is held here is newer when the store couldn't be written.
		s.b.signIns.mu.Lock()
		if e := s.held(); e != nil && e.unsaved {
			g = e.g
		}
		s.b.signIns.mu.Unlock()
		if g.Ended != "" {
			return &signInError{g.Ended}
		}
		if g.works() && g.Access != refused && !g.expiring(s.b.o.Now()) {
			return nil // somebody else renewed it
		}
		if g.Refresh == "" {
			return s.end(ctx, g, "it has ended, and the service gave nothing to renew it with")
		}
		client, done := s.b.signInClient(g.service)
		defer done()
		t, err := exchange(ctx, client, g.service, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {g.Refresh}})
		var refusedIt *tokenError
		switch {
		case errors.As(err, &refusedIt) && refusedIt.ended:
			return s.end(ctx, g, "the service won't renew it (HTTP "+fmt.Sprint(refusedIt.status)+oauthCode(refusedIt.code)+")")
		case errors.As(err, &refusedIt):
			return errors.New("the sign-in couldn't be renewed: " + refusedIt.Error())
		case err != nil:
			return errors.New("the sign-in couldn't be renewed: the authorization server didn't answer")
		}
		g.took(t, s.b.o.Now())
		return s.b.saveGrant(ctx, s.h, g, true)
	})
}

// took puts what a token endpoint gave in the sign-in.
func (g *grant) took(t tokens, now time.Time) {
	g.Access, g.Life, g.Expires = t.Access, t.Life, time.Time{}
	if t.Life > 0 {
		g.Expires = now.Add(t.Life).UTC()
	}
	if t.Refresh != "" {
		g.Refresh = t.Refresh
	}
	if len(t.Scopes) > 0 {
		g.Scopes = t.Scopes
	}
}

// end records that a sign-in is over, and drops what it held.
func (s *signedIn) end(ctx context.Context, g grant, why string) error {
	g.Ended, g.Access, g.Refresh, g.Expires = why, "", "", time.Time{}
	_ = s.b.saveGrant(ctx, s.h, g, true)
	s.noteProblem(ctx, why, nil)
	return &signInError{why}
}

// rejected records that the server won't take the sign-in as it is, which its
// authorization server hasn't said is over.
func (s *signedIn) rejected(ctx context.Context, why string, wants []string) error {
	s.noteProblem(ctx, why, wants)
	return &signInError{why}
}

// answered notes that the server took the sign-in.
func (s *signedIn) answered(ctx context.Context) {
	x := &s.b.signIns
	x.mu.Lock()
	e := s.held()
	clear := e != nil && e.problem
	if clear {
		e.problem = false
	}
	x.mu.Unlock()
	if clear {
		_ = s.b.editRecord(ctx, s.h, s.name, func(r *signInRecord) bool {
			had := r.ID == s.id && r.Problem != ""
			if !had {
				return false
			}
			r.Problem, r.Wants = "", nil
			return true
		})
	}
}

// hide takes the sign-in's tokens out of what a server answered.
func (s *signedIn) hide(raw []byte) []byte {
	x := &s.b.signIns
	x.mu.Lock()
	defer x.mu.Unlock()
	if e := s.held(); e != nil {
		for _, t := range []string{e.g.Access, e.g.Refresh} {
			if len(t) >= 8 {
				raw = bytes.ReplaceAll(raw, []byte(t), []byte("[redacted]"))
			}
		}
	}
	return raw
}

func (s *signedIn) noteProblem(ctx context.Context, why string, wants []string) {
	s.b.signIns.mu.Lock()
	if e := s.held(); e != nil {
		e.problem = true
	}
	s.b.signIns.mu.Unlock()
	_ = s.b.editRecord(context.WithoutCancel(ctx), s.h, s.name, func(r *signInRecord) bool {
		if r.ID != s.id {
			return false
		}
		changed := r.Problem != why
		r.Problem = why
		for _, w := range wants {
			if !slices.Contains(r.Wants, w) {
				r.Wants, changed = append(r.Wants, w), true
			}
		}
		return changed
	})
}

var errUnchanged = errors.New("unchanged")

// editRecord changes a sign-in's record, if it has one and edit says it did.
func (b *Bridge) editRecord(ctx context.Context, h Host, name string, edit func(*signInRecord) bool) error {
	err := h.Update(ctx, SignInsNamespace, name, func(old []byte, found bool) ([]byte, error) {
		var r signInRecord
		if !found || json.Unmarshal(old, &r) != nil || !edit(&r) {
			return nil, errUnchanged
		}
		return json.Marshal(r)
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	return err
}

var errBusy = errors.New("another process is changing the sign-in")

// withSignIn runs fn with the sign-in as it is stored, while nobody else may
// change it. It makes the record when there is none, and leaves none behind
// for a sign-in fn didn't make.
func (b *Bridge) withSignIn(ctx context.Context, h SignInHost, name string, fn func(g grant, found bool) error) error {
	lease := randomText()
	take := func(old []byte, found bool) ([]byte, error) {
		r := signInRecord{Since: b.o.Now().UTC()}
		if found {
			if err := json.Unmarshal(old, &r); err != nil {
				return nil, err
			}
		}
		if r.Lease != "" && b.o.Now().Before(r.LeaseUntil) {
			return nil, errBusy
		}
		r.Lease, r.LeaseUntil = lease, b.o.Now().Add(leaseFor).UTC()
		return json.Marshal(r)
	}
	for {
		err := h.Update(ctx, SignInsNamespace, name, take)
		if err == nil {
			break
		}
		if !errors.Is(err, errBusy) {
			return fmt.Errorf("the sign-in couldn't be held: %w", err)
		}
		select {
		case <-time.After(leasePause):
		case <-ctx.Done():
			return errBusy
		}
	}
	defer func() {
		_ = h.Update(context.WithoutCancel(ctx), SignInsNamespace, name, func(old []byte, found bool) ([]byte, error) {
			var r signInRecord
			if !found || json.Unmarshal(old, &r) != nil || r.Lease != lease {
				return nil, errUnchanged
			}
			if r.URL == "" {
				return nil, nil
			}
			r.Lease, r.LeaseUntil = "", time.Time{}
			return json.Marshal(r)
		})
	}()
	g, found, err := readGrant(ctx, h, name)
	if err != nil {
		return err
	}
	return fn(g, found)
}

// readGrant is a sign-in as it is stored.
func readGrant(ctx context.Context, h SignInHost, name string) (g grant, found bool, err error) {
	raw, err := h.KeptSecret(ctx, name)
	if errors.Is(err, storage.ErrNotFound) {
		return grant{}, false, nil
	}
	if err != nil {
		return grant{}, false, errors.New("the stored sign-in couldn't be read: " + reasonOf(err))
	}
	g, ok := parseGrant(raw)
	if !ok {
		return grant{}, false, errors.New("the stored sign-in isn't one the bridge can read")
	}
	return g, true, nil
}

// saveGrant stores a sign-in and holds it. One that was renewed is held even
// when the store can't be written, since what was stored no longer works: it is
// stored at the next renewal, and lost if the process ends before.
func (b *Bridge) saveGrant(ctx context.Context, h SignInHost, g grant, renewed bool) error {
	g.Saved = max(b.o.Now().UnixNano(), g.Saved+1)
	raw, err := json.Marshal(g)
	if err != nil {
		return err
	}
	for range 3 {
		if err = h.KeepSecret(ctx, g.Name, string(raw)); err == nil || errors.Is(err, extension.ErrSecretTaken) || ctx.Err() != nil {
			break
		}
	}
	if err != nil && !renewed {
		return err
	}
	if g.ID == "" {
		return nil // nobody has completed it yet
	}
	b.signIns.saw(g)
	if renewed {
		b.signIns.mu.Lock()
		if e := b.signIns.held[g.ID]; e != nil {
			e.unsaved, e.renewed = err != nil, b.o.Now()
		}
		b.signIns.mu.Unlock()
	}
	return nil
}

// signInClient reaches a sign-in's services: public addresses only, as a typed
// URL's, or only loopback ones for a server on this machine, unless an entry
// an operator applied already named the server.
func (b *Bridge) signInClient(s service) (*http.Client, func()) {
	client := *b.o.HTTPClient
	if s.Trusted {
		return &client, func() {}
	}
	next := client.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	t := b.outward(next, onLoopback(s.URL))
	client.Transport = proxied{t}
	return &client, t.CloseIdleConnections
}

// proxied marks a request that goes through the package's proxy, whose own
// address isn't checked (outward).
type proxied struct{ t *http.Transport }

func (p proxied) RoundTrip(r *http.Request) (*http.Response, error) {
	if p.t.Proxy != nil {
		if u, err := p.t.Proxy(r); err == nil && u != nil {
			r = r.WithContext(context.WithValue(r.Context(), proxiedKey{}, true))
		}
	}
	return p.t.RoundTrip(r)
}

// SignInKind is the sign-in as the package declares it.
func SignInKind() extension.SignInKind {
	return extension.SignInKind{Name: SignInServer, Summary: "a person's OAuth sign-in to a remote MCP server, which an mcp-http entry uses through oauth_secret",
		Args: []extension.ProbeArg{
			{Name: "url", Summary: "the server's streamable HTTP endpoint, https; leave it out to sign in again to the same one"},
			{Name: "client_id", Summary: "a client registered at the service for this redirect address, or the https URL of a client metadata document that names it; most services need neither"},
			{Name: "client_secret", Summary: "the name of a secret given to the sign-in, for a registered client that has one"},
			{Name: "scopes", Summary: "the scopes to ask for, separated by spaces, in place of those the server names"},
		}}
}

func badSignIn(msg string) error { return refuse(extension.ProbeInvalidInput, msg) }

// StartSignIn finds how the server signs people in, and answers the page to
// send this one to.
func (b *Bridge) StartSignIn(ctx context.Context, h SignInHost, in extension.SignInStart) (extension.SignInPage, error) {
	if in.Kind != SignInServer {
		return extension.SignInPage{}, badSignIn("there is no such sign-in")
	}
	if err := extension.CheckSignInRedirect(in.Redirect); err != nil {
		return extension.SignInPage{}, badSignIn(err.Error())
	}
	given := oauthClient{ID: in.Args["client_id"]}
	if name := in.Args["client_secret"]; name != "" {
		if given.Secret = in.Secrets[name]; given.Secret == "" || given.ID == "" {
			return extension.SignInPage{}, badSignIn("client_secret names a secret given to the sign-in, and goes with client_id")
		}
	}
	// The services are asked before the sign-in is held, so that one still in
	// use can be renewed meanwhile.
	g, exists, err := readGrant(ctx, h, in.Name)
	if err != nil {
		return extension.SignInPage{}, signInRefusal("not_stored", reasonOf(err))
	}
	target := in.Args["url"]
	if target == "" && g.Pending != nil {
		target = g.Pending.URL
	}
	if target == "" {
		target = g.URL
	}
	if target == "" {
		return extension.SignInPage{}, badSignIn("give the server's url")
	}
	if err := checkURL(target); err != nil {
		return extension.SignInPage{}, badSignIn(problem(err))
	}
	again := exists && target == g.URL
	p := pending{service: service{URL: target, Trusted: b.applied(target)}, State: randomText(), Verifier: randomText(), Redirect: in.Redirect,
		Expires: b.o.Now().Add(pendingFor).UTC(), By: in.Caller}
	client, done := b.signInClient(p.service)
	defer done()
	f, err := discoverSignIn(ctx, client, target)
	if err != nil {
		return extension.SignInPage{}, err
	}
	p.Resource, p.Issuer, p.TokenURL, p.RevokeURL, p.NamesIssuer = f.resource, f.as.Issuer, f.as.Token, f.as.Revoke, f.as.NamesIssuer
	p.Scopes = slices.Clone(f.scopes)
	if own := strings.Fields(in.Args["scopes"]); len(own) > 0 {
		p.Scopes = own
	} else if again {
		// What the server has asked for since goes with what it was given.
		_ = b.editRecord(ctx, h, in.Name, func(r *signInRecord) bool {
			if len(r.Wants) > 0 {
				p.Scopes = slices.Concat(f.scopes, g.Scopes, r.Wants)
			}
			return false
		})
	}
	if len(p.Scopes) > 0 && slices.Contains(f.as.Scopes, "offline_access") {
		p.Scopes = append(p.Scopes, "offline_access")
	}
	slices.Sort(p.Scopes)
	p.Scopes = slices.Compact(p.Scopes)
	var earlier *oauthClient
	if again && g.Issuer == p.Issuer {
		switch {
		case given.ID == "" && g.Client.Given:
			given = g.Client
		case g.Ended == "":
			// One that ended may have because the service forgot the client.
			earlier = &g.Client
		}
	}
	if p.Client, err = chooseClient(ctx, client, f.as, given, earlier, in.Redirect, p.Scopes); err != nil {
		return extension.SignInPage{}, err
	}
	page, err := authorizeURL(f.as, p)
	if err != nil {
		return extension.SignInPage{}, err
	}
	err = b.withSignIn(ctx, h, in.Name, func(g grant, exists bool) error {
		if !exists {
			g = grant{Schema: grantSchema, Name: in.Name}
		}
		g.Pending = &p
		if err := b.saveGrant(ctx, h, g, false); err != nil {
			return unsaved(err)
		}
		return b.recordSignIn(ctx, h, in.Name, func(r *signInRecord) {
			if r.URL == "" {
				r.URL = target
			}
			r.Pending = p.Expires
		})
	})
	if err != nil {
		return extension.SignInPage{}, heldUp(err)
	}
	return extension.SignInPage{URL: page, State: p.State, Expires: p.Expires}, nil
}

// heldUp is a failure to change a sign-in as a refusal.
func heldUp(err error) error {
	var refused *extension.OperationError
	if errors.As(err, &refused) {
		return err
	}
	return signInRefusal("not_stored", "the sign-in couldn't be changed just now; try again")
}

func unsaved(err error) error {
	if errors.Is(err, extension.ErrSecretTaken) {
		return signInRefusal("secret_exists", "a stored secret already has this name; choose another")
	}
	return signInRefusal("not_stored", "the sign-in couldn't be stored: "+reasonOf(err))
}

// recordSignIn edits the record of a sign-in the caller holds.
func (b *Bridge) recordSignIn(ctx context.Context, h Host, name string, edit func(*signInRecord)) error {
	if err := b.editRecord(ctx, h, name, func(r *signInRecord) bool { edit(r); return true }); err != nil {
		return signInRefusal("not_stored", "the sign-in couldn't be recorded")
	}
	return nil
}

// applied reports whether an entry of the configuration names the URL.
func (b *Bridge) applied(target string) bool {
	return slices.ContainsFunc(b.looks(), func(l lookedAt) bool { return l.c.Type == HTTPType && l.cfg.URL == target })
}

// CompleteSignIn takes what a person's browser came back with.
func (b *Bridge) CompleteSignIn(ctx context.Context, h SignInHost, in extension.SignInReturn) (extension.SignIn, error) {
	q, err := url.ParseQuery(strings.TrimPrefix(in.Query, "?"))
	if err != nil {
		return extension.SignIn{}, badSignIn("query isn't a query string")
	}
	var out extension.SignIn
	err = b.withSignIn(ctx, h, in.Name, func(g grant, found bool) error {
		p := g.Pending
		if !found || p == nil || !b.o.Now().Before(p.Expires) || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(p.State)) != 1 {
			return signInRefusal(SignInExpired, "no sign-in under way matches; start it again")
		}
		// An answer from another issuer than the one the person was sent to
		// is an attack, so nothing it says is used or shown.
		if iss, named := q["iss"]; named && (len(iss) != 1 || iss[0] != p.Issuer) || !named && p.NamesIssuer {
			return signInRefusal(SignInFailed, "the answer didn't come from the authorization server the sign-in was started at")
		}
		fail := func(err error) error {
			// A code is good once, whatever came of it.
			g.Pending = nil
			if g.ID == "" {
				_ = h.DropSecret(ctx, g.Name)
				b.signIns.forget(g.Name)
				_ = b.editRecord(ctx, h, g.Name, func(r *signInRecord) bool { r.URL = ""; return true })
				return err
			}
			_ = b.saveGrant(ctx, h, g, false)
			_ = b.editRecord(ctx, h, g.Name, func(r *signInRecord) bool { r.Pending = time.Time{}; return true })
			return err
		}
		if q.Has("error") {
			return fail(signInRefusal(SignInDeclined, "the service didn't sign them in"+oauthCode(q.Get("error"))))
		}
		if q.Get("code") == "" {
			return badSignIn("query has no code: pass on the whole query string the browser came back with")
		}
		client, done := b.signInClient(p.service)
		defer done()
		t, err := exchange(ctx, client, p.service, url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "redirect_uri": {p.Redirect}, "code_verifier": {p.Verifier}})
		var refused *tokenError
		switch {
		case errors.As(err, &refused):
			return fail(signInRefusal(SignInFailed, refused.Error()))
		case err != nil:
			return fail(unreachedService(ctx, err, "the authorization server"))
		}
		old := g
		now := b.o.Now().UTC()
		g = grant{Schema: grantSchema, Name: in.Name, ID: randomText()[:16], Saved: old.Saved, service: p.service}
		g.took(t, now)
		if err := b.saveGrant(ctx, h, g, false); err != nil {
			revoke(ctx, client, g.service, g.Access, g.Refresh)
			return unsaved(err)
		}
		if old.Issuer != "" && old.Issuer != g.Issuer {
			b.giveUp(ctx, old)
		}
		out = extension.SignIn{Name: in.Name, Kind: SignInServer, Service: g.URL, State: extension.SignInReady, At: now, By: p.By}
		return b.recordSignIn(ctx, h, in.Name, func(r *signInRecord) {
			r.URL, r.ID, r.At, r.By, r.Pending, r.Problem, r.Wants = g.URL, g.ID, now, p.By, time.Time{}, "", nil
		})
	})
	if err != nil {
		return extension.SignIn{}, heldUp(err)
	}
	return out, nil
}

// giveUp revokes a sign-in where the service lets a client.
func (b *Bridge) giveUp(ctx context.Context, g grant) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	client, done := b.signInClient(g.service)
	defer done()
	revoke(ctx, client, g.service, g.Access, g.Refresh)
}

func (b *Bridge) records(ctx context.Context, h EventHost) (map[string]signInRecord, error) {
	rows, err := h.List(ctx, SignInsNamespace, "")
	if err != nil {
		return nil, err
	}
	out := map[string]signInRecord{}
	for _, row := range rows {
		var r signInRecord
		if json.Unmarshal(row.Value, &r) == nil && r.URL != "" {
			out[row.Key] = r
		}
	}
	return out, nil
}

// SignIns lists the sign-ins the bridge keeps.
func (b *Bridge) SignIns(ctx context.Context, h SignInHost) ([]extension.SignIn, error) {
	records, err := b.records(ctx, h)
	if err != nil {
		return nil, err
	}
	var out []extension.SignIn
	for _, name := range slices.Sorted(maps.Keys(records)) {
		r := records[name]
		s := extension.SignIn{Name: name, Kind: SignInServer, Service: r.URL, State: extension.SignInReady, Reason: r.Problem, At: r.At, By: r.By}
		switch {
		case r.At.IsZero():
			s.State = extension.SignInPending
		case r.Problem != "":
			s.State = extension.SignInEnded
		}
		out = append(out, s)
	}
	return out, nil
}

// ForgetSignIn revokes a sign-in and removes it.
func (b *Bridge) ForgetSignIn(ctx context.Context, h SignInHost, name string) error {
	err := b.withSignIn(ctx, h, name, func(g grant, found bool) error {
		if found {
			b.giveUp(ctx, g)
		}
		return b.dropSignIn(ctx, h, name)
	})
	if err != nil && !errors.Is(err, errBusy) {
		// One that can't be read can't be revoked, and is removed all the same.
		return b.dropSignIn(ctx, h, name)
	}
	return err
}

func (b *Bridge) dropSignIn(ctx context.Context, h SignInHost, name string) error {
	if err := h.DropSecret(ctx, name); err != nil {
		return signInRefusal("not_removed", "the stored sign-in couldn't be removed: "+reasonOf(err))
	}
	b.signIns.forget(name)
	return h.Update(ctx, SignInsNamespace, name, func([]byte, bool) ([]byte, error) { return nil, nil })
}

// TendSignIns notes which entry uses which sign-in, and forgets one that no
// entry has used for unusedFor, or that was never completed. An entry uses its
// sign-in for as long as the config has it, called or not.
func (b *Bridge) TendSignIns(ctx context.Context, h SignInHost) error {
	records, err := b.records(ctx, h)
	if err != nil || len(records) == 0 {
		return err
	}
	b.mu.Lock()
	generation := b.gen
	b.mu.Unlock()
	if generation == 0 {
		return nil // nothing is known of the entries yet
	}
	b.signIns.keep(records)
	uses := map[string]string{} // an entry's sign-in, as its secret names it now
	known := true
	for _, l := range b.looks() {
		if l.cfg.OAuthSecret == "" {
			continue
		}
		key := sessionKey(l.c.Scope, l.c.Entry)
		values, err := h.Secrets(ctx, l.c.Scope, l.cfg.OAuthSecret)
		if g, ok := parseGrant(values[l.cfg.OAuthSecret]); err == nil && ok && g.ID != "" && records[g.Name].ID == g.ID {
			uses[key] = g.Name
			continue
		}
		before := false
		for name, r := range records {
			if slices.Contains(r.Entries, key) {
				uses[key], before = name, true
			}
		}
		// An entry whose secret can't be read may use any of them.
		known = known && before
	}
	var errs []error
	for name, r := range records {
		if _, err := h.KeptSecret(ctx, name); errors.Is(err, storage.ErrNotFound) {
			// Somebody removed the secret itself.
			errs = append(errs, b.dropSignIn(ctx, h, name))
			continue
		}
		var entries []string
		for key, of := range uses {
			if of == name {
				entries = append(entries, key)
			}
		}
		for _, key := range r.Entries {
			// A disabled scope's entry keeps its sign-in until it is removed.
			if _, read := uses[key]; !read && b.isDisabled(key) {
				entries = append(entries, key)
			}
		}
		slices.Sort(entries)
		now := b.o.Now()
		var let bool
		switch {
		case len(entries) > 0, len(r.Entries) > 0:
		case r.At.IsZero():
			let = now.After(r.Pending)
		case r.Unused.After(r.At):
			let = now.Sub(r.Unused) > unusedFor
		default:
			let = now.Sub(r.At) > unusedFor
		}
		if let && known {
			errs = append(errs, b.ForgetSignIn(ctx, h, name))
			continue
		}
		if !slices.Equal(entries, r.Entries) {
			errs = append(errs, b.editRecord(ctx, h, name, func(r *signInRecord) bool {
				r.Entries, r.Unused = entries, time.Time{}
				if len(entries) == 0 {
					r.Unused = now.UTC()
				}
				return true
			}))
		}
	}
	return errors.Join(errs...)
}

func (b *Bridge) isDisabled(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.disabled[key]
}

// CheckSignIns is doctor's mcp-sign-ins check: which entries' sign-ins work,
// as far as is known without asking a server. It fails when somebody has to
// sign in again.
func (b *Bridge) CheckSignIns(ctx context.Context, h EventHost) (string, error) {
	records, err := b.records(ctx, h)
	if err != nil {
		return "the MCP sign-ins couldn't be read", err
	}
	var items []string
	var ended error
	for _, l := range b.looks() {
		if l.cfg.OAuthSecret == "" {
			continue
		}
		key := sessionKey(l.c.Scope, l.c.Entry)
		name := ""
		for n, r := range records {
			if slices.Contains(r.Entries, key) {
				name = n
			}
		}
		r := records[name]
		switch {
		case name == "":
			ended = errors.New("somebody has to sign in to an MCP server")
			items = append(items, l.name()+": the secret its oauth_secret names holds no sign-in; make one with open-conduit extension sign-in")
		case r.Problem != "":
			ended = errors.New("somebody has to sign in to an MCP server again")
			items = append(items, l.name()+": sign in again with open-conduit extension sign-in "+name+", because "+r.Problem)
		default:
			items = append(items, l.name()+": signed in as "+name+" at "+stamp(r.At))
		}
	}
	if len(items) == 0 {
		return "no MCP entry uses a sign-in", nil
	}
	return strings.Join(items, "; "), ended
}

// entrySignIn is the sign-in an entry's secret holds, checked to be for the
// entry's server: a token goes to nobody else.
func (b *Bridge) entrySignIn(h Host, raw string, cfg Config) (string, error) {
	if _, ok := h.(SignInHost); !ok {
		return "", refuse("server_unavailable", "the bridge has nowhere to keep a sign-in renewed yet; try again")
	}
	g, ok := parseGrant(raw)
	if !ok || g.ID == "" {
		return "", refuse(CodeSignIn, (&signInError{"the secret the entry's oauth_secret names holds no completed sign-in"}).Error())
	}
	if resourceOf(g.URL) != resourceOf(cfg.URL) {
		return "", refuse(CodeSignIn, (&signInError{"the sign-in is for another server than the entry's url"}).Error())
	}
	b.signIns.saw(g)
	// The same for every token of one sign-in, so renewing it keeps the
	// session, and signing in again starts another.
	return g.Name + "\x00" + g.ID, nil
}

// signedInTo is the use a connection to url makes of the sign-in resolve
// found.
func (b *Bridge) signedInTo(h Host, resolved, url string) *signedIn {
	name, id, _ := strings.Cut(resolved, "\x00")
	host, _ := h.(SignInHost)
	return &signedIn{b: b, h: host, name: name, id: id, url: url}
}
