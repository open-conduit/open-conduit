package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// The page under test is a test package's, so nothing here leans on a
// first-party extension: "notes" declares a page whose sessions are
// notes.session Work, started by its entry's start action.
var notesPage = client.ExtensionPage{Extension: "notes", ID: "notes", Title: "Notes", Summary: "Take notes with an agent.", Entry: "notes", WorkKind: "notes.session", Start: "start", Compose: []string{"answer", "message"}, Route: "notes"}

const (
	notesHref = "/pages/notes"
	sessionID = "notes/desk/abc"
)

func pageFake(t *testing.T) (*fake, *Server) {
	t.Helper()
	f, s, _ := setup(t)
	f.work = map[string]client.Work{}
	f.panels = map[string][]client.Panel{}
	f.pages = []client.ExtensionPage{notesPage}
	f.config = &client.Config{Generation: "1", Scopes: []client.ConfigScope{
		{ID: "desk", Name: "Desk", Enabled: true, Extensions: []client.ConfigExtension{{Name: "jot", Type: "notes"}}},
		{ID: "repo", Name: "Repo", Enabled: true, Extensions: []client.ConfigExtension{{Name: "github", Type: "github"}}},
	}}
	return f, s
}

func get(t *testing.T, s *Server, target string) string {
	t.Helper()
	w := do(s.Handler(addr), "GET", target, nil, s)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d\n%s", target, w.Code, w.Body.String())
	}
	return w.Body.String()
}

func TestPageIsInTheNavigationAndUnknownPagesAreNotFound(t *testing.T) {
	_, s := pageFake(t)
	body := get(t, s, "/")
	if !strings.Contains(body, `<a href="/pages/notes" class="nav-item">Notes</a>`) {
		t.Fatalf("no nav item:\n%s", body)
	}
	if body := get(t, s, notesHref); !strings.Contains(body, `<a href="/pages/notes" class="nav-item is-on" aria-current="page">Notes</a>`) {
		t.Fatalf("the page's nav item is not current:\n%s", body)
	}
	if w := do(s.Handler(addr), "GET", "/pages/other", nil, s); w.Code != http.StatusNotFound {
		t.Fatalf("unknown page: %d", w.Code)
	}
}

func TestPageOffersTheStartActionWithChoicesAndGrants(t *testing.T) {
	f, s := pageFake(t)
	f.config.Scopes[0].Routes = []client.ConfigRoute{{Route: client.Route{Name: "notes", Handler: "notes", Binding: "agent"}}}
	f.config.Scopes[0].Bindings = []client.ConfigBinding{{Name: "agent", Executor: "claude-code", Grants: []client.ConfigGrant{{Name: "shell", Label: "A shell on this machine"}, {Name: "connectors"}}}}
	f.actions["desk"] = []client.Action{
		{Provider: "desk/other", ID: "start", Label: "Not this one"},
		{Provider: "desk/jot", ID: "start", Label: "Start a notes session", Prompt: "the model", Choices: []string{"opus", "sonnet"}},
	}
	body := get(t, s, notesHref)
	for _, want := range []string{"Take notes with an agent.", `name="scope" value="desk"`, `name="provider" value="desk/jot"`, `name="action" value="start"`, `value="opus" required checked`, `value="sonnet" required>`,
		"Start a notes session", `name="back" value="/pages/notes?starting=1"`,
		`<input type="checkbox" name="input" value="+shell"><span>A shell on this machine</span>`, `value="+connectors"><span>connectors</span>`, "for this session only"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Not this one") {
		t.Fatal("another provider's start action is offered")
	}
	form := url.Values{"csrf": {s.csrf}, "scope": {"desk"}, "provider": {"desk/jot"}, "action": {"start"}, "input": {"sonnet", "+shell"}, "back": {"/pages/notes?starting=1"}}
	do(s.Handler(addr), "POST", "/actions", form, s)
	if len(f.invoked) != 1 || f.invoked[0].in != "sonnet +shell" {
		t.Fatalf("invoked %+v", f.invoked)
	}
	// A textarea sends its line breaks as CRLF; the action gets LF, since a
	// panel refuses a carriage return (#261).
	form = url.Values{"csrf": {s.csrf}, "work": {"wrk_1"}, "provider": {"desk/jot"}, "action": {"message"}, "input": {"one\r\ntwo\rthree"}}
	do(s.Handler(addr), "POST", "/actions", form, s)
	if len(f.invoked) != 2 || f.invoked[1].in != "one\ntwo\nthree" {
		t.Fatalf("invoked %+v", f.invoked)
	}
	if body := get(t, s, notesHref+"?starting=1"); !strings.Contains(body, "Starting the session") || strings.Contains(body, `value="start"`) {
		t.Fatalf("a session just started is offered again:\n%s", body)
	}
}

