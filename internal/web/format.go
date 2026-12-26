package web

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/cli/spend"
)

// dur is a duration as the prototype writes it: "42s", "7m" ("7m 12s"
// precise under ten minutes), "3h 5m", "2d 4h".
func dur(d time.Duration, precise bool) string {
	if d < 0 {
		d = 0
	}
	s := int((d + time.Second/2) / time.Second)
	if s < 60 {
		return strconv.Itoa(s) + "s"
	}
	m := s / 60
	if m < 60 {
		if precise && m < 10 {
			return fmt.Sprintf("%dm %ds", m, s%60)
		}
		return strconv.Itoa(m) + "m"
	}
	h := m / 60
	if h < 24 {
		if m%60 != 0 {
			return fmt.Sprintf("%dh %dm", h, m%60)
		}
		return strconv.Itoa(h) + "h"
	}
	days := h / 24
	if h%24 != 0 {
		return fmt.Sprintf("%dd %dh", days, h%24)
	}
	return strconv.Itoa(days) + "d"
}

// since is how long ago t was: "just now", "4m ago".
func since(t, now time.Time) string {
	if t.IsZero() {
		return "—"
	}
	if now.Sub(t) < 45*time.Second {
		return "just now"
	}
	return dur(now.Sub(t), false) + " ago"
}

// clockTime is t's local time of day, with "Yesterday" or the date when it
// was not today.
func clockTime(t, now time.Time) string {
	if t.IsZero() {
		return "—"
	}
	t, now = t.Local(), now.Local()
	hm := t.Format("15:04")
	y, m, d := t.Date()
	ny, nm, nd := now.Date()
	if y == ny && m == nm && d == nd {
		return hm
	}
	py, pm, pd := now.AddDate(0, 0, -1).Date()
	if y == py && m == pm && d == pd {
		return "Yesterday " + hm
	}
	return t.Format("2 Jan") + " " + hm
}

// titleOf is a source's display name: the core's own, or the title its
// extension gives (GET /v1/extensions, from its manifest), else its name.
func titleOf(titles map[string]string, s string) string {
	if s == "core" {
		return "Core"
	}
	if t := titles[s]; t != "" {
		return t
	}
	return s
}

// scopeNamer names scopes by ID: by the name each has, else its ID, as for a
// scope the person may not read or one since removed.
func scopeNamer(scopes []client.Scope) func(id string) string {
	names := map[string]string{}
	for _, sc := range scopes {
		names[sc.ID] = strings.TrimSpace(sc.Name)
	}
	return func(id string) string {
		if n := names[id]; n != "" {
			return n
		}
		return id
	}
}

// besides is source, or "" when scope, shown beside it, already says it:
// "Slack" adds nothing to the scope "Slack" or "Slack support".
func besides(scope, source string) string {
	words := func(s string) string {
		return " " + strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }), " ") + " "
	}
	if strings.Contains(words(scope), words(source)) {
		return ""
	}
	return source
}

// sourceNames gives the installed extensions by name, each with its title
// or "": what sources are called, and which are an extension's.
type sourceNames func() map[string]string

// label is the source's display name.
func (n sourceNames) label(source string) string { return titleOf(n(), source) }

// beside is where w came from, to show beside its scope's name, or "" when
// the scope says it already or nothing does. The first word of a kind is
// whatever the Work's creator chose, so it counts only when it is an
// installed extension's name: "github.issue" came from GitHub, while the
// "errand" of "errand.task" would read as part of the scope's name.
func (n sourceNames) beside(scope string, w workView) string {
	if _, installed := n()[w.Source]; !w.Keyed && !installed {
		return ""
	}
	return besides(scope, n.label(w.Source))
}

// sources names sources for one request, read under its ctx. Shared by
// every browser, the names come from sourceTitles' cache; acting for each
// person, they are read once for the request and never kept.
func (s *Server) sources(ctx context.Context) sourceNames {
	if s.shared() {
		return func() map[string]string { return s.sourceTitles(ctx) }
	}
	return sync.OnceValue(func() map[string]string { return s.readTitles(ctx) })
}

// sourceTitles are the installed extensions' titles by name, cached
// briefly. The read is under ctx but outlives its cancellation, since its
// result is kept. The map is never written once returned.
func (s *Server) sourceTitles(ctx context.Context) map[string]string {
	s.tmu.Lock()
	defer s.tmu.Unlock()
	now := s.opts.Now()
	if s.tat.IsZero() || now.Sub(s.tat) > worldTTL || now.Before(s.tat) {
		s.tcache, s.tat = s.readTitles(context.WithoutCancel(ctx)), now
	}
	return s.tcache
}

// readTitles reads the installed extensions' titles by name; a daemon too
// old to list them gives none.
func (s *Server) readTitles(ctx context.Context) map[string]string {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out := map[string]string{}
	if ts, err := s.src.Extensions(ctx); err == nil {
		for _, t := range ts {
			out[t.Name] = t.Title
		}
	}
	return out
}

// onPlan says that a turn ran on a plan, so nobody was charged its cost.
func onPlan(u *client.Usage) bool {
	return u.Attribution[extension.AttributionBilling] == extension.BillingPlan
}

// costWords is what some turns cost, with what those on a plan would have cost
// at API prices apart, "" when none gave a cost.
func costWords(cost, plan spend.Money) string {
	var out []string
	if cost.Reported {
		out = append(out, cost.String())
	}
	if plan.Reported {
		out = append(out, plan.String()+" at API prices, on a plan")
	}
	return strings.Join(out, " and ")
}

// kTok is a token count: "812", "14k", "1.2M".
func kTok(n uint64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1000:
		return strconv.FormatUint((n+500)/1000, 10) + "k"
	}
	return strconv.FormatUint(n, 10)
}
