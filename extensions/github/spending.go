package github

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// purpose is what the daemon asks GitHub something for, in doctor's words.
type purpose string

const (
	forWebhooks purpose = "webhooks"
	forScans    purpose = "scans"
	forAgents   purpose = "agents' tools"
	forPosts    purpose = "labels and comments"
	forHooks    purpose = "webhook upkeep"
	forRest     purpose = "everything else"
)

type purposeKey struct{}

// spendFor says what the requests made under ctx are for. The first to say
// stands: what an agent's tool sets off is the agent's.
func spendFor(ctx context.Context, p purpose) context.Context {
	if ctx.Value(purposeKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, purposeKey{}, p)
}

func purposeOf(ctx context.Context) purpose {
	if p, ok := ctx.Value(purposeKey{}).(purpose); ok {
		return p
	}
	return forRest
}

// asked is a request GitHub answered.
type asked struct {
	endpoint, connection string
	purpose              purpose
	// counted is whether it was taken off the allowance, which a 304, a request
	// refused for a limit and a token's own revocation aren't.
	counted bool
}

// spent is what one counter has counted since it last started, and which of
// those requests this process made.
type spent struct {
	at          allowance // the most used that an answer has said
	connections map[string]bool
	made        int
	purposes    map[purpose]int
	endpoints   map[string]int
}

// spend adds r, whose answer said a, to what its counter has counted. b.mu is
// held.
func (b *Budgets) spend(budget string, r asked, a allowance, now time.Time) {
	if b.since.IsZero() {
		b.since = now
	}
	live := slices.DeleteFunc(b.spent[budget], func(s *spent) bool { return !now.Before(s.at.reset) })
	b.spent[budget] = live
	// A counter with nothing used has no hour yet: its reset moves with the
	// clock, so each answer would look like another counter's.
	if a.left >= a.limit || !now.Before(a.reset) || a.resource != "" && a.resource != "core" && a.resource != "graphql" {
		return
	}
	i := slices.IndexFunc(live, func(s *spent) bool { return s.at.shares(a) })
	if i < 0 {
		i = len(live)
		live = append(live, &spent{at: a, connections: map[string]bool{}, purposes: map[purpose]int{}, endpoints: map[string]int{}})
		b.spent[budget] = live
	}
	s := live[i]
	if a.left < s.at.left {
		s.at = a // answers arrive out of order, and GitHub says they vary by region
	}
	s.connections[r.connection] = true
	if r.counted {
		s.made++
		s.purposes[r.purpose]++
		s.endpoints[r.endpoint]++
	}
}

// low is whether at least 80% is used: what is left is no more than the daemon
// keeps for webhooks and agents (keptShare).
func (a allowance) low() bool { return a.left*keptShare <= a.limit }

// spending says what each counter has counted since it last started, the
// fullest first, and whether one is low.
func (b *Budgets) spending(now time.Time) (items []string, low bool) {
	type line struct {
		used float64
		text string
	}
	var lines []line
	b.mu.Lock()
	defer b.mu.Unlock()
	for budget, counters := range b.spent {
		for _, s := range counters {
			if !now.Before(s.at.reset) {
				continue
			}
			low = low || s.at.low()
			lines = append(lines, line{float64(s.at.limit-s.at.left) / float64(s.at.limit), s.describe(budget, b.since)})
		}
	}
	slices.SortFunc(lines, func(a, b line) int {
		return cmp.Or(cmp.Compare(b.used, a.used), strings.Compare(a.text, b.text))
	})
	for _, l := range lines {
		items = append(items, l.text)
	}
	return items, low
}

// maxNamedEndpoints is how many endpoints doctor names for a counter.
const maxNamedEndpoints = 3

// describe is doctor's line for s, on budget. since is when this process began
// to count.
func (s *spent) describe(budget string, since time.Time) string {
	used := s.at.limit - s.at.left
	what := strings.Join(slices.Sorted(maps.Keys(s.connections)), ", ") + " (" + signedInAs(budget) + ")"
	if s.at.resource == "graphql" {
		what += " GraphQL"
	}
	out := fmt.Sprintf("%s: %d of %d used (%d%%) until %s; this daemon made ", what, used, s.at.limit, used*100/s.at.limit, s.at.reset.UTC().Format(time.RFC3339))
	began := ""
	if since.After(s.at.reset.Add(-allowanceWindow)) {
		began = " since " + since.UTC().Format(time.RFC3339)
	}
	if s.made == 0 {
		return out + "none of the requests" + began
	}
	out += fmt.Sprintf("%d of the requests%s, for %s", s.made, began, most(s.purposes, len(s.purposes)))
	return out + "; most to " + most(s.endpoints, maxNamedEndpoints)
}

// most lists the largest n of counts, largest first.
func most[K ~string](counts map[K]int, n int) string {
	keys := slices.SortedFunc(maps.Keys(counts), func(a, b K) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b))
	})
	var out []string
	for _, k := range keys[:min(n, len(keys))] {
		out = append(out, fmt.Sprintf("%s %d", k, counts[k]))
	}
	return strings.Join(out, ", ")
}

// allowanceCheck is `github_allowance`: how much of each hourly allowance is
// used, and what this daemon spent of it. It asks GitHub nothing: it goes by
// the answers the daemon has had, since GET /rate_limit can show a counter
// other than the one that is running out (#1598).
func (x *Extension) allowanceCheck(ctx context.Context, _ protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: "github_allowance", Status: inproc.CheckOK, Code: "ok"}
	low := false
	if x.own != nil {
		check.Items, low = x.own.budgets.spending(x.now())
	}
	switch {
	case low:
		check.Status, check.Code = inproc.CheckWarn, "allowance_low"
		check.Detail = "80% or more of an hour's GitHub allowance is used: scans slow down, and webhooks and agents' tools fail once nothing is left; the counts say what to turn down, and a GitHub App has an allowance of its own"
	case len(check.Items) > 0:
	case len(x.registrations(ctx).Entries) == 0:
		check.Status, check.Code, check.Detail = inproc.CheckInfo, "not_configured", "no GitHub entries are configured"
	default:
		check.Detail = "no answer from GitHub this hour has said how much is used"
	}
	return check
}