// A start action that takes an opening message leads with its message box;
// the choice, its first preselected, and the grants are folded away, and
// the message goes apart from them.
func TestPageStartsWithTheOpeningMessage(t *testing.T) {
	f, s := pageFake(t)
	f.config.Scopes[0].Routes = []client.ConfigRoute{{Route: client.Route{Name: "notes", Handler: "notes", Binding: "agent"}}}
	f.config.Scopes[0].Bindings = []client.ConfigBinding{{Name: "agent", Executor: "claude-code", Grants: []client.ConfigGrant{{Name: "shell", Label: "A shell on this machine"}}}}
	f.actions["desk"] = []client.Action{{Provider: "desk/jot", ID: "start", Label: "Start a notes session", Prompt: "the model", Choices: []string{"opus", "sonnet"}, Opening: "What should it note?"}}
	body := get(t, s, notesHref)
	box, fold, model, grant := strings.Index(body, `<textarea name="opening" rows="3" maxlength="8192"`), strings.Index(body, `<details class="xpage-options"`), strings.Index(body, `value="opus" required checked`), strings.Index(body, `value="+shell"`)
	if box < 0 || fold < box || model < fold || grant < model || !strings.Contains(body, "What should it note?") || !strings.Contains(body, "opus unless you choose another") {
		t.Fatalf("the message box does not lead (%d %d %d %d):\n%s", box, fold, model, grant, body)
	}
	form := url.Values{"csrf": {s.csrf}, "scope": {"desk"}, "provider": {"desk/jot"}, "action": {"start"}, "opening": {" Note +shell usage\r\nin acme/web "}, "input": {"opus"}, "back": {"/pages/notes?starting=1"}}
	do(s.Handler(addr), "POST", "/actions", form, s)
	if len(f.invoked) != 1 || f.invoked[0].in != "opus" || f.opening != "Note +shell usage\nin acme/web" {
		t.Fatalf("invoked %+v with opening %q", f.invoked, f.opening)
	}
	// An action that takes none has no box.
	f.actions["desk"][0].Opening = ""
	if body := get(t, s, notesHref); strings.Contains(body, `name="opening"`) || strings.Contains(body, "xpage-options") || !strings.Contains(body, `value="opus" required checked`) {
		t.Fatalf("a message box the action does not take:\n%s", body)
	}
}

func TestPageWithoutAScopeSaysWhatItNeeds(t *testing.T) {
	f, s := pageFake(t)
	f.config.Scopes = f.config.Scopes[1:]
	if body := get(t, s, notesHref); !strings.Contains(body, "a scope with a <code>notes</code> entry, and this configuration has none") {
		t.Fatalf("no explanation:\n%s", body)
	}
}

// With no session open, the entry's panels on its scope say what to do
// before one can start (#1084), and another provider's are not the page's.
func TestPageDrawsTheEntrysScopePanelsWhenNoSessionIsOpen(t *testing.T) {
	f, s := pageFake(t)
	f.panels["desk"] = []client.Panel{
		{Provider: "desk/jot", ID: "secrets", Title: "Before a notes session", Sections: []client.PanelSection{{Text: "Store `openrouter` on the Secrets page first."}}},
		{Provider: "desk/other", ID: "foreign", Title: "Someone else's", Sections: []client.PanelSection{{Text: "not on this page"}}},
	}
	body := get(t, s, notesHref)
	for _, want := range []string{"Before a notes session", "Store `openrouter` on the Secrets page first.", "but no new session is offered now"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "not on this page") {
		t.Fatal("another provider's scope panel is drawn")
	}
	f, s = pageFake(t)
	f.panels["desk"] = []client.Panel{{Provider: "desk/jot", ID: "secrets", Title: "Before a notes session"}}
	session(f)
	if body := get(t, s, notesHref); strings.Contains(body, "Before a notes session") {
		t.Fatal("the scope's panels are drawn over an open session")
	}
}

// session is an open session waiting on a question, drawn as the
// extension's conversation panel and one more panel.
func session(f *fake) {
	f.work[sessionID] = client.Work{ID: sessionID, Kind: "notes.session", ScopeID: "desk", State: "waiting", Revision: "3", CreatedAt: at0(0), UpdatedAt: at0(0)}
	f.panels[sessionID] = []client.Panel{
		{Provider: "desk/jot", ID: "session", Title: "Model and access", Sections: []client.PanelSection{{Fields: []client.PanelField{{Name: "Model", Value: "sonnet"}}}}},
		{Provider: "desk/jot", ID: "conversation", Title: "Conversation", Sections: []client.PanelSection{{Text: "It only talks here.", Messages: []client.PanelMessage{
			{From: "agent", Label: "Assistant", Text: "Claude Code is **signed in**."},
			{From: "operator", Text: "<b>hello</b>"},
			{From: "note", Label: "Probe", Text: "The agent ran gh auth status"},
			{From: "agent", Label: "Assistant asks", Text: "Which repository?", Choices: []string{"open-conduit", "dotfiles"}},
		}}}},
		{Provider: "desk/notes", ID: "about", Title: "About notes", Sections: []client.PanelSection{{Text: "Kept for a year."}}},
		{Provider: "desk/other", ID: "foreign", Title: "Someone else's", Sections: []client.PanelSection{{Text: "not on this page"}}},
	}
	f.actions[sessionID] = []client.Action{{Provider: "desk/jot", ID: "message", Label: "Send the agent a message", Prompt: "your message"}, {Provider: "desk/jot", ID: "answer", Label: "Answer the agent's question", Prompt: "a choice", Choices: []string{"open-conduit", "dotfiles"}}}
}

