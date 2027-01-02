package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/client"
)

// Extension pages (issue #242): a page an extension declares
// (client.ExtensionPage) is drawn here from what every extension already
// has, so nothing in this file names one. With no session open, the page
// offers its Start action on a scope with its entry, and the grants of its
// route's binding to turn on; an action that takes an opening message has
// its message box lead, and the rest folded away. With one open, the session Work's panels are
// the page: a panel with messages is the conversation and the rest stand
// beside it, with one message box sending the first of its Compose actions
// offered. When the session proposes configuration, core reviews it: each
// change's title, reason and every value it adds or removes, with the
// actions that decide it, and Apply, which only the operator does. They
// close the conversation, by the message box, so the next step is always
// where the person is; the list of every change stands beside it.

const (
	pagePastSessions = 5
	// Change states the review draws differently from the rest.
	changeProposed = "proposed"
	changeApproved = "approved"
	changeApplied  = "applied"
	codeConflict   = "generation_conflict"
	applyCall      = "POST /v1/config/apply"
)

type extPageData struct {
	P client.ExtensionPage
	// Scopes are the scopes with the page's entry. Start is the start
	// action one of them offers when no session is open, in StartScope.
	Scopes     []entryScope
	Start      *actionView
	StartScope string
	// StartGrants are what the start scope's route binding offers a
	// session, for the operator to turn on.
	StartGrants []client.ConfigGrant
	// Notes are the entry's panels on its scopes while no session is open,
	// such as what to do before one can start.
	Notes []panelView
	// Starting says a session was just started and its Work is not there
	// yet: the route creates it when it takes the start Event.
	Starting bool
	Session  *extSession
	// Past are recently ended sessions.
	Past []workView
}

// entryScope is a scope with the page's entry, by the entry's name.
type entryScope struct {
	client.ConfigScope
	Entry string
}

// extSession is an open (or asked for) session: its Work, its panels and
// what the operator can send it.
type extSession struct {
	W     workView
	Scope string
	// Lead and Msgs are the conversation panel's; Panels are the others.
	Lead   string
	Msgs   []client.PanelMessage
	Panels []panelView
	// Compose is the action the message box sends.
	Compose *actionView
	// Awaited are the actions the Work waits for a person to take that
	// neither a panel beside the conversation nor the message box draws,
	// such as a request for a secret, which the message box must never send.
	// The conversation draws them, where the person is asked.
	Awaited []actionView
	Changes *changeReview
	// Doctor is the daemon's checks once a change was applied.
	Doctor *client.Doctor
}

// CheckMark is the mark for a doctor check's status.
func (*extSession) CheckMark(status string) string { return configData{}.CheckMark(status) }

// Ended says the session is over: nothing more can be sent to it.
func (s *extSession) Ended() bool { return s.W.Disp.Group == "closed" }

// Unread says something was sent to the session that didn't end what it
// waits for, so the agent reads it only once something else does.
func (s *extSession) Unread() bool {
	return s.W.State == "waiting" && s.W.Inputs != nil && *s.W.Inputs > 0
}

// Loss is what ending the session now would lose, or "".
func (s *extSession) Loss() string { return sessionLoss(s.W, s.Changes) }

// sessionLoss says what ending the session v now would lose, or "" when it
// loses nothing and needs no asking: a running turn, and the changes only an
// open session can still take to Apply. Approved changes that make a
// candidate can be applied after it (changeReview.Deciding), so they aren't
// lost.
func sessionLoss(v workView, c *changeReview) string {
	var out []string
	if v.State == "running" {
		out = append(out, "The agent is still working and will be stopped.")
	}
	if c != nil {
		dropped, not := len(c.Open), "applied"
		if c.Ready {
			dropped, not = dropped-c.Approved, "approved"
		}
		switch {
		case dropped == 1:
			out = append(out, "The change you haven't "+not+" will be dropped.")
		case dropped > 1:
			out = append(out, "The "+plural(dropped, "change")+" you haven't "+not+" will be dropped.")
		}
	}
	return strings.Join(out, " ")
}

// Busy is what the session is doing while the operator waits for it, or "".
func (s *extSession) Busy() string {
	switch s.W.Disp.Kind {
	case "running":
		return "The agent is working"
	case "queued":
		if s.Failure() != nil {
			return "Trying the turn again"
		}
		return "Waiting for an agent slot"
	}
	return ""
}

