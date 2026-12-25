package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// routeExplanation is `route KEY`: the Work owning the key and, for each
// Event correlated with it, how the router decided (the durable route
// decision, so the explanation is what execution actually used). Both list
// the newest first.
type routeExplanation struct {
	Key    string        `json:"key"`
	Works  []routeWork   `json:"works"`
	Events []routedEvent `json:"events"`
	Note   string        `json:"note,omitempty"`
}

type routeWork struct {
	ID    string       `json:"id"`
	Kind  string       `json:"kind"`
	Scope string       `json:"scope_id"`
	State string       `json:"state"`
	Keys  []client.Key `json:"correlation_keys"`
}

type routedEvent struct {
	Sequence string      `json:"sequence"`
	Key      *client.Key `json:"correlation_key,omitempty"`
	client.EventRoute
}

// keyNames are the external IDs a KEY may stand for: the ID itself, or an
// issue's or a PR's by its name or number (ENG-12, 12 or #12). The daemon
// finds those beneath each too, so an issue's later generations and its
// acknowledgement need no name here.
func keyNames(key string) []string {
	k := strings.TrimPrefix(key, "#")
	names := []string{key}
	if k == "" {
		return names
	}
	names = append(names, k)
	for _, prefix := range []string{"issue/", "pr/", "pull_request/"} {
		names = append(names, prefix+k, prefix+strings.ToUpper(k))
	}
	seen := map[string]bool{}
	return slices.DeleteFunc(names, func(name string) bool {
		again := seen[name]
		seen[name] = true
		return again
	})
}

const (
	// routeEvents is how many Events route shows without --limit.
	routeEvents = 50
	// routeWorks bounds the Work route shows, and so what it asks for the
	// Events of: a KEY with much beneath it (a Slack channel) may name a
	// great many.
	routeWorks = 50
)

// newest reads up to n+1 of what each query lists, newest first, and
// returns the newest n of them all, each once, and whether there are more:
// the newest n of a union are among the newest n of its parts.
func newest[T any](n int, queries []url.Values, list func(url.Values) (client.Page[T], error), id func(T) string, order func(a, b T) int) ([]T, bool, error) {
	seen := map[string]bool{}
	var all []T
	for _, q := range queries {
		for left := n + 1; left > 0; {
			q.Set("limit", strconv.Itoa(min(left, 200)))
			page, err := list(q)
			if err != nil {
				return nil, false, err
			}
			for _, item := range page.Items {
				if !seen[id(item)] {
					seen[id(item)] = true
					all = append(all, item)
				}
			}
			if left -= len(page.Items); page.NextCursor == "" {
				break
			}
			q.Set("cursor", page.NextCursor)
		}
	}
	slices.SortFunc(all, order)
	if len(all) > n {
		return all[:n], true, nil
	}
	return all, false, nil
}

func (o *operator) route(args []string) int {
	for i, a := range args {
		if a == "--samples" || a == "-samples" {
			return o.routeSamples(append(append([]string(nil), args[:i]...), args[i+1:]...))
		}
		if a == "--trace" || a == "-trace" || strings.HasPrefix(a, "--trace=") || strings.HasPrefix(a, "-trace=") {
			return o.routeTrace(args)
		}
	}
	f := newFlags("route", "scope", "limit")
	pos, err := f.parse(args)
	if err != nil || len(pos) != 1 || pos[0] == "" {
		return usageError(o.errOut, "expected route KEY [--scope S] [--limit N]")
	}
	limit := routeEvents
	if v := f.get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 100000 {
			return usageError(o.errOut, "--limit must be 1-100000")
		}
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	out, err := explainRoute(cx, c, pos[0], f.get("scope"), limit)
	var api *client.Error
	if errors.As(err, &api) && api.Code == "invalid_filter" {
		// Nothing else it asks can be refused as a filter.
		err = fmt.Errorf("the daemon is older than this command and can't look up a key: upgrade it, or use its own version of open-conduit (%v)", err)
	}
	return o.emit(out, err)
}

