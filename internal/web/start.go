package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// The Start Work page is a form in front of POST /v1/work, the route the
// CLI's work create uses, made as the person signed in. It offers only the
// scopes the daemon says that person may operate (GET /v1/scopes?may=operate),
// so a person with view alone is offered nothing. The daemon still checks
// the role and the scope's grant on the create itself and refuses a
// forged post. The form carries its own Idempotency-Key, made when it is
// drawn, so submitting it twice starts one Work.

// startSchema is the schema of the task the form gives a Work: its title
// and text, the common fields executors read from a payload.
const startSchema = "operator.task.v1"

// defaultStartKind is the kind the form suggests: Work an operator started.
const defaultStartKind = "manual.task"

// startView is the Start Work form.
type startView struct {
	Page *page
	// Scopes are the enabled scopes the person may operate, each with its
	// bindings.
	Scopes []client.Scope
	// Target is the chosen scope and binding (startTarget); Kind, Title
	// and Text are what was typed, kept across a refusal.
	Target, Kind, Title, Text string
	// Key is the Idempotency-Key the form submits.
	Key string
	// Unsupported says the daemon can't list the scopes the person may
	// operate (it predates may=operate).
	Unsupported bool
}

// Choices are the form's scope and binding options. Each says its scope,
// since a closed picker shows nothing but the option; two scopes of one name
// are told apart by ID. The only choice is chosen.
func (v startView) Choices() []startOption {
	name := scopeNamer(v.Scopes)
	named := map[string]int{}
	for _, sc := range v.Scopes {
		named[name(sc.ID)]++
	}
	var out []startOption
	for _, sc := range v.Scopes {
		scope := name(sc.ID)
		if named[scope] > 1 {
			scope += " (" + sc.ID + ")"
		}
		for _, b := range sc.Bindings {
			t := startTarget(sc.ID, b.Name)
			out = append(out, startOption{Value: t, Label: joinDot(scope, b.Name, b.Executor), On: t == v.Target})
		}
	}
	if len(out) == 1 {
		out[0].On = true
	}
	return out
}

// Chosen reports whether one of the choices is chosen. When none is, the
// form asks for one rather than starting on whichever comes first.
func (v startView) Chosen() bool {
	return slices.ContainsFunc(v.Choices(), func(o startOption) bool { return o.On })
}

type startOption struct {
	Value, Label string
	On           bool
}

// startTarget is one option's value: the scope and binding as a query
// string, so neither name needs a separator it can't contain.
func startTarget(scope, binding string) string {
	return url.Values{"scope": {scope}, "binding": {binding}}.Encode()
}

// parseTarget reads startTarget's value back.
func parseTarget(v string) (scope, binding string, ok bool) {
	q, err := url.ParseQuery(v)
	if err != nil {
		return "", "", false
	}
	scope, binding = q.Get("scope"), q.Get("binding")
	return scope, binding, scope != "" && binding != ""
}

// operableScopes are the enabled scopes the person r is for may operate.
func (s *Server) operableScopes(ctx context.Context) ([]client.Scope, error) {
	return listAll(ctx, url.Values{"may": {"operate"}, "enabled": {"true"}, "limit": {"200"}}, s.src.Scopes)
}

// mayStart reports whether the person may start Work anywhere, for the
// Work list's Start Work button.
func (s *Server) mayStart(ctx context.Context) bool {
	scopes, err := s.operableScopes(ctx)
	if err != nil {
		return false
	}
	for _, sc := range scopes {
		if len(sc.Bindings) > 0 {
			return true
		}
	}
	return false
}

// unsupportedFilter reports a daemon that doesn't know a list filter.
func unsupportedFilter(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && e.Status == http.StatusBadRequest && e.Code == "invalid_filter"
}

func (s *Server) startPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := startView{Kind: defaultStartKind}
	if sc, b := q.Get("scope"), q.Get("binding"); sc != "" && b != "" {
		v.Target = startTarget(sc, b)
	}
	s.renderStart(w, r, v, nil)
}