// Failure is why the session's last turn failed while the session is still
// open and no turn runs: shown in place, whether the runtime tries the turn
// again on its own (queued) or waits for the operator to (repair).
func (s *extSession) Failure() *failureNote {
	if g := s.W.Disp.Group; g == "closed" || g == "running" {
		return nil
	}
	if s.W.Disp.Kind != "repair" && s.W.Disp.Kind != "queued" {
		return nil
	}
	return failureOf(s.W.Last())
}

// changeReview is a session's change set: every change, the ones still
// to decide or apply, and the controls that act on all of them.
type changeReview struct {
	BaseGeneration string
	All            []client.CandidateChange
	Open           []changeView
	Approved       int
	// ApproveAll and Validate are offered when the session lists them.
	ApproveAll, Validate *actionView
	// Ready says the approved changes make a candidate to apply, and
	// Invalid that some are approved and don't. Apply is offered when it is
	// this operator's to apply, which takes the admin role.
	Ready, Invalid, Apply bool
	Applied               bool
	// Ends is how many unfinished Work applying would end, and Unheard how many
	// it would leave without news they follow.
	Ends, Unheard int
}

// Deciding says the conversation shows the changes with their controls:
// while some are open and the operator can still act on them. A session that
// ended takes no decision, but what was approved in it can still be applied.
func (c *changeReview) Deciding(ended bool) bool { return len(c.Open) > 0 && (!ended || c.Ready) }

// changeView is a change waiting on the operator, or approved and not yet
// applied: what it adds and removes (Lines), its edits with their before
// and after side by side, and its controls.
type changeView struct {
	client.CandidateChange
	Lines           []changeLine
	Edits           []editView
	Approve, Reject *actionView
}

// editView is one edit of a change.
type editView struct {
	Op, Pointer         string
	Before, After       string
	HasBefore, HasAfter bool
}

// Approved says the change is approved and waiting to be applied.
func (c changeView) Approved() bool { return c.State == changeApproved }

// pageHref is where a page lives.
func pageHref(id string) string { return "/pages/" + url.PathEscape(id) }

// sessionHref is a page showing one session.
func sessionHref(id, work string) string {
	return pageHref(id) + "?" + url.Values{"session": {work}}.Encode()
}

// extensionPages are the pages extensions contribute; a daemon too old to
// list them has none.
func (s *Server) extensionPages(ctx context.Context) []client.ExtensionPage {
	ps, err := s.src.Pages(ctx)
	if err != nil {
		return nil
	}
	return ps
}

// extPage is an extension's page.
func (s *Server) extPage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	id := r.PathValue("id")
	var pg *client.ExtensionPage
	pages, err := s.src.Pages(ctx)
	for i := range pages {
		if pages[i].ID == id {
			pg = &pages[i]
		}
	}
	if pg == nil && err == nil {
		http.NotFound(w, r)
		return
	}
	p := &page{Title: id, Nav: "page:" + id}
	d := extPageData{}
	if err != nil {
		p.Err = errText(err)
		s.render(w, r, "page", p, d)
		return
	}
	p.Title, d.P = pg.Title, *pg
	cfg, err := s.src.Config(ctx)
	if err != nil && !tooOld(err) {
		p.Err = errText(err)
	}
	for _, sc := range cfg.Scopes {
		for _, x := range sc.Extensions {
			if x.Type == pg.Entry {
				d.Scopes = append(d.Scopes, entryScope{ConfigScope: sc, Entry: x.Name})
				break
			}
		}
	}
	if len(d.Scopes) > 0 {
		starting := r.URL.Query().Get("starting") != ""
		err := s.pageSessions(ctx, p, r.URL.Query().Get("session"), starting, &d)
		if d.Session == nil && starting {
			d.Start, d.Starting = nil, true
		}
		if err != nil && p.Err == "" {
			p.Err = errText(err)
		}
	}
	s.render(w, r, "page", p, d)
}

// offers reports whether what provider lists (an action or a panel) is the
// page's entry's in scope: listed by the entry, or by the package that
// declares the page.
func (d *extPageData) offers(provider, scope string) bool {
	name := providerName(provider)
	if name == d.P.Extension {
		return true
	}
	for _, sc := range d.Scopes {
		if sc.ID == scope && sc.Entry == name {
			return true
		}
	}
	return false
}