// explainRoute asks the daemon for the Work owning key and for the newest
// limit of its Events: those carrying it, and those naming or routed to that
// Work, whatever key they carry.
func explainRoute(cx context.Context, c *client.Client, key, scope string, limit int) (routeExplanation, error) {
	out := routeExplanation{Key: key, Works: []routeWork{}, Events: []routedEvent{}}
	query := func(filter, value, sort string) url.Values {
		q := url.Values{filter: {value}, "sort": {sort}}
		if scope != "" {
			q.Set("scope_id", scope)
		}
		return q
	}
	var byWork, byEvent []url.Values
	for _, name := range keyNames(key) {
		byWork = append(byWork, query("key", name, "-created"))
		byEvent = append(byEvent, query("key", name, "-sequence"))
	}
	works, moreWorks, err := newest(routeWorks, byWork, func(q url.Values) (client.Page[client.Work], error) { return c.Works(cx, q) },
		func(w client.Work) string { return w.ID },
		func(a, b client.Work) int {
			x, _ := time.Parse(time.RFC3339Nano, a.CreatedAt)
			y, _ := time.Parse(time.RFC3339Nano, b.CreatedAt)
			return cmp.Or(y.Compare(x), strings.Compare(b.ID, a.ID))
		})
	if err != nil {
		return out, err
	}
	for _, w := range works {
		out.Works = append(out.Works, routeWork{ID: w.ID, Kind: w.Kind, Scope: w.ScopeID, State: w.State, Keys: w.CorrelationKeys})
		byEvent = append(byEvent, query("work_id", w.ID, "-sequence"))
	}
	events, moreEvents, err := newest(limit, byEvent, func(q url.Values) (client.Page[client.Event], error) { return c.EventsWithRoutes(cx, q) },
		func(e client.Event) string { return e.ID },
		func(a, b client.Event) int {
			x, _ := strconv.ParseUint(a.Sequence, 10, 64)
			y, _ := strconv.ParseUint(b.Sequence, 10, 64)
			return cmp.Compare(y, x)
		})
	if err != nil {
		return out, err
	}
	for _, e := range events {
		r := routedEvent{Sequence: e.Sequence, Key: e.CorrelationKey}
		if e.Route != nil {
			r.EventRoute = *e.Route
		}
		out.Events = append(out.Events, r)
	}
	var notes []string
	if moreWorks {
		notes = append(notes, fmt.Sprintf("only the newest %d Work are shown; there are older ones", routeWorks))
	}
	if moreEvents {
		notes = append(notes, fmt.Sprintf("only the newest %d Events are shown; raise --limit to see older ones", limit))
	}
	if len(works) == 0 && len(events) == 0 {
		in := ""
		if scope != "" {
			in = " in scope " + scope
		}
		notes = append(notes, "no Work or Event"+in+" carries that key")
	}
	out.Note = strings.Join(notes, ". ")
	return out, nil
}

// routeSamples is `route --samples --scope S`: the sample Events the scope's
// route handlers offer for --trace.
func (o *operator) routeSamples(args []string) int {
	f := newFlags("route", "scope")
	pos, err := f.parse(args)
	if err != nil || len(pos) != 0 || f.get("scope") == "" {
		return usageError(o.errOut, "expected route --samples --scope S")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	return o.emit(c.RouteSamples(cx, f.get("scope")))
}

// routeTrace is `route --trace TYPE|SAMPLE --scope S`: a dry run of how a
// hypothetical Event would route now. A sample (by its ID, or the part after
// the handler) supplies the Event; the other flags override its fields.
func (o *operator) routeTrace(args []string) int {
	f := newFlags("route", "trace", "scope", "source", "key-source", "key-external-id", "work-id", "schema", "data")
	pos, err := f.parse(args)
	scope, name := f.get("scope"), f.get("trace")
	if err != nil || len(pos) != 0 || scope == "" || name == "" {
		return usageError(o.errOut, "expected route --trace TYPE|SAMPLE --scope S [--source SRC] [--key-source S --key-external-id X] [--work-id W] [--schema S --data JSON]")
	}
	if (f.get("key-source") == "") != (f.get("key-external-id") == "") {
		return usageError(o.errOut, "--key-source and --key-external-id go together")
	}
	payload, err := f.payload()
	if err != nil {
		return usageError(o.errOut, err.Error())
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	e := client.TraceEvent{Type: name}
	if !strings.Contains(name, ".") || strings.Contains(name, "/") {
		samples, err := c.RouteSamples(cx, scope)
		if err != nil {
			return o.emit(nil, err)
		}
		found := false
		for _, s := range samples {
			if s.ID == name || strings.TrimPrefix(s.ID, s.Handler+"/") == name {
				e, found = s.TraceEvent, true
				break
			}
		}
		if !found {
			return usageError(o.errOut, "no sample "+name+" in scope "+scope+"; see route --samples --scope "+scope)
		}
	}
	if v := f.get("source"); v != "" {
		e.Source = v
	}
	if v := f.get("key-source"); v != "" {
		e.CorrelationKey = &client.Key{Source: v, ExternalID: f.get("key-external-id")}
	}
	if v := f.get("work-id"); v != "" {
		e.WorkID = v
	}
	if payload != nil {
		e.Data = payload
	}
	return o.emit(c.TraceRoute(cx, scope, e))
}
