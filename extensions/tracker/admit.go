package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// AnyAuthor in admit.authors admits every kind of author.
const AnyAuthor = "*"

// Admit is whose issues start Work and whose comments its agent hears.
type Admit struct {
	// Authors are the admitted kinds of author, in the service's own words
	// (AuthorKinds), or AnyAuthor. Unset, only the team's own people are.
	Authors []string `json:"authors,omitempty"`
}

// AuthorKinds are a service's words for what an author is to the team. Own is
// the team's own people, whom an entry always admits; Outside is everyone else
// the service can tell apart, whom it admits only when admit.authors says so.
type AuthorKinds struct {
	Own     string
	Outside []string
}

// parse reads the kinds an entry admits, nil for the default, and adds to ce
// what is wrong with the list.
func (a *Admit) parse(ce *extension.ConfigError) []string {
	if a == nil {
		return nil
	}
	return ConfigAuthors(ce, a.Authors)
}

// ConfigAuthors is Admit's parse of an admit.authors list, for an entry whose
// admit says more than Admit does.
func ConfigAuthors(ce *extension.ConfigError, authors []string) []string {
	if authors == nil {
		return nil
	}
	if len(authors) == 0 {
		ce.Add("/admit/authors", "missing_authors", "admit.authors must name at least one kind of author, or \"*\" for anyone")
		return nil
	}
	out := make([]string, 0, len(authors))
	for _, k := range authors {
		out = append(out, strings.ToLower(strings.TrimSpace(k)))
	}
	return out
}

// Check adds to ce each of an entry's admit.authors that names a kind the
// service doesn't have, and a list that leaves out the team's own people. The
// service doesn't always say who an author is, and one it says nothing about
// is taken for the team's own, so a list without them couldn't be kept.
func (k AuthorKinds) Check(ce *extension.ConfigError, authors []string) {
	if authors == nil || slices.Contains(authors, AnyAuthor) {
		return
	}
	known := true
	for i, a := range authors {
		if a != k.Own && !slices.Contains(k.Outside, a) {
			known = false
			ce.Add(extension.ConfigPointer("admit", "authors", i), "unknown_author", fmt.Sprintf("admit.authors takes %s, %s or \"*\"", k.Own, strings.Join(k.Outside, ", ")))
		}
	}
	if known && !slices.Contains(authors, k.Own) {
		ce.Add("/admit/authors", "own_not_admitted", fmt.Sprintf("admit.authors must include %q: your own people always start Work", k.Own))
	}
}

// Admits reports whether the entry admits an author of kind, "" being the
// team's own people and anyone the service says nothing about.
func (s Settings) Admits(kind string) bool { return Admits(s.Authors, kind) }

// Admits is Settings.Admits for an entry whose admit.authors is authors.
func Admits(authors []string, kind string) bool {
	return kind == "" || slices.Contains(authors, AnyAuthor) || slices.Contains(authors, kind)
}

// admitsOutside are the kinds outside the team the entry admits, for doctor.
func (s Settings) admitsOutside(k AuthorKinds) []string { return k.Admitted(s.Authors) }

// Admitted are the kinds outside the team that authors, an entry's
// admit.authors, admits.
func (k AuthorKinds) Admitted(authors []string) []string {
	var out []string
	for _, kind := range k.Outside {
		if Admits(authors, kind) {
			out = append(out, kind)
		}
	}
	return out
}

// notAdmitted says why the entry doesn't admit an author, and the setting that
// would change it.
func (r Route) notAdmitted(s Settings, what, author, kind string) string {
	return r.Authors.NotAdmitted(s.Authors, what, author, kind)
}

// NotAdmitted is Route's notAdmitted for an entry whose admit.authors is
// authors.
func (k AuthorKinds) NotAdmitted(authors []string, what, author, kind string) string {
	if author == "" {
		author = "(unknown)"
	}
	list := append([]string{}, authors...)
	if len(list) == 0 && k.Own != "" {
		list = append(list, k.Own)
	}
	want, _ := json.Marshal(append(list, kind))
	return fmt.Sprintf("the %s's author %s is outside your organisation (%s), and the entry's admit.authors doesn't name %q; set it to %s", what, author, kind, kind, want)
}

// outsider is the kind of an author outside the team, "" for anyone the entry
// always admits: the team's own people, an author the service says nothing
// about, and the account the connection signs in as, whatever its kind, so
// the follow-up issues its agents file start. Failing to learn that account is
// an error, since a comment is judged once: taken for a stranger's, it would
// never be heard.
func outsider(ctx context.Context, svc Service, id, kind string) (string, error) {
	if kind == "" || id == "" {
		return kind, nil
	}
	own, err := svc.Account(ctx)
	if err != nil {
		return "", err
	}
	if own == id {
		return "", nil
	}
	return kind, nil
}