// renderStart draws the form, and err when the last submission failed. It
// keeps v.Key when one is set (a create the daemon gave no answer to, which
// may have been made) and otherwise makes a fresh one.
func (s *Server) renderStart(w http.ResponseWriter, r *http.Request, v startView, err error) {
	ctx, cancel := call(r)
	defer cancel()
	p := &page{Title: "Start Work", Nav: "runs"}
	v.Page = p
	scopes, lerr := s.operableScopes(ctx)
	switch {
	case unsupportedFilter(lerr):
		v.Unsupported = true
	case lerr != nil:
		p.Err = errText(lerr)
	default:
		v.Scopes = scopes
	}
	if err != nil {
		p.Err, p.Status = errText(err), statusOf(err)
	}
	if v.Key == "" {
		v.Key = s.opts.NewKey()
	}
	s.render(w, r, "start", p, v)
}

// maxStartForm bounds the form: a task's text and the rest.
const maxStartForm = 256 << 10

// startWork creates the Work the form asks for and opens its page.
func (s *Server) startWork(w http.ResponseWriter, r *http.Request) {
	v := startView{
		Target: r.PostFormValue("target"),
		Kind:   strings.TrimSpace(r.PostFormValue("kind")),
		Title:  strings.TrimSpace(r.PostFormValue("title")),
		Text:   strings.TrimSpace(r.PostFormValue("text")),
	}
	key := r.PostFormValue("key")
	scope, binding, ok := parseTarget(v.Target)
	var bad string
	switch {
	case !ok:
		bad = "Choose a scope and binding."
	case v.Kind == "":
		bad = "Give the Work a kind."
	case v.Title == "" && v.Text == "":
		bad = "Say what the Work is for: a title, a task or both."
	case key == "":
		bad = "The form has no Idempotency-Key; reload it and submit again."
	}
	if bad != "" {
		s.renderStart(w, r, v, &client.Error{Status: http.StatusBadRequest, Code: "malformed", Message: bad})
		return
	}
	task := map[string]string{}
	if v.Title != "" {
		task["title"] = v.Title
	}
	if v.Text != "" {
		task["body"] = v.Text
	}
	data, err := json.Marshal(task)
	if err != nil {
		s.renderStart(w, r, v, err)
		return
	}
	ctx, cancel := call(r)
	defer cancel()
	out, err := s.src.CreateWork(ctx, client.WorkRequest{ScopeID: scope, Kind: v.Kind, Binding: binding, Context: &client.Payload{Schema: startSchema, Data: data}}, key)
	if err != nil {
		var refused *client.Error
		if !errors.As(err, &refused) {
			// No answer (a timeout, a dropped connection): the daemon may
			// have made the Work. Submitting again with the same key
			// replays that create rather than making a second, or is
			// refused idempotency_conflict if the request changed.
			v.Key = key
		}
		s.renderStart(w, r, v, err)
		return
	}
	// Unread, the scope goes by its ID.
	scopes, _ := s.operableScopes(ctx)
	flashWith(w, flashNote{Text: "Started " + v.Kind + " Work in " + scopeNamer(scopes)(scope) + " on " + binding, Call: "POST /v1/work · Idempotency-Key", Event: out.EventID})
	http.Redirect(w, r, workHref(out.Work.ID, 0), http.StatusSeeOther)
}

// sendMessage sends what a person wrote on a Work's page to the Work, as an
// operator's message (extension.TypeOperatorMessage).
func (s *Server) sendMessage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	text := strings.TrimSpace(r.PostFormValue("text"))
	switch {
	case text == "":
		s.done(w, r, "", errors.New("write a message to send"))
		return
	case len(text) > extension.MaxEventText:
		s.done(w, r, "", errors.New("the message is too long to send; shorten it"))
		return
	}
	work, err := s.src.Work(ctx, r.PostFormValue("work"))
	if err != nil {
		s.done(w, r, "", err)
		return
	}
	data, err := json.Marshal(extension.OperatorMessage{Text: text})
	if err != nil {
		s.done(w, r, "", err)
		return
	}
	key := s.opts.NewKey()
	label := workName(newWork(work, nil, nil, s.opts.Now()))
	e, err := s.src.SubmitEvent(ctx, client.EventRequest{ScopeID: work.ScopeID, WorkID: work.ID, Type: extension.TypeOperatorMessage, DeliveryID: "web/" + key, Data: &client.Payload{Schema: extension.SchemaOperatorMessage, Data: data}}, key)
	s.record(w, r, "Sent your message to "+label+".", receipt{WorkID: work.ID, Work: label, Call: "POST /v1/events", Summary: "Message", Event: e.ID}, err)
}

// limitStartForm caps the form's body before anything reads it.
func limitStartForm(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxStartForm)
		next(w, r)
	}
}