// action is the entry's action id among actions, if offered.
func (d *extPageData) action(actions []client.Action, scope, id string) (client.Action, bool) {
	i := slices.IndexFunc(actions, func(a client.Action) bool { return a.ID == id && d.offers(a.Provider, scope) })
	if i < 0 {
		return client.Action{}, false
	}
	return actions[i], true
}

// pageSessions finds the open session (or the one asked for) and reads
// it, and otherwise the scope offering a new one. Fresh reads the Work
// again, as just after a start.
func (s *Server) pageSessions(ctx context.Context, p *page, want string, fresh bool, d *extPageData) error {
	in := map[string]bool{}
	for _, sc := range d.Scopes {
		in[sc.ID] = true
	}
	var open *workView
	for _, v := range s.cachedWorld(ctx, fresh).Works {
		if v.Kind != d.P.WorkKind || !in[v.ScopeID] {
			continue
		}
		if v.ID == want || want == "" && (open == nil || v.Updated.After(open.Updated)) {
			open = &v
		}
	}
	// The past sessions are each scope's latest closed, one more than
	// shown in case the one asked for is among them.
	for _, sc := range d.Scopes {
		past, _, err := s.closedWork(ctx, url.Values{"kind": {d.P.WorkKind}, "scope_id": {sc.ID}, "sort": {"-updated"}}, pagePastSessions+1)
		if err != nil && !tooOldList(err) {
			return err
		}
		for _, v := range past {
			if v.ID == want {
				open = &v
			} else {
				d.Past = append(d.Past, v)
			}
		}
	}
	slices.SortFunc(d.Past, func(a, b workView) int { return b.Updated.Compare(a.Updated) })
	d.Past = d.Past[:min(len(d.Past), pagePastSessions)]
	if want != "" && open == nil {
		v, err := s.oneWork(ctx, want)
		if err != nil {
			return err
		}
		if v.Kind == d.P.WorkKind && in[v.ScopeID] {
			open = &v
		}
	}
	if open != nil {
		return s.pageSession(ctx, p, *open, d)
	}
	for _, sc := range d.Scopes {
		panels, err := s.panels(ctx, p, client.ActionTarget{ScopeID: sc.ID})
		if err != nil {
			return err
		}
		for _, x := range panels {
			if d.offers(x.Provider, sc.ID) {
				d.Notes = append(d.Notes, x)
			}
		}
	}
	for _, sc := range d.Scopes {
		actions, err := s.src.Actions(ctx, client.ActionTarget{ScopeID: sc.ID})
		if err != nil {
			if tooOld(err) {
				continue
			}
			return err
		}
		if a, ok := d.action(actions, sc.ID, d.P.Start); ok {
			back := pageHref(d.P.ID) + "?starting=1"
			d.Start, d.StartScope = &actionView{Action: a, Page: p, ScopeID: sc.ID, Back: back}, sc.Name
			d.StartGrants = routeGrants(sc.ConfigScope, d.P.Route)
			return nil
		}
	}
	return nil
}

func (s *Server) pageSession(ctx context.Context, p *page, v workView, d *extPageData) error {
	ss := &extSession{W: v, Scope: v.ScopeID}
	for _, sc := range d.Scopes {
		if sc.ID == v.ScopeID && sc.Name != "" {
			ss.Scope = sc.Name
		}
	}
	d.Session = ss
	back := sessionHref(d.P.ID, v.ID)
	av := func(a client.Action) *actionView { return &actionView{Action: a, Page: p, WorkID: v.ID, Back: back} }
	var actions []client.Action
	if v.Disp.Group != "closed" {
		var err error
		if actions, err = s.src.Actions(ctx, client.ActionTarget{WorkID: v.ID}); err != nil && !tooOld(err) {
			return err
		}
	}
	panels, err := s.src.Panels(ctx, client.ActionTarget{WorkID: v.ID})
	if err != nil && !tooOld(err) {
		return err
	}
	for _, x := range panels {
		if !d.offers(x.Provider, v.ScopeID) {
			continue
		}
		if i := slices.IndexFunc(x.Sections, func(sec client.PanelSection) bool { return len(sec.Messages) > 0 }); i >= 0 && ss.Msgs == nil {
			ss.Lead, ss.Msgs = x.Sections[i].Text, x.Sections[i].Messages
			continue
		}
		ss.Panels = append(ss.Panels, panelView{Panel: x, Page: p, WorkID: v.ID, Own: providerName(x.Provider) == d.P.Extension})
	}
	for _, id := range d.P.Compose {
		// The message box sends text as the input, which an action asking
		// for a secret must never get; its panel control takes the value.
		if a, ok := d.action(actions, v.ScopeID, id); ok && a.Secret == "" {
			ss.Compose = av(a)
			break
		}
	}
	for _, a := range unshown(actions, panelsOf(ss.Panels)) {
		if a.Awaited && d.offers(a.Provider, v.ScopeID) && (ss.Compose == nil || a.ID != ss.Compose.ID) {
			ss.Awaited = append(ss.Awaited, *av(a))
		}
	}
	cand, err := s.src.WorkConfigCandidate(ctx, v.ID)
	var ce *client.Error
	switch {
	case err == nil:
		ss.Changes = review(cand, func(id string) *actionView {
			if id == "" {
				return nil
			}
			if a, ok := d.action(actions, v.ScopeID, id); ok {
				return av(a)
			}
			return nil
		})
	case errors.As(err, &ce) && ce.Status == http.StatusNotFound, tooOld(err):
	default:
		return err
	}
	if ss.Changes != nil && ss.Changes.Applied {
		if doc, err := s.src.Doctor(ctx, false); err == nil {
			ss.Doctor = &doc
		}
	}
	return nil
}

