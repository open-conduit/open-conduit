package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/client"
)

// The admin pages put what an operator would otherwise need a shell on the
// daemon's machine for in the browser: secrets, operator credentials and
// doctor with secrets checked. Each is a management call made as the person
// signed in, so the daemon's role check is the only gate: the view decides
// nothing about who may do what, and shows the daemon's refusal.
//
// A secret's value goes from the form to PUT /v1/secrets/{name} and nowhere
// else: never into a flash, a receipt, a redirect or a page. An issued token
// is drawn once, in the response to the POST that issued it (every response
// is no-store), and never travels in a flash cookie.

// doctorTimeout bounds doctor with secrets checked, which tries each
// credential against its service.
const doctorTimeout = 45 * time.Second

// adminView is one admin page.
type adminView struct {
	Tab     string
	Refused string
	Secrets []client.Secret
	// DefaultStore is where a write naming no store goes ("" for the
	// keyring, else the file).
	DefaultStore string
	Operators    []client.Operator
	Issued       *client.IssuedOperator
	IssuedTo     string
	Doctor       *client.Doctor
	Checked      bool
	// now is when the page is drawn, which an expiry is judged against.
	now time.Time
}

// operatorRow is a credential and whether it still works: active, revoked
// or expired.
type operatorRow struct {
	client.Operator
	State string
}

// operatorLists are the credentials as the page groups them: the active
// ones given to people, the active ones the daemon or its host made for
// itself, and those that no longer work, the latest first.
type operatorLists struct{ People, Host, Ended []operatorRow }

// Listed groups the page's operators.
func (v adminView) Listed() operatorLists {
	var l operatorLists
	for _, o := range v.Operators {
		row := operatorRow{Operator: o, State: "active"}
		if at := parseTime(o.ExpiresAt); !at.IsZero() && !v.now.Before(at) {
			row.State = "expired"
		}
		if o.RevokedAt != "" {
			row.State = "revoked"
		}
		switch {
		case row.State != "active":
			l.Ended = append(l.Ended, row)
		case o.ForHost:
			l.Host = append(l.Host, row)
		default:
			l.People = append(l.People, row)
		}
	}
	slices.SortStableFunc(l.Ended, func(a, b operatorRow) int {
		return parseTime(b.CreatedAt).Compare(parseTime(a.CreatedAt))
	})
	return l
}

// secretUse is where a secret is read, as the page names it: its scope or
// connection, linked, else the config pointer.
type secretUse struct{ Kind, Name, Href, Secret, Pointer string }

// secretUses are x's uses. An older daemon gives only the pointers.
func secretUses(x client.Secret) []secretUse {
	var out []secretUse
	if len(x.UsedBy) == 0 {
		for _, p := range x.ReferencedBy {
			out = append(out, secretUse{Pointer: p})
		}
		return out
	}
	for _, u := range x.UsedBy {
		use := secretUse{Kind: u.Kind, Name: u.Name, Secret: u.Secret, Pointer: u.Pointer}
		if use.Name == "" {
			use.Name = u.ID
		}
		switch u.Kind {
		case "scope":
			use.Href = "/config?" + url.Values{"scope": {u.ID}}.Encode()
		case "connection":
			use.Href = "/config#connection-" + url.PathEscape(u.ID)
		}
		out = append(out, use)
	}
	return out
}

// adminRender draws tab, turning the daemon's role refusal into the page's
// own state with its status.
func (s *Server) adminRender(w http.ResponseWriter, r *http.Request, title string, v adminView, err error) {
	p := &page{Title: title, Nav: "admin", Tab: v.Tab}
	v.now = s.opts.Now()
	if err != nil {
		var e *client.Error
		if errors.As(err, &e) && e.Status == http.StatusForbidden {
			v.Refused, p.Status = e.Message, http.StatusForbidden
		} else {
			p.Err = errText(err)
		}
	}
	s.render(w, r, "admin", p, v)
}

func (s *Server) secretsPage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	list, err := s.src.SecretListing(ctx)
	s.adminRender(w, r, "Secrets", adminView{Tab: "secrets", Secrets: list.Secrets, DefaultStore: list.DefaultStore}, err)
}

// maxSecretForm bounds a form carrying a secret: the largest value the store
// takes (64 KiB) and the rest of the form.
const maxSecretForm = 80 << 10

