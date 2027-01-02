package tracker

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// WorkKind is the kind of Work claimed for an issue generation of a tracker.
func WorkKind(typ string) string { return typ + ".issue" }

// Route is a tracker's deterministic route handler (handler name = Type):
// the opt-in/skip claim policy, the route's optional attribute match and
// input selection. It reads only the detached Event, Scope, Work snapshot and
// route config. Labels and statuses inform the claim decision for an
// unowned issue and nothing else; Work lifecycle never depends on them.
//
// Authors are the service's kinds of author, which a refusal names, Attributes
// its issues' (Kind.Attributes), which the samples have, and RefFor is the
// service's (Kind.RefFor).
type Route struct {
	Type       string
	Authors    AuthorKinds
	Attributes Attributes
	RefFor     func(key string) string
}

var _ extension.RouteHandler = Route{}

// settingsFor finds scope's entry of the tracker typ whose namespace is source.
func settingsFor(typ string, scope domain.Scope, source string) (Settings, bool) {
	var meta struct {
		Extensions []struct {
			Type   string          `json:"type"`
			Config json.RawMessage `json:"config"`
		} `json:"extensions"`
	}
	if len(scope.Config.Data) == 0 || json.Unmarshal(scope.Config.Data, &meta) != nil {
		return Settings{}, false
	}
	for _, x := range meta.Extensions {
		if x.Type != typ {
			continue
		}
		s, err := ParseLenient(typ, x.Config)
		if err == nil && s.Namespace == source && s.Scope == string(scope.ID) {
			return s, true
		}
	}
	return Settings{}, false
}

func has(labels []string, name string) bool {
	for _, l := range labels {
		if strings.EqualFold(l, name) {
			return true
		}
	}
	return false
}

// Admits is the claim admission rule: the issue is
// open, not waiting and selected by the entry, carries no skip label, one of the required labels
// when any are configured, and not the claimed label unless this is a
// reopened generation (a claimed, unowned issue belongs to another owner).
func (l Labels) Admits(p IssuePayload) bool {
	if p.State != "open" || p.Waiting || p.LeftOut != "" {
		return false
	}
	for _, s := range l.Skip {
		if has(p.Labels, s) {
			return false
		}
	}
	if has(p.Labels, l.Claimed) && p.Generation == "" {
		return false
	}
	if len(l.Require) == 0 {
		return true
	}
	for _, r := range l.Require {
		if has(p.Labels, r) {
			return true
		}
	}
	return false
}

// refusal says why Admits refuses p ("" when it admits it).
func (l Labels) refusal(p IssuePayload) string {
	switch {
	case p.State != "open":
		return "the issue is " + p.State
	case p.Waiting:
		return "the issue is waiting"
	case p.LeftOut != "":
		return "the entry's " + p.LeftOut + " doesn't select the issue"
	}
	for _, s := range l.Skip {
		if has(p.Labels, s) {
			return "the issue carries the skip label " + s
		}
	}
	if has(p.Labels, l.Claimed) && p.Generation == "" {
		return "the issue already carries " + l.Claimed
	}
	if !l.Admits(p) {
		return "the issue carries none of " + strings.Join(l.Require, ", ")
	}
	return ""
}

// selfAuthored reports whether an agent comment was written for this Work
// (its own note), which is never handed back to it.
func selfAuthored(a *Agent, w *domain.Work) bool {
	if a == nil {
		return false
	}
	// A comment known to be an agent's only by its author is this Work's.
	return a.Work == "" || a.Work == string(w.ID)
}