// marked is c's agent mark, nil when a person outside the team wrote it: a
// mark can be copied, and theirs is no agent of this team's.
func (c Comment) marked(kind string) *Agent {
	if kind != "" && !c.Bot {
		return nil
	}
	return c.Agent
}

// Render tells an agent of an issue or a comment by someone outside the
// team. The heading says so in words that are all this extension's own.
// Everything the author chose is in the quotation below it: what they wrote,
// their name, the title, and the link, which Linear ends with words of the
// title. No line or clause of theirs so reads as a heading, an event or a
// teammate's. The generic renderer, which shows everyone else's, does neither.
func (x *Extension) Render(_ context.Context, e domain.Event) (string, bool) {
	return RenderEvent(x.k.Type, e)
}

// RenderOutside is what an agent is told of something an author outside the
// team wrote at a time: a heading, for which what names it in the extension's
// own words, and then, quoted, each label and value the author chose and the
// body.
func RenderOutside(what, kind string, at time.Time, body string, chosen ...[2]string) string {
	s := fmt.Sprintf("### %s by an author who is outside your organisation (%s)", what, kind)
	if !at.IsZero() {
		s += " (" + at.UTC().Format(time.RFC3339) + ")"
	}
	var said []string
	for _, c := range chosen {
		if v := strings.TrimSpace(oneLine(c[1])); v != "" {
			said = append(said, c[0]+": "+v)
		}
	}
	if q := quoted(strings.Join(said, "\n") + "\n\n" + body); q != "" {
		s += "\n\n" + q
	}
	return s
}

// RenderEvent is Render for the tracker typ.
func RenderEvent(typ string, e domain.Event) (string, bool) {
	t := TypesOf(typ)
	render := func(what, kind, body string, chosen ...[2]string) string {
		return RenderOutside(what, kind, e.OccurredAt, body, chosen...)
	}
	switch e.Type {
	case t.IssueOpen, t.IssueClosed:
		var p IssuePayload
		if e.Data.Schema != t.SchemaIssue || json.Unmarshal(e.Data.Data, &p) != nil || p.AuthorKind == "" {
			return "", false
		}
		return render(fmt.Sprintf("%s (%s)", p.Key, p.State), p.AuthorKind, p.Body, [2]string{"Title", p.Title}, [2]string{"Author", p.Author}, [2]string{"Link", p.URL}), true
	case t.CommentHuman, t.CommentBot, t.CommentAgent:
		var p CommentPayload
		if e.Data.Schema != t.SchemaComment || json.Unmarshal(e.Data.Data, &p) != nil || p.AuthorKind == "" {
			return "", false
		}
		return render("Comment on "+p.Issue, p.AuthorKind, p.Body, [2]string{"Author", p.Author}, [2]string{"Link", p.URL}), true
	case t.ClaimRequested:
		// The issue it carries may be anyone's words, and the view marks whose.
		if e.CorrelationKey == nil {
			return "", false
		}
		key, _, _ := ParseIssueKey(e.CorrelationKey.ExternalID)
		return fmt.Sprintf("### Claimed by hand\nYour operator claimed %s for you, whatever its labels, status and author; `call %s` shows it.", key, typ+OpIssueView), true
	}
	return "", false
}

var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n")

// quoted is what somebody wrote, as a Markdown quotation.
func quoted(text string) string {
	text = strings.TrimSpace(lineBreaks.Replace(text))
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight("> "+l, " ")
	}
	return strings.Join(lines, "\n")
}

// oneLine is a name somebody chose, on one line.
func oneLine(s string) string { return strings.ReplaceAll(lineBreaks.Replace(s), "\n", " ") }

// accountFor bounds how long AccountMemo answers from memory.
const accountFor = 10 * time.Minute

// AccountMemo keeps the account a connection signs in as, for a Service's
// Account, so that a scan doesn't ask for it for every outside author.
type AccountMemo struct {
	mu sync.Mutex
	id string
	at time.Time
}

// Get is the account, read with read when it isn't known. A service that
// definitely refuses to say has none to give ("").
func (a *AccountMemo) Get(now time.Time, read func() (string, error)) (string, error) {
	a.mu.Lock()
	id, at := a.id, a.at
	a.mu.Unlock()
	if !at.IsZero() && now.Sub(at) < accountFor {
		return id, nil
	}
	id, err := read()
	if err != nil && !Refused(err) {
		return "", err
	}
	a.mu.Lock()
	a.id, a.at = id, now
	a.mu.Unlock()
	return id, nil
}

// admitField is the admit entry field for the operator's catalogue.
func admitField(k AuthorKinds) protocol.FieldDecl {
	return protocol.FieldDecl{Name: "admit", Help: fmt.Sprintf(`{"authors": ["%s", …]}: whose issues start Work and whose comments its agent hears, of %s, or "*" for anyone; %s is required`,
		k.Own, strings.Join(append([]string{k.Own}, k.Outside...), ", "), k.Own), Default: k.Own}
}