// secretForm parses a form that may carry a secret before anything else
// reads it. The body is capped below the memory allowed for parsing, so an
// uploaded value is never spooled to a temporary file.
func (s *Server) secretForm(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxSecretForm)
		err := r.ParseForm()
		if err == nil {
			err = r.ParseMultipartForm(2 * maxSecretForm)
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		if err != nil && !errors.Is(err, http.ErrNotMultipart) {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "that value is too large: a secret can be at most 64 KiB", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "could not read the form", http.StatusBadRequest)
			return
		}
		next(w, r)
	}
}

// secretValue is the value a secret form carries, typed or from a chosen
// file, and what is wrong with it if it can't be stored. A password box
// removes line breaks from what is pasted into it, so a multi-line value
// such as a PEM key comes from a file. A file's trailing line ending is
// dropped, as open-conduit secret set drops it. The problem never quotes
// the value.
func secretValue(r *http.Request) (value, problem string) {
	typed := r.PostFormValue("value")
	var file *multipart.FileHeader
	if r.MultipartForm != nil {
		// A browser sends an unused file input as an empty, unnamed part.
		if files := r.MultipartForm.File["value_file"]; len(files) > 0 && (files[0].Filename != "" || files[0].Size > 0) {
			file = files[0]
		}
	}
	if file == nil {
		if strings.Contains(typed, "-----BEGIN ") && !strings.Contains(typed, "\n") {
			return "", "That looks like a multi-line key, and this box removes its line breaks. Choose the key's file instead."
		}
		return typed, ""
	}
	if typed != "" {
		return "", "Enter a value or choose a file, not both."
	}
	f, err := file.Open()
	if err != nil {
		return "", "Could not read that file."
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return "", "Could not read that file."
	}
	if !utf8.Valid(b) {
		return "", "That file isn't text, so it can't be stored as a secret."
	}
	value = strings.TrimRight(string(b), "\r\n")
	if value == "" {
		return "", "That file is empty."
	}
	return value, ""
}

// storeSecret stores the form's value. Only the name is ever repeated.
func (s *Server) storeSecret(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	name := strings.TrimSpace(r.PostFormValue("name"))
	value, problem := secretValue(r)
	if problem == "" && (name == "" || value == "") {
		problem = "A secret needs a name and a value."
	}
	if problem != "" {
		flash(w, problem, true)
		http.Redirect(w, r, "/secrets", http.StatusSeeOther)
		return
	}
	out, err := s.src.SetSecret(ctx, name, value, r.PostFormValue("store"))
	if err != nil {
		// Not the name: a value pasted into the wrong box must not come back.
		flash(w, "Could not store the secret: "+errText(err), true)
	} else {
		flash(w, "Stored "+out.Name+" as "+out.Reference+".", false)
	}
	http.Redirect(w, r, "/secrets", http.StatusSeeOther)
}

func (s *Server) removeSecret(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	name := r.PostFormValue("name")
	if err := s.src.DeleteSecret(ctx, name); err != nil {
		flash(w, "Could not remove "+name+": "+errText(err), true)
	} else {
		flash(w, "Removed "+name+".", false)
	}
	http.Redirect(w, r, "/secrets", http.StatusSeeOther)
}