func TestPageDrawsTheSessionFromItsPanels(t *testing.T) {
	f, s := pageFake(t)
	session(f)
	body := get(t, s, notesHref)
	signed, hello, probe, asked := strings.Index(body, "<strong>signed in</strong>"), strings.Index(body, "&lt;b&gt;hello&lt;/b&gt;"), strings.Index(body, "Probe · "), strings.Index(body, "Which repository?")
	if signed < 0 || hello < signed || probe < hello || asked < probe {
		t.Fatalf("conversation out of order or unescaped (%d %d %d %d):\n%s", signed, hello, probe, asked, body)
	}
	for _, want := range []string{"It only talks here.", `name="work" value="notes/desk/abc"`, `name="action" value="answer"`, `<button class="choice" name="input" value="dotfiles">`, "Pick a choice above or write your own", "Desk · started", "End session",
		"Model and access", "<dt>Model</dt><dd>sonnet</dd>", `<textarea name="input" rows="1"`, `data-grow`, `/static/page.js`, `data-live="page-convo"`, `data-live="page-bench"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `value="start"`) || strings.Contains(body, "not on this page") {
		t.Fatalf("start or another provider's panel beside an open session:\n%s", body)
	}
	// Beside the conversation a panel is no card. The page already says whose
	// its own extension's panels are; one from the scope's entry, under
	// another name, still says so itself.
	if strings.Contains(body, `class="xpanel"`) || !strings.Contains(body, "Kept for a year.") {
		t.Fatalf("a panel beside the conversation missing or drawn as a card:\n%s", body)
	}
	if !strings.Contains(body, "From jot") || strings.Contains(body, "From notes") {
		t.Fatalf("want only the other provider's panel to say who it is from:\n%s", body)
	}
	// Nothing would be lost, so End session just ends it.
	if !strings.Contains(body, `action="/pages/end"`) {
		t.Fatalf("no End session:\n%s", body)
	}
	// The first compose action offered wins: one box, and it answers.
	if n := strings.Count(body, "<textarea"); n != 1 || strings.Contains(body, `name="action" value="message"`) || !strings.Contains(body, `data-live="page-send"`) {
		t.Fatalf("want one box that answers, got %d boxes:\n%s", n, body)
	}
	// The message box is outside every live region.
	if strings.Contains(body, `data-live="page"`) {
		t.Fatal("the whole page is one live region beside an open session")
	}

	// Answered, the question shows the choice taken and the box messages.
	msgs := f.panels[sessionID][1].Sections[0].Messages
	msgs[3].Chosen = "dotfiles"
	f.panels[sessionID][1].Sections[0].Messages = append(msgs, client.PanelMessage{From: "operator", Text: "dotfiles"})
	f.actions[sessionID] = f.actions[sessionID][:1]
	w := f.work[sessionID]
	w.State = "running"
	f.work[sessionID] = w
	s.cachedWorld(t.Context(), true)
	body = get(t, s, notesHref)
	if !strings.Contains(body, `class="choice is-on" disabled>dotfiles`) || strings.Contains(body, `value="answer"`) || !strings.Contains(body, `name="action" value="message"`) {
		t.Fatalf("answered question:\n%s", body)
	}
}

// Who wrote a message, and who did what a note says, is named to everyone
// but them.
func TestPageNamesWhoDidIt(t *testing.T) {
	f, s := pageFake(t)
	session(f)
	f.panels[sessionID][1].Sections[0].Messages = []client.PanelMessage{
		{From: "operator", Author: "ada", Text: "hello"},
		{From: "operator", Author: "vic", Own: true, Text: "hi"},
		{From: "note", Label: "Changes", Author: "ada", Text: "Approved c1"},
		{From: "operator", Text: "whose?"},
	}
	body := get(t, s, notesHref)
	for _, want := range []string{`<span class="who">ada · `, `<span class="who">You · `, `<span class="who">Changes · ada · `, `<span class="who">The operator · `} {
		if strings.Count(body, want) != 1 {
			t.Errorf("want %q once:\n%s", want, body)
		}
	}
}

// candidateFake is an open session with four changes: c1 and c3 open, c2
// approved, c4 rejected.
func candidateFake(t *testing.T) (*fake, *Server) {
	t.Helper()
	f, s := pageFake(t)
	f.work[sessionID] = client.Work{ID: sessionID, Kind: "notes.session", ScopeID: "desk", State: "waiting", Revision: "3", CreatedAt: at0(0), UpdatedAt: at0(0)}
	act := func(id, label, prompt string) client.Action {
		return client.Action{Provider: "desk/jot", ID: id, Label: label, Prompt: prompt}
	}
	f.actions[sessionID] = []client.Action{act("message", "Send the agent a message", "your message"), act("approve_all_ab12cd34", "Approve all 2", ""),
		act("approve_c1", "Approve c1", ""), act("reject_c1", "Reject c1", "why (optional)"), act("reject_c2", "Reject c2", "why (optional)"),
		act("approve_c3", "Approve c3", ""), act("reject_c3", "Reject c3", "why (optional)"), act("validate", "Validate the approved changes", "")}
	f.candidate = &client.ConfigCandidate{BaseGeneration: "1", ApproveAll: "approve_all_ab12cd34", Validate: "validate", Changes: []client.CandidateChange{
		{ID: "c1", Op: "replace", Pointer: "/scopes/desk/name", State: "proposed", Why: "a clearer name", Before: json.RawMessage(`"Desk"`), After: json.RawMessage(`"Front desk"`), Approve: "approve_c1", Reject: "reject_c1"},
		{ID: "c2", Op: "add", Pointer: "/settings/reconcile_seconds", State: "approved", Why: "every ten minutes", After: json.RawMessage(`600`), Reject: "reject_c2"},
		{ID: "c3", Op: "add", Pointer: "/scopes/desk/secret_refs/token", State: "proposed", Why: "the token", After: json.RawMessage(`"keyring:github-token"`),
			Problems: []string{"/scopes/desk/secret_refs/token: unused_secret: no entry selects it"}, Approve: "approve_c3", Reject: "reject_c3"},
		{ID: "c4", Op: "remove", Pointer: "/scopes/old", State: "rejected"},
	}}
	return f, s
}

// decideOf is the conversation's changes to decide and apply, and listOf the
// bench's list of every change.
func decideOf(t *testing.T, body string) string {
	t.Helper()
	return between(t, body, `<section class="convo-changes"`, `</section>`)
}
func listOf(t *testing.T, body string) string {
	t.Helper()
	return between(t, body, `<h2 class="section-rule">Changes</h2>`, `</table>`)
}
func between(t *testing.T, body, from, to string) string {
	t.Helper()
	_, rest, ok := strings.Cut(body, from)
	part, _, closed := strings.Cut(rest, to)
	if !ok || !closed {
		t.Fatalf("no %s:\n%s", from, body)
	}
	return part
}

// A request for a secret the Work awaits gets its private control on the
// page even though no panel places it, and the message box never sends it.
func TestPageDrawsAnAwaitedSecretNoPanelPlaces(t *testing.T) {
	f, s := pageFake(t)
	session(f)
	f.actions[sessionID] = []client.Action{
		{Provider: "desk/jot", ID: "message", Label: "Send the agent a message", Prompt: "your message"},
		{Provider: "desk/jot", ID: "secret", Label: "Store the secret", Prompt: "the value", Secret: "github-token", Awaited: true},
		{Provider: "desk/other", ID: "foreign", Label: "Not this page's", Prompt: "x", Secret: "other", Awaited: true},
	}
	body := get(t, s, notesHref)
	for _, want := range []string{`action="/actions/secret"`, `name="action" value="secret"`, `type="password"`, `name="value_file" type="file"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `value="foreign"`) {
		t.Fatalf("another provider's request on this page:\n%s", body)
	}
	if convo, form, foot := strings.Index(body, `data-live="page-convo"`), strings.Index(body, `action="/actions/secret"`), strings.Index(body, `class="convo-foot"`); form < convo || foot < form {
		t.Fatalf("the control is outside the redrawn conversation, so a request arriving live would not appear (%d %d %d)", convo, form, foot)
	}
	// Placed by a panel, it is drawn once.
	f.panels[sessionID][0].Sections[0].Actions = []client.Action{f.actions[sessionID][1]}
	if n := strings.Count(get(t, s, notesHref), `action="/actions/secret"`); n != 1 {
		t.Fatalf("a panel's secret control drawn %d times", n)
	}
}