// review lays out a candidate's changes, with the controls the session
// offers now.
func review(c client.ConfigCandidate, act func(id string) *actionView) *changeReview {
	if len(c.Changes) == 0 {
		return nil
	}
	cr := &changeReview{BaseGeneration: c.BaseGeneration, All: c.Changes, ApproveAll: act(c.ApproveAll), Validate: act(c.Validate), Ready: c.Ready || c.CandidateHash != "", Apply: c.CandidateHash != "", Ends: len(c.EndsWork), Unheard: len(c.UnheardWork)}
	for _, x := range c.Changes {
		switch x.State {
		case changeApplied:
			cr.Applied = true
			continue
		case changeApproved:
			cr.Approved++
		case changeProposed:
		default:
			continue
		}
		cv := changeView{CandidateChange: x, Approve: act(x.Approve), Reject: act(x.Reject)}
		edits := x.AllEdits()
		cv.Lines = changeLines(edits)
		for _, e := range edits {
			ev := editView{Op: e.Op, Pointer: e.Pointer}
			ev.Before, ev.HasBefore = jsonText(e.Before)
			ev.After, ev.HasAfter = jsonText(e.After)
			cv.Edits = append(cv.Edits, ev)
		}
		cr.Open = append(cr.Open, cv)
	}
	cr.Invalid = cr.Approved > 0 && !cr.Ready
	return cr
}

// jsonText is a JSON value indented to read, or false when there is none.
func jsonText(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var b bytes.Buffer
	if json.Indent(&b, raw, "", "  ") != nil {
		return string(raw), true
	}
	return b.String(), true
}

// routeGrants are the grants the binding of the scope's first route with
// the handler offers.
func routeGrants(sc client.ConfigScope, handler string) []client.ConfigGrant {
	if handler == "" {
		return nil
	}
	for _, r := range sc.Routes {
		if r.Handler != handler {
			continue
		}
		for _, b := range sc.Bindings {
			if b.Name == r.Binding {
				return b.Grants
			}
		}
		return nil
	}
	return nil
}

// applyChanges applies a session's approved changes as the operator: it
// reads the session's candidate (the base text plus the approved changes,
// with the generation it is based on and its hash) and applies it with that
// expected generation, so a configuration that moved meanwhile is refused
// rather than overwritten.
func (s *Server) applyChanges(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	work := r.PostFormValue("work")
	if work == "" {
		http.Error(w, "apply needs a session", http.StatusBadRequest)
		return
	}
	rc := receipt{Summary: "Apply the approved changes", Call: applyCall, WorkID: work}
	applied, err := s.applyCandidate(ctx, work)
	if err != nil {
		s.record(w, r, "", rc, errors.New(applyErr(err)))
		return
	}
	s.record(w, r, "Applied: generation "+applied.Generation+" is active. The agent hears it next.", rc, nil)
}

