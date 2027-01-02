package github

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// GitHub says in each answer where the hourly counter the request was counted
// on stands. One token can have more than one: on 25 December 2026 GitHub
// refused a token's issues and check runs with 5,000 of 5,000 used, while its
// commits and lists of pull requests were at 1,308 and GET /rate_limit showed
// only those (#1598). Which endpoints share a counter isn't documented, so it
// is learned from the answers, by endpoint.

// allowance is where a counter stood when an endpoint was last answered.
type allowance struct {
	resource    string
	limit, left int
	reset       time.Time
}

// allowanceWindow is how long a counter runs before it starts again.
const allowanceWindow = time.Hour

// keptShare is the part of an allowance the daemon's own reads leave alone, a
// fifth, for the webhooks and agents that can't wait.
const keptShare = 5

// maxAllowances bounds the budgets whose counters are remembered.
const maxAllowances = 256

// allowanceIn reads an answer's rate limit headers. ok is false without them,
// as from a GitHub Enterprise host that doesn't limit requests.
func allowanceIn(h http.Header) (a allowance, ok bool) {
	left, err := strconv.Atoi(h.Get("X-Ratelimit-Remaining"))
	reset, resetErr := strconv.ParseInt(h.Get("X-Ratelimit-Reset"), 10, 64)
	if err != nil || resetErr != nil {
		return allowance{}, false
	}
	limit, _ := strconv.Atoi(h.Get("X-Ratelimit-Limit"))
	return allowance{resource: h.Get("X-Ratelimit-Resource"), limit: limit, left: left, reset: time.Unix(reset, 0)}, true
}

// shares reports whether a and b are the same counter, as far as can be told:
// two that start again within a minute of each other are taken for one.
func (a allowance) shares(b allowance) bool {
	return a.resource == b.resource && a.reset.Sub(b.reset).Abs() < time.Minute
}

// spare is when the daemon may next read for itself, zero for now. What it
// leaves alone shrinks from keptShare to nothing as the window runs out, so
// that its reads slow down, and don't stop until the counter starts again
// unless something else spends the rest.
func (a allowance) spare(now time.Time) time.Time {
	kept := a.limit / keptShare
	if a.left > 0 && kept == 0 || a.resource != "" && a.resource != "core" {
		return time.Time{}
	}
	at := a.reset
	if a.left > 0 {
		at = at.Add(-time.Duration(float64(allowanceWindow) * float64(a.left) / float64(kept)))
	}
	if !now.Before(at) {
		return time.Time{}
	}
	return at
}

// endpointWords are the fixed parts of the API's paths; every other part is a
// parameter.
var endpointWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`access_tokens actions app attempts check-runs collaborators comments commits
		compare deliveries dispatches events files hooks installation installations issues jobs labels logs merge
		permission pings pulls reactions replies repos repositories rerun rerun-failed-jobs reviews runs status token update-branch user users workflows`) {
		endpointWords[w] = true
	}
}

// endpoint is the kind of request a URL makes: its path with the parameters
// left out, and the repository's own part too.
func endpoint(u *url.URL) string {
	path := strings.Trim(u.EscapedPath(), "/")
	if path == "graphql" || path == "api/graphql" {
		return "graphql"
	}
	if _, in, ok := strings.Cut("/"+path, "/repos/"); ok {
		parts := strings.SplitN(in, "/", 3)
		if len(parts) < 3 {
			return "repository"
		}
		path = parts[2]
	}
	parts := strings.Split(path, "/")
	switch parts[0] {
	case "branches", "contents", "git", "rules", "tarball":
		return parts[0] // a branch or a file's path follows, which may hold any word
	}
	for i, p := range parts {
		if !endpointWords[p] {
			parts[i] = "*"
		}
	}
	return strings.Join(parts, "/")
}

// note keeps what r's answer said of the counter r is on.
func (b *Budgets) note(budget string, r asked, a allowance, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	of := b.allowances[budget]
	if of == nil {
		if len(b.allowances) >= maxAllowances {
			b.forgetAllowances(now)
		}
		of = map[string]allowance{}
		b.allowances[budget] = of
	}
	of[r.endpoint] = a
	b.spend(budget, r, a, now)
}

// forgetAllowances drops the budgets whose counters have all started again,
// or every one when none has. b.mu is held.
func (b *Budgets) forgetAllowances(now time.Time) {
	for budget, of := range b.allowances {
		live := false
		for _, a := range of {
			live = live || now.Before(a.reset)
		}
		if !live {
			delete(b.allowances, budget)
			delete(b.spent, budget)
		}
	}
	if len(b.allowances) >= maxAllowances {
		clear(b.allowances)
		clear(b.spent)
	}
}

// limited is the limit in force for calls on budget to an endpoint, nil for
// none. A spent counter holds back the endpoints known to be on it and those
// not yet known. No endpoint is "", which any spent core counter limits.
func (b *Budgets) limited(budget, endpoint string, now time.Time) *RateLimitError {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out *RateLimitError
	if limit, ok := b.paused[budget]; ok {
		if now.Before(limit.Until) {
			held := *limit
			out = &held
		} else {
			delete(b.paused, budget)
		}
	}
	own, known := b.allowances[budget][endpoint]
	if !known || !now.Before(own.reset) {
		known, own.resource = false, "core"
		if endpoint == "graphql" {
			own.resource = endpoint
		}
	}
	for _, a := range b.allowances[budget] {
		if a.left > 0 || !now.Before(a.reset) || known && !own.shares(a) || a.resource != "" && a.resource != own.resource {
			continue
		}
		if out == nil || a.reset.After(out.Until) {
			out = &RateLimitError{Until: a.reset}
		}
	}
	return out
}

// spareFrom is when the daemon may next read for itself on budget, zero for
// now: while a limit is in force or little is left of a counter, it waits.
func (b *Budgets) spareFrom(budget string, now time.Time) time.Time {
	var at time.Time
	b.mu.Lock()
	for _, a := range b.allowances[budget] {
		if now.Before(a.reset) {
			if from := a.spare(now); from.After(at) {
				at = from
			}
		}
	}
	b.mu.Unlock()
	if limit := b.limited(budget, "", now); limit != nil && limit.Until.After(at) {
		at = limit.Until
	}
	return at
}