func TestPageReviewsTheCandidate(t *testing.T) {
	f, s := candidateFake(t)
	whole := get(t, s, notesHref)
	list := listOf(t, whole)
	for _, want := range []string{"Based on generation 1", "<td>c1</td>", `<td>c4</td><td>remove <code>/scopes/old</code></td><td>rejected</td>`} {
		if !strings.Contains(list, want) {
			t.Fatalf("missing %q beside the conversation:\n%s", want, list)
		}
	}
	// Each control is on the page once, in the conversation after what was
	// said and before the message box.
	if strings.Contains(list, "<button") || strings.Count(whole, `value="approve_c1"`) != 1 {
		t.Fatalf("the list decides changes as well:\n%s", whole)
	}
	if convo, approve, foot := strings.Index(whole, `data-live="page-convo"`), strings.Index(whole, `value="approve_c1"`), strings.Index(whole, `class="convo-foot"`); approve < convo || foot < approve {
		t.Fatalf("Approve is outside the conversation (%d %d %d)", convo, approve, foot)
	}
	body := decideOf(t, whole)
	for _, want := range []string{
		`id="change-c1"`, "replace <code>/scopes/desk/name</code>", "a clearer name",
		`<span class="diff-label">Before</span><pre>&#34;Desk&#34;</pre>`, `<span class="diff-label">After</span><pre>&#34;Front desk&#34;</pre>`,
		`id="change-c2"`, `<pre>(nothing)</pre></div>`, `class="change cs-approved"`,
		"unused_secret: no entry selects it", "keyring:github-token",
		`name="action" value="approve_all_ab12cd34"`, ">Approve all 2</button>",
		`name="action" value="validate"`, `name="action" value="approve_c1"`, `name="action" value="reject_c1"`,
		"don't validate, so there is nothing to apply yet",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `value="approve_c2"`) || strings.Contains(body, `id="change-c4"`) || strings.Contains(body, "/pages/apply") {
		t.Fatalf("a decided change is offered for a decision, or apply without a candidate:\n%s", body)
	}
	// A reason for rejecting is optional.
	i := strings.Index(body, `value="reject_c1"`)
	form := body[i : i+strings.Index(body[i:], "</form>")]
	if !strings.Contains(form, `placeholder="Why (optional)"`) || strings.Contains(form, "required") {
		t.Fatalf("reject form: %s", form)
	}
	// With a candidate to apply, Apply is core's button.
	f.candidate.ConfigText, f.candidate.CandidateHash = "{}\n", "abc"
	body = decideOf(t, get(t, s, notesHref))
	for _, want := range []string{`action="/pages/apply"`, "Apply 1 approved change", `name="work" value="notes/desk/abc"`, `name="back" value="/pages/notes?session=notes%2Fdesk%2Fabc"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	// A control the session no longer lists is not drawn.
	f.actions[sessionID] = f.actions[sessionID][:1]
	if body := decideOf(t, get(t, s, notesHref)); strings.Contains(body, `value="approve_c1"`) || strings.Contains(body, `value="validate"`) {
		t.Fatalf("unlisted controls drawn:\n%s", body)
	}
}

// A change of several edits is one card with one decision: its title and
// reason lead, every value it grants shows before the disclosure, and the
// pointers and JSON are inside it.
func TestPageReviewsAChangeOfSeveralEdits(t *testing.T) {
	f, s := candidateFake(t)
	f.candidate.Changes = []client.CandidateChange{{ID: "c1", State: "proposed", Title: "Let the Slack agent hand code work to acme/web", Why: "You asked for it", Approve: "approve_c1", Reject: "reject_c1", Edits: []client.CandidateEdit{
		{Op: "add", Pointer: "/scopes/slack/authorization/operations/-", After: json.RawMessage(`"work.create"`)},
		{Op: "add", Pointer: "/scopes/web/bindings/-", After: json.RawMessage(`{"name":"agent","executor":"claude-code","operations":["github.pr.create"]}`)},
	}}}
	body := decideOf(t, get(t, s, notesHref))
	card := body[strings.Index(body, `id="change-c1"`):]
	shown, edits, ok := strings.Cut(card, `<details class="change-edits"`)
	if !ok {
		t.Fatalf("no disclosure:\n%s", card)
	}
	for _, want := range []string{`<b class="change-title">Let the Slack agent hand code work to acme/web</b>`, "You asked for it", "<dt>scope slack › authorization › operations</dt>", "<code>work.create</code>", "<dt>scope web › binding agent › operations</dt>", "<code>github.pr.create</code>", "<code>claude-code</code>"} {
		if !strings.Contains(shown, want) {
			t.Fatalf("missing %q before the disclosure:\n%s", want, shown)
		}
	}
	if strings.Contains(shown, "/scopes/") || !strings.Contains(edits, "2 exact edits") || !strings.Contains(edits, "/scopes/slack/authorization/operations/-") {
		t.Fatalf("the pointers are not behind the disclosure:\n%s", card)
	}
	if n := strings.Count(body, `value="approve_c1"`); n != 1 {
		t.Fatalf("%d approvals for one change", n)
	}
}

// The page holds no state: two loads of the same session draw the same
// review.
func TestPageReviewSurvivesAReload(t *testing.T) {
	_, s := candidateFake(t)
	first := decideOf(t, get(t, s, notesHref))
	second := decideOf(t, get(t, s, notesHref+"?session="+url.QueryEscape(sessionID)))
	if first != second {
		t.Fatalf("a reload drew a different review:\n%s\n---\n%s", first, second)
	}
}

func TestPageWithoutACandidateHasNoReview(t *testing.T) {
	f, s := candidateFake(t)
	f.candidate = nil
	if body := get(t, s, notesHref); strings.Contains(body, `<h2 class="section-rule">Changes</h2>`) {
		t.Fatalf("a review with nothing proposed:\n%s", body)
	}
}

// Once a change is applied the daemon's checks show beside the review.
func TestPageShowsChecksOnceAChangeIsApplied(t *testing.T) {
	f, s := candidateFake(t)
	f.doctor = &client.Doctor{State: "warn", Checks: []client.Check{{Name: "config", Status: "ok", Detail: "generation 2 is active"}, {Name: "claude_code", Status: "warn", Detail: "not signed in"}}}
	get(t, s, notesHref)
	if f.doctorCalled != 0 {
		t.Fatal("doctor ran for a session with nothing applied")
	}
	f.candidate.Changes[1].State = "applied"
	body := get(t, s, notesHref)
	for _, want := range []string{"Checks on generation", "<b>claude_code</b><span>not signed in</span>", "generation 2 is active"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
}

func TestPageApply(t *testing.T) {
	f, s := candidateFake(t)
	h := s.Handler(addr)
	back := notesHref + "?session=" + url.QueryEscape(sessionID)
	form := url.Values{"csrf": {s.csrf}, "work": {sessionID}, "back": {back}}
	flashOf := func(w *httpResult) string {
		for _, c := range w.cookies {
			if c.Name == flashCookie {
				v, _ := url.QueryUnescape(c.Value)
				return v
			}
		}
		return ""
	}
	post := func() *httpResult {
		w := do(h, "POST", "/pages/apply", form, s)
		return &httpResult{code: w.Code, location: w.Header().Get("Location"), cookies: w.Result().Cookies()}
	}

	if r := post(); r.code != http.StatusSeeOther || !strings.Contains(flashOf(r), "nothing to apply") || len(f.applied) != 0 {
		t.Fatalf("nothing approved: %+v %q", r, flashOf(r))
	}
	f.candidate.ConfigText, f.candidate.CandidateHash = "{\n  \"version\": 1\n}\n", "abc"
	// The page says beforehand how much Work the apply ends, when it ends any.
	if body := get(t, s, notesHref); strings.Contains(body, "Applying ends") {
		t.Fatal("an apply that ends no Work says it does")
	}
	f.candidate.EndsWork = []client.EndedWork{{WorkID: "work/1", ScopeID: "old", Source: "github/w"}, {WorkID: "work/2", ScopeID: "old", Source: "github/w"}}
	if body := get(t, s, notesHref); !strings.Contains(body, "Applying ends 2 unfinished Work") {
		t.Fatalf("the page doesn't say what the apply ends:\n%s", body)
	}
	f.candidate.UnheardWork = []client.UnheardWork{{WorkID: "work/3", ScopeID: "old", Source: "github/w"}}
	if body := get(t, s, notesHref); !strings.Contains(body, "Applying leaves 1 unfinished Work without news it follows") {
		t.Fatalf("the page doesn't say what the apply leaves without news:\n%s", body)
	}
	r := post()
	if r.location != back || !strings.Contains(flashOf(r), "generation 2 is active") {
		t.Fatalf("apply: %+v %q", r, flashOf(r))
	}
	if len(f.applied) != 1 || f.applied[0] != "{\n  \"version\": 1\n}\n|abc|1" {
		t.Fatalf("applied: %q", f.applied)
	}
	f.applyErr = &client.Error{Status: 409, Code: "generation_conflict", Message: "config generation conflict"}
	if r := post(); !strings.Contains(flashOf(r), "configuration changed since these changes were based on it") {
		t.Fatalf("conflict: %q", flashOf(r))
	}
	f.applyErr = &client.Error{Status: 422, Code: "invalid_candidate", Message: "the approved changes don't validate"}
	if r := post(); !strings.Contains(flashOf(r), "Not applied: the approved changes don't validate (invalid_candidate)") {
		t.Fatalf("invalid: %q", flashOf(r))
	}
	problem := client.Detail{Path: "includes/0/path", Code: "include_unreadable", Message: "the folder's file can't be read"}
	f.applyErr = &client.Error{Status: 422, Code: "invalid_config", Message: "invalid", Details: []client.Detail{problem, problem, problem, problem, problem}}
	if r := post(); strings.Count(flashOf(r), "includes/0/path: the folder's file can't be read") != 3 || !strings.Contains(flashOf(r), "and 2 more") {
		t.Fatalf("what the apply found wrong: %q", flashOf(r))
	}
	if w := do(h, "POST", "/pages/apply", url.Values{"work": {sessionID}}, s); w.Code != http.StatusForbidden {
		t.Fatalf("apply without the form token: %d", w.Code)
	}
}

// An operator who isn't an admin gets no config from the daemon, only that
// there is one: the page has every change and its controls, says an admin
// applies them in place of Apply, and never that they don't validate.
func TestPageSaysAnAdminApplies(t *testing.T) {
	f, s := candidateFake(t)
	f.candidate.Ready = true
	body := decideOf(t, get(t, s, notesHref))
	for _, want := range []string{"An admin applies them.", `id="change-c1"`, `id="change-c2"`, `value="approve_c1"`, `value="reject_c2"`, `value="validate"`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "/pages/apply") || strings.Contains(body, "don't validate") {
		t.Errorf("Apply is offered, or the changes are called invalid:\n%s", body)
	}
	// Posted anyway, it is refused for the role and nothing is sent.
	form := url.Values{"csrf": {s.csrf}, "work": {sessionID}, "back": {notesHref}}
	flash := ""
	for _, c := range do(s.Handler(addr), "POST", "/pages/apply", form, s).Result().Cookies() {
		if c.Name == flashCookie {
			flash, _ = url.QueryUnescape(c.Value)
		}
	}
	if !strings.Contains(flash, "needs the admin role") || len(f.applied) != 0 {
		t.Errorf("apply without the role: %q, applied %q", flash, f.applied)
	}
	// Once the session ends, what was approved in it still waits for the
	// admin.
	w := f.work[sessionID]
	w.State = "completed"
	f.work[sessionID] = w
	s.cachedWorld(t.Context(), true)
	ended := notesHref + "?session=" + url.QueryEscape(sessionID)
	if body := decideOf(t, get(t, s, ended)); !strings.Contains(body, "An admin applies them.") {
		t.Errorf("after the session ended:\n%s", body)
	}
	// An admin is offered Apply instead.
	f.candidate.ConfigText, f.candidate.CandidateHash = "{}\n", "abc"
	if body := decideOf(t, get(t, s, ended)); !strings.Contains(body, `action="/pages/apply"`) || strings.Contains(body, "An admin applies them.") {
		t.Errorf("an admin's page:\n%s", body)
	}
}

// A session that ended offers a new one in place of the message box, whose
// form stays, hidden, for the page to hide it when a session ends live.
// Undecided changes are no longer offered; approved ones can be applied.
func TestPageOffersANewSessionOnceOneHasEnded(t *testing.T) {
	f, s := candidateFake(t)
	const hidden, fresh = `class="composer" hidden>`, `<a class="btn btn-primary" href="/pages/notes">Start a new session</a>`
	if body := get(t, s, notesHref); strings.Contains(body, hidden) || strings.Contains(body, fresh) {
		t.Fatalf("an open session has no message box:\n%s", body)
	}
	w := f.work[sessionID]
	w.State = "completed"
	f.work[sessionID] = w
	s.cachedWorld(t.Context(), true)
	ended := notesHref + "?session=" + url.QueryEscape(sessionID)
	body := get(t, s, ended)
	if !strings.Contains(body, hidden) || !strings.Contains(body, fresh) || !strings.Contains(body, `data-live="page-send"></span>`) || strings.Contains(body, `class="convo-changes"`) {
		t.Fatalf("an ended session:\n%s", body)
	}
	f.candidate.ConfigText, f.candidate.CandidateHash = "{}\n", "abc"
	if body := decideOf(t, get(t, s, ended)); !strings.Contains(body, "Apply 1 approved change") {
		t.Fatalf("approved changes can't be applied:\n%s", body)
	}
}

// What was sent to a session and can't wake it is said by the message box,
// with a way out.
func TestPageSaysWhenTheAgentHasNotReadWhatWasSent(t *testing.T) {
	f, s := pageFake(t)
	session(f)
	foot := func(change func(*client.Work)) string {
		w := f.work[sessionID]
		change(&w)
		f.work[sessionID] = w
		s.cachedWorld(t.Context(), true)
		return between(t, get(t, s, notesHref), `data-live="page-foot">`, `</div>`)
	}
	none, one := 0, 1
	if got := foot(func(w *client.Work) { w.Inputs = &none }); got != "" {
		t.Fatalf("nothing unread: %q", got)
	}
	if got := foot(func(w *client.Work) { w.Inputs = &one }); !strings.Contains(got, "hasn't read what was last sent") || !strings.Contains(got, `action="/pages/end"`) {
		t.Fatalf("unread input: %q", got)
	}
	if got := foot(func(w *client.Work) { w.Hold = &client.Hold{Reason: "budget"} }); !strings.Contains(got, "on hold: budget") || !strings.Contains(got, "action=release") {
		t.Fatalf("held: %q", got)
	}
	if got := foot(func(w *client.Work) { w.Hold, w.State = nil, "running" }); got != "" {
		t.Fatalf("a running turn takes its input: %q", got)
	}
}

// End session just ends a session that loses nothing by it, and says in a
// line what one would lose before it does.
func TestPageEndsASession(t *testing.T) {
	f, s := candidateFake(t)
	h := s.Handler(addr)
	back := notesHref + "?session=" + url.QueryEscape(sessionID)
	end := func(confirmed string) string {
		w := do(h, "POST", "/pages/end", url.Values{"csrf": {s.csrf}, "work": {sessionID}, "back": {back}, "confirmed": {confirmed}}, s)
		if w.Code != http.StatusSeeOther {
			t.Fatalf("end: %d %s", w.Code, w.Body)
		}
		return w.Header().Get("Location")
	}
	dialog := func() string {
		return do(h, "GET", "/work/confirm?part=1&action=end-session&back=%2F&id="+url.QueryEscape(sessionID), nil, s).Body.String()
	}
	changes := f.candidate.Changes

	// Undecided and approved changes that make no candidate are all lost.
	if body := get(t, s, notesHref); !strings.Contains(body, "action=end-session") || strings.Contains(body, `action="/pages/end"`) || strings.Contains(body, "cancel-work") {
		t.Fatalf("a session with changes ends unasked:\n%s", body)
	}
	got := dialog()
	if !strings.Contains(got, "End this session?") || !strings.Contains(got, "The 3 changes you haven&#39;t applied will be dropped. The conversation stays here.") || strings.Contains(got, "consequences") || strings.Contains(got, `name="reason"`) {
		t.Fatalf("dialog:\n%s", got)
	}
	// A page drawn before the proposal still asks.
	if to := end(""); !strings.HasPrefix(to, "/work/confirm?action=end-session") || len(f.reasons) != 0 {
		t.Fatalf("ended without asking: %s %q", to, f.reasons)
	}
	f.candidate.Changes = changes[:1]
	if got := dialog(); !strings.Contains(got, "The change you haven&#39;t applied will be dropped.") {
		t.Fatalf("one change:\n%s", got)
	}
	// What was approved and validates can still be applied afterwards.
	f.candidate.Changes, f.candidate.CandidateHash = changes[:2], "abc"
	if got := dialog(); !strings.Contains(got, "The change you haven&#39;t approved will be dropped.") {
		t.Fatalf("one of two is approved:\n%s", got)
	}
	f.candidate.Changes = changes[1:2]
	if body := get(t, s, notesHref); !strings.Contains(body, `action="/pages/end"`) || strings.Contains(body, "action=end-session") {
		t.Fatalf("asks though nothing is lost:\n%s", body)
	}
	// Either way it comes back to the session, not to starting another.
	if body := between(t, get(t, s, notesHref), `action="/pages/end"`, `</form>`); !strings.Contains(body, `name="back" value="`+back+`"`) {
		t.Fatalf("where ending goes:\n%s", body)
	}
	// A running turn is lost too.
	w := f.work[sessionID]
	w.State = "running"
	f.work[sessionID] = w
	if got := dialog(); !strings.Contains(got, "The agent is still working and will be stopped. The conversation stays here.") {
		t.Fatalf("running:\n%s", got)
	}
	if to := end("1"); to != back || len(f.reasons) != 1 {
		t.Fatalf("confirmed: %s %q", to, f.reasons)
	}
	w.State = "waiting"
	f.work[sessionID] = w
	if to := end(""); to != back || len(f.reasons) != 2 {
		t.Fatalf("nothing to lose: %s %q", to, f.reasons)
	}
	// One that ended meanwhile is left alone.
	w.State = "completed"
	f.work[sessionID] = w
	if to := end(""); to != back || len(f.reasons) != 2 {
		t.Fatalf("already ended: %s %q", to, f.reasons)
	}
	if got := dialog(); !strings.Contains(got, "This session has ended") || strings.Contains(got, "/pages/end") {
		t.Fatalf("dialog once ended:\n%s", got)
	}
}

type httpResult struct {
	code     int
	location string
	cookies  []*http.Cookie
}

// TestPageSaysWhyTheSessionsTurnFailed (#1085): when a session's turn
// fails, the page says why in place, with what to do and a way to run it
// again; while the runtime retries on its own, it says so instead.
func TestPageSaysWhyTheSessionsTurnFailed(t *testing.T) {
	failedSession := func(retry client.RetryStatus) string {
		f, s := pageFake(t)
		session(f)
		w := f.work[sessionID]
		w.State = "ready"
		f.work[sessionID] = w
		failed := run("exe_s1", sessionID, "failed", at0(0))
		failed.WorkKind, failed.Attempt, failed.FinishedAt = "notes.session", 1, at0(0)
		failed.Outcome = &client.Outcome{Kind: "failed", Summary: "No API key resolved for the model provider",
			Data: &client.Payload{Schema: "acme.result.v1", Data: []byte(`{"reason":"invalid_config","detail":"api_key_secret did not resolve to a value","remedy":"Set the secret the binding's api_key_secret names, then run the turn again."}`)}}
		failed.Retry = &retry
		f.runs = []client.Run{failed}
		return get(t, s, notesHref)
	}
	body := failedSession(client.RetryStatus{FailureCount: 1, Blocked: true, Exhausted: true})
	for _, want := range []string{"The last turn failed: No API key resolved for the model provider", "api_key_secret did not resolve to a value", "Set the secret the binding&#39;s api_key_secret names", "Run again…", "action=retry"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	if convo, note := strings.Index(body, `data-live="page-convo"`), strings.Index(body, `class="turn-failed"`); note < convo {
		t.Fatal("the failure is outside the conversation's live region")
	}

	// Retrying on its own: the reason, and no button.
	body = failedSession(client.RetryStatus{FailureCount: 1, Blocked: true, EligibleAt: at0(60)})
	if !strings.Contains(body, "The last turn failed: No API key resolved") || !strings.Contains(body, "tried again on its own") || strings.Contains(body, "Run again…") {
		t.Fatalf("retrying session:\n%s", body)
	}
}