// lossNow is sessionLoss as things stand now, for a session read outside
// its page. Changes that can't be read may be lost, so it says so.
func (s *Server) lossNow(ctx context.Context, v workView) string {
	c, err := s.src.WorkConfigCandidate(ctx, v.ID)
	var ce *client.Error
	switch {
	case err == nil:
		return sessionLoss(v, review(c, func(string) *actionView { return nil }))
	case errors.As(err, &ce) && ce.Status == http.StatusNotFound, tooOld(err):
		return sessionLoss(v, nil)
	}
	return strings.TrimSpace(sessionLoss(v, nil) + " Any change you haven't applied may be dropped.")
}

// endSession ends a page's session, which is the operator's cancellation of
// its Work. What ending it would lose is asked about first, read now, since
// the page may have been drawn before the agent proposed something.
func (s *Server) endSession(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	work, err := s.src.Work(ctx, r.PostFormValue("work"))
	if err != nil {
		s.done(w, r, "", err)
		return
	}
	v := newWork(work, nil, nil, s.opts.Now())
	if v.Disp.Group == "closed" {
		s.done(w, r, "The session had already ended.", nil)
		return
	}
	if r.PostFormValue("confirmed") == "" && s.lossNow(ctx, v) != "" {
		http.Redirect(w, r, confirmHref("end-session", v, back(r)), http.StatusSeeOther)
		return
	}
	res, err := s.src.CancelWork(ctx, work.ID, work.Revision, "Session ended by the operator", s.opts.NewKey())
	rc := receipt{Summary: "End session", Call: "POST /v1/work/" + shortPath(work.ID) + "/cancel", Event: res.EventID, WorkID: work.ID, Work: workName(v)}
	s.record(w, r, "Session ended.", rc, err)
}

// errNothingToApply refuses apply while nothing approved makes a candidate.
var errNothingToApply = &client.Error{Status: http.StatusNotFound, Code: "not_found"}

// errAdminApplies refuses apply to an operator the daemon gave no config to
// apply, because they don't hold the admin role.
var errAdminApplies = &client.Error{Status: http.StatusForbidden, Code: "forbidden_role", Message: "applying the approved changes needs the admin role"}

func (s *Server) applyCandidate(ctx context.Context, work string) (client.ConfigApplied, error) {
	c, err := s.src.WorkConfigCandidate(ctx, work)
	if err != nil {
		return client.ConfigApplied{}, err
	}
	if c.CandidateHash == "" {
		if c.Ready {
			return client.ConfigApplied{}, errAdminApplies
		}
		return client.ConfigApplied{}, errNothingToApply
	}
	return s.src.ApplyConfigText(ctx, []byte(c.ConfigText), c.CandidateHash, c.BaseGeneration, s.opts.NewKey())
}

// applyErr says why apply was refused.
func applyErr(err error) string {
	var e *client.Error
	switch {
	case errors.As(err, &e) && e.Code == codeConflict:
		return "The configuration changed since these changes were based on it, so nothing was applied. Reload, review the changes again and apply."
	case errors.As(err, &e) && e.Status == http.StatusNotFound:
		return "This session has nothing to apply: approve a change, and validate the approved changes to see what stops them."
	case errors.As(err, &e) && e.Message != "":
		out := "Not applied: " + e.Message + " (" + e.Code + ")"
		// A new folder's problems show only here: the session validates
		// without reading it. The rest don't fit the flash's cookie.
		const most = 3
		for i, d := range e.Details {
			if i == most {
				out += fmt.Sprintf("; and %d more", len(e.Details)-most)
				break
			}
			out += "; " + d.Path + ": " + d.Message
		}
		return out
	}
	return "Not applied: " + errText(err)
}

// navPage is a page in the navigation.
type navPage struct {
	ID, Title, Href string
	// Config says the page is a place to change configuration
	// (client.ExtensionPage.ProposesConfig).
	Config bool
}

// navPages are the extension pages for the navigation, cached briefly:
// every page draws them.
func (s *Server) navPages(ctx context.Context) []navPage {
	read := func() []navPage {
		var out []navPage
		for _, p := range s.extensionPages(ctx) {
			out = append(out, navPage{ID: p.ID, Title: p.Title, Href: pageHref(p.ID), Config: p.ProposesConfig})
		}
		return out
	}
	// Acting for each person, each reads their own, without the lock, so
	// no one's page waits on another's call.
	if !s.shared() {
		return read()
	}
	s.pmu.Lock()
	defer s.pmu.Unlock()
	now := s.opts.Now()
	if s.pat.IsZero() || now.Sub(s.pat) > worldTTL || now.Before(s.pat) {
		s.pcache, s.pat = read(), now
	}
	return s.pcache
}