// Match selects input for existing Work and creates Work for admitted issues.
func (r Route) Match(_ context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	t := TypesOf(r.Type)
	if !strings.HasPrefix(e.Type, r.Type+".") || e.Type == t.Delivery {
		return extension.Skip("not a " + r.Type + " event"), nil
	}
	source := e.Source
	if e.Type == t.ClaimRequested {
		// Only the claim action (Actions) claims by hand: it has checked what
		// this can't see. The key is the one the issue's news carries, its
		// current generation included, so the Work hears it; a later claim's own
		// key (claimKey) is none.
		if e.Source != extension.ActionSource || e.CorrelationKey == nil {
			return extension.Skip("a claim comes only from the claim action"), nil
		}
		if key, generation, ok := ParseIssueKey(e.CorrelationKey.ExternalID); !ok || IssueKey(key, generation) != e.CorrelationKey.ExternalID {
			return extension.Skip("a claim names an issue key"), nil
		}
		source = e.CorrelationKey.Source
	}
	s, ok := settingsFor(r.Type, in.Scope, source)
	if !ok {
		return extension.Skip("no " + r.Type + " entry in this scope reads " + source), nil
	}
	if e.CorrelationKey == nil {
		return extension.Skip("the event names no issue"), nil
	}
	if e.Type == t.ClaimRequested {
		return r.claim(in), nil
	}
	if in.Work == nil {
		if e.Type != t.IssueOpen || e.Data.Schema != t.SchemaIssue {
			return extension.Skip("only an opened issue starts Work"), nil
		}
		var p IssuePayload
		if json.Unmarshal(e.Data.Data, &p) != nil {
			return extension.Skip("the issue data is unreadable"), nil
		}
		if reason := s.Labels.refusal(p); reason != "" {
			return extension.Skip(reason), nil
		}
		if !s.Admits(p.AuthorKind) {
			return extension.Skip(r.notAdmitted(s, "issue", p.Author, p.AuthorKind) + " to start Work for their issues"), nil
		}
		if len(in.Route.Config.Data) > 0 {
			rc, err := ParseRoute(in.Route.Config.Data)
			if err != nil {
				return extension.Skip("the route config is unreadable"), nil
			}
			if !rc.Matches(p) {
				return extension.Skip("the issue does not fit this route's match"), nil
			}
		}
		return extension.RouteDecision{Match: true, Kind: WorkKind(r.Type), RequestedBy: extension.Person(r.Type, p.PersonID), Reason: "an open issue the labels and its author admit", Display: r.display(p), Context: r.onIssue(*e.CorrelationKey)}, nil
	}
	switch e.Type {
	case t.IssueClosed:
		d := extension.RouteDecision{Match: true, Reason: "the issue closed"}
		var p IssuePayload
		if e.Data.Schema != t.SchemaIssue || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, nil
		}
		if p.ReopenedAt != nil {
			// It doesn't say what the issue was, so the Work keeps its display.
			d.Reason = "the issue closed, and was reopened before anyone saw that"
			return d, nil
		}
		d.Display = r.display(p)
		if p.expected(in.Work.ID) {
			// Not a skip, which the Wait of Work that is parked would take.
			d.Deliver, d.Reason = extension.DeliverNone, "the entry's transitions closed the issue for the state its agent reported"
		}
		return d, nil
	case t.CommentHuman, t.CommentAgent, t.CommentBot:
		var p CommentPayload
		if json.Unmarshal(e.Data.Data, &p) != nil {
			return extension.Skip("the comment data is unreadable"), nil
		}
		if e.Revises {
			// History, not a skip, which the Wait of parked Work would take.
			return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: "another version of a comment already seen is not news"}, nil
		}
		if e.Type == t.CommentAgent && selfAuthored(p.Agent, in.Work) {
			if p.Agent.Work == "" {
				return extension.Skip("the agent's own comment"), nil
			}
			// Part of the Work's history, never its input.
			return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: "the agent's own comment"}, nil
		}
		if !s.Admits(p.AuthorKind) {
			// Not a skip, which the Wait of Work that is parked would take.
			return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: r.notAdmitted(s, "comment", p.Author, p.AuthorKind) +
				" to hear them. The comment starts no turn and ends no wait; it stays in the Work's history"}, nil
		}
		if e.Type == t.CommentBot && p.AuthorKind == "" {
			return extension.Skip("an automation's comment, not one of a kind admit.authors names"), nil
		}
		// A person admitted here may start Work, so their comment also starts
		// Work again whose retries are spent. An agent's or an app's doesn't:
		// automated news would keep restarting Work that fails every time.
		//
		// An app is heard only because the operator named its kind, so no
		// wait needs to list its comments.
		return extension.RouteDecision{Match: true, Renew: e.Type == t.CommentHuman, Wake: e.Type == t.CommentBot, Reason: "a comment for the issue's agent"}, nil
	}
	return extension.Skip(e.Type + " is not passed to the agent"), nil
}

// display says what an issue's Work is (issue #123): its title, key,
// author and link ("Linear ENG-12").
func (r Route) display(p IssuePayload) *domain.WorkDisplay {
	d := &domain.WorkDisplay{Title: extension.Clip(p.Title, extension.MaxDisplayTitle), Ref: extension.Clip(p.Key, extension.MaxDisplayRef), Requester: extension.Clip(p.Author, extension.MaxDisplayRequester)}
	if d.Title == "" && d.Ref == "" {
		return nil
	}
	if extension.DisplayURL(p.URL) {
		d.Links = []domain.Link{{Label: extension.Clip(strings.TrimSpace(serviceName(r.Type)+" "+p.Key), extension.MaxDisplayLinkLabel), URL: p.URL}}
	}
	return d
}

// serviceName is a tracker type as people write it ("Linear").
func serviceName(typ string) string {
	if typ == "" {
		return ""
	}
	return strings.ToUpper(typ[:1]) + typ[1:]
}