// answerSecret takes the value an extension's action asked for. The name
// comes from the daemon's own listing of the action, never the form. The
// value goes only to the secret store (admin, checked by the daemon), and
// the action is invoked with the name. A name already stored isn't
// replaced from here, since whoever wrote the prompt chose the name: an
// empty value uses the stored one, and replacing it is the Secrets page's.
func (s *Server) answerSecret(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	t := client.ActionTarget{ScopeID: r.PostFormValue("scope"), WorkID: r.PostFormValue("work")}
	provider, id := r.PostFormValue("provider"), r.PostFormValue("action")
	fail := func(text string) {
		flash(w, text, true)
		http.Redirect(w, r, back(r), http.StatusSeeOther)
	}
	if (t.ScopeID == "") == (t.WorkID == "") {
		http.Error(w, "an action needs a scope or Work", http.StatusBadRequest)
		return
	}
	value, problem := secretValue(r)
	if problem != "" {
		fail(problem)
		return
	}
	offered, err := s.src.Actions(ctx, t)
	if err != nil {
		fail(actionsErr(err))
		return
	}
	i := slices.IndexFunc(offered, func(a client.Action) bool { return a.Provider == provider && a.ID == id && a.Secret != "" })
	if i < 0 {
		fail("That request for a secret is no longer open.")
		return
	}
	a := offered[i]
	stored, err := s.src.Secrets(ctx)
	if err != nil {
		fail("Storing a secret needs the admin role: " + errText(err))
		return
	}
	wrote := false
	exists := slices.ContainsFunc(stored, func(x client.Secret) bool { return x.Name == a.Secret && x.Resolves })
	switch {
	case value == "" && !exists:
		fail("Enter a value for " + a.Secret + ".")
		return
	case value != "" && exists:
		fail(a.Secret + " is already stored. Leave the value empty to use it, or replace it on the Secrets page first.")
		return
	case value != "":
		if _, err := s.src.SetSecret(ctx, a.Secret, value, ""); err != nil {
			fail("Could not store " + a.Secret + ": " + errText(err))
			return
		}
		wrote = true
	}
	res, err := s.src.InvokeAction(ctx, t, provider, id, a.Secret, s.opts.NewKey())
	rc := receipt{Summary: a.Label + " · " + a.Secret, Call: actionCall(t, provider, id), Event: res.Event.ID, WorkID: t.WorkID}
	text := "Using the stored " + a.Secret + "."
	if wrote {
		text = "Stored " + a.Secret + "."
		rc.Call = "PUT /v1/secrets/" + url.PathEscape(a.Secret) + ", then " + rc.Call
		if err != nil {
			// The value is safe: the retry only has to send the action.
			err = fmt.Errorf("%s is stored, but passing it on failed: %w. Leave the value empty to try again", a.Secret, err)
		}
	}
	if res.Message != "" {
		text += " " + res.Message
	}
	s.record(w, r, text, rc, err)
}

func (s *Server) operatorsPage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	list, err := s.src.Operators(ctx)
	s.adminRender(w, r, "Operators", adminView{Tab: "operators", Operators: list}, err)
}

// issueOperator issues a credential and draws its token in this response,
// the only time it is shown.
func (s *Server) issueOperator(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	name := strings.TrimSpace(r.PostFormValue("name"))
	out, err := s.src.IssueOperator(ctx, client.OperatorRequest{Name: name, Role: r.PostFormValue("role"), TTL: strings.TrimSpace(r.PostFormValue("ttl"))})
	if err != nil {
		var e *client.Error
		if !errors.As(err, &e) || e.Status != http.StatusForbidden {
			flash(w, "Could not issue a credential for "+name+": "+errText(err), true)
			http.Redirect(w, r, "/operators", http.StatusSeeOther)
			return
		}
		s.adminRender(w, r, "Operators", adminView{Tab: "operators"}, err)
		return
	}
	list, lerr := s.src.Operators(ctx)
	s.adminRender(w, r, "Operators", adminView{Tab: "operators", Operators: list, Issued: &out, IssuedTo: name}, lerr)
}

func (s *Server) revokeOperator(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	id := r.PostFormValue("token_id")
	if _, err := s.src.Revoke(ctx, id, formReason(r, "revoked from the web view"), s.opts.NewKey()); err != nil {
		flash(w, "Could not revoke: "+errText(err), true)
	} else {
		flash(w, "Revoked credential "+id+".", false)
	}
	http.Redirect(w, r, "/operators", http.StatusSeeOther)
}

func (s *Server) doctorPage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	v := adminView{Tab: "doctor"}
	d, err := s.src.Doctor(ctx, false)
	if err == nil {
		v.Doctor = &d
	}
	s.adminRender(w, r, "Doctor", v, err)
}

// checkDoctor runs doctor with secrets checked. It is a POST because it
// resolves every reference and tries each credential against its service.
func (s *Server) checkDoctor(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), doctorTimeout)
	defer cancel()
	d, err := s.src.Doctor(ctx, true)
	if err != nil {
		s.adminRender(w, r, "Doctor", adminView{Tab: "doctor"}, err)
		return
	}
	s.adminRender(w, r, "Doctor", adminView{Tab: "doctor", Doctor: &d, Checked: true}, nil)
}
