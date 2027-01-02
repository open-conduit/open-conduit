package jira_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/jira"
	"github.com/open-conduit/open-conduit/extensions/jira/jiratest"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/protocol"
)

const entry = `{"namespace":"jira/acme/proj","scope":"proj","projects":["PROJ"],"webhook_secret":"hook","fields":["customfield_10010"],"transitions":{"claimed":"In Progress","review":"In Review"}}`

func newClient(t *testing.T, f *jiratest.Fake, cfg string) (*jira.Client, jira.Settings) {
	t.Helper()
	conn, err := jira.ParseConnection([]byte(`{"base_url":"` + f.Server.URL + `/","email":"me@example.com","agent_account":"acc-robot"}`))
	if err != nil {
		t.Fatal(err)
	}
	s, err := jira.ParseExtension([]byte(cfg), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := jira.NewClient(conn, s, func(context.Context, string) (string, error) { return "tok", nil }, jira.ClientOptions{Now: f.Now})
	if err != nil {
		t.Fatal(err)
	}
	return c, s
}

func TestWikiConversion(t *testing.T) {
	md := "## Done\n\nFixed **the bug** in `main.go`, see [the PR](https://x/pr/1).\n\n- one\n  - nested\n1. first\n\n```go\nfmt.Println(\"**not bold**\")\n```\n![shot](https://img/a.png)"
	wiki := jira.ToWiki(md)
	for _, want := range []string{"h2. Done", "*the bug*", "{{main.go}}", "[the PR|https://x/pr/1]", "* one", "** nested", "# first", "{code:go}", "fmt.Println(\"**not bold**\")", "{code}", "!https://img/a.png!"} {
		if !strings.Contains(wiki, want) {
			t.Errorf("wiki lacks %q:\n%s", want, wiki)
		}
	}
	back := jira.ToMarkdown(wiki)
	for _, want := range []string{"## Done", "**the bug**", "`main.go`", "[the PR](https://x/pr/1)", "- one", "  - nested", "1. first", "```go", "```"} {
		if !strings.Contains(back, want) {
			t.Errorf("markdown lacks %q:\n%s", want, back)
		}
	}
	if got := jira.ToMarkdown("*a* and *b* but not 2*3*4"); got != "**a** and **b** but not 2*3*4" {
		t.Errorf("bold: %q", got)
	}
}

func TestConfigValidation(t *testing.T) {
	for _, bad := range []string{`{}`, `{"base_url":"https://x"}`, `{"base_url":"https://x","auth":"oauth"}`, `{"base_url":"ftp://x","auth":"bearer"}`} {
		if jira.ValidateConnection(json.RawMessage(bad)) == nil {
			t.Errorf("connection %s accepted", bad)
		}
	}
	if jira.ValidateConnection(json.RawMessage(`{"base_url":"https://dc.example","auth":"bearer"}`)) != nil {
		t.Error("bearer needs no email")
	}
	for _, bad := range []string{
		`{"namespace":"jira/x","scope":"proj","projects":["bad key"]}`,
		`{"namespace":"jira/x","scope":"proj","projects":["PROJ"],"labels":{"claimed":"in progress"}}`,
		`{"namespace":"jira/x","scope":"proj","projects":["PROJ"],"fields":["no spaces allowed"]}`,
		`{"namespace":"jira/x","scope":"proj","projects":["PROJ"],"jql":"a\nb"}`,
		`{"namespace":"jira/x","scope":"proj","projects":["PROJ"],"admit":{"authors":["atlassian","guest"]}}`,
		`{"namespace":"jira/x","scope":"proj","projects":["PROJ"],"admit":{"authors":["customer"]}}`,
	} {
		if jira.ValidateExtension(json.RawMessage(bad), nil) == nil {
			t.Errorf("entry %s accepted", bad)
		}
	}
}

// A reporter or a comment's author is outside the team only when Jira says
// they are a customer or an app. agent_account's user never is, and an
// account whose type Jira leaves out, or doesn't know, is the team's own.
func TestAuthorKinds(t *testing.T) {
	f := jiratest.New("me@example.com", "tok")
	defer f.Close()
	c, _ := newClient(t, f, entry)
	ctx := context.Background()
	for n, tc := range []struct{ name, typ, want string }{
		{"Ada", "atlassian", ""}, {"Ada", "", ""}, {"Ada", "unknown", ""}, {"Cus", "customer", "customer"}, {"Hook", "app", "app"}, {"robot", "customer", ""},
	} {
		i := f.AddIssue(fmt.Sprintf("PROJ-%d", n+1), "one", "To Do")
		i.Reporter, i.ReporterType = tc.name, tc.typ
		got, err := c.Issue(ctx, i.Key)
		if err != nil || got.Author != tc.name || got.AuthorKind != tc.want {
			t.Errorf("%s (%q): %+v %v, want kind %q", tc.name, tc.typ, got, err, tc.want)
		}
		said := f.AddComment(i.Key, tc.name, "hello")
		if said.AuthorType = tc.typ; tc.typ == "" {
			said.AuthorType = "-"
		}
		_, heard, err := c.ReadComment(ctx, tracker.CommentRef{Issue: i.Key, ID: said.ID})
		if err != nil || heard.AuthorKind != tc.want || heard.Bot != (tc.typ == "app") {
			t.Errorf("a comment by %s (%q): %+v %v, want kind %q", tc.name, tc.typ, heard, err, tc.want)
		}
	}
}

// LeftOut asks Jira whether the entry's jql selects an issue: on Cloud, one
// its search index hasn't caught up with too, and on Data Center with the
// search it has. An answer that couldn't be had is an error, not a no.
func TestLeftOutAsksJira(t *testing.T) {
	f := jiratest.New("me@example.com", "tok")
	defer f.Close()
	c, _ := newClient(t, f, `{"namespace":"jira/acme/proj","scope":"proj","projects":["PROJ"],"jql":"labels = agent"}`)
	f.AddIssue("PROJ-1", "for an agent", "To Do", "agent").Unindexed = true
	f.AddIssue("PROJ-2", "for a person", "To Do")
	leftOut := func(key string) (string, error) {
		t.Helper()
		i, err := c.Issue(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		return c.LeftOut(context.Background(), i)
	}
	for _, classic := range []bool{false, true} {
		f.NoEnhancedSearch = classic
		f.Issues["PROJ-1"].Unindexed = !classic // Data Center indexes as it writes
		for key, want := range map[string]string{"PROJ-1": "", "PROJ-2": "jql"} {
			if got, err := leftOut(key); err != nil || got != want {
				t.Errorf("classic search %v, %s: left out by %q %v, want %q", classic, key, got, err, want)
			}
		}
	}
	i, err := c.Issue(context.Background(), "PROJ-1")
	if err != nil {
		t.Fatal(err)
	}
	f.TooMany = 1
	if got, err := c.LeftOut(context.Background(), i); err == nil || got != "" {
		t.Errorf("a rate-limited search: %q %v", got, err)
	}
	all, _ := newClient(t, f, entry)
	calls := f.Calls["search/jql"] + f.Calls["search"]
	if got, err := all.LeftOut(context.Background(), i); err != nil || got != "" || f.Calls["search/jql"]+f.Calls["search"] != calls {
		t.Errorf("an entry with no jql: %q %v", got, err)
	}
}

// Account is the signed-in account, asked for once.
func TestAccountIsReadOnce(t *testing.T) {
	f := jiratest.New("me@example.com", "tok")
	defer f.Close()
	c, _ := newClient(t, f, entry)
	f.TooMany = 1
	if id, err := c.Account(context.Background()); err == nil || id != "" {
		t.Fatalf("a rate-limited answer: %q %v", id, err)
	}
	f.Now = func() time.Time { return time.Now().Add(time.Hour) }
	c, _ = newClient(t, f, entry)
	for range 3 {
		if id, err := c.Account(context.Background()); err != nil || id == "" {
			t.Fatalf("%q %v", id, err)
		}
	}
	if n := f.Calls["myself"]; n != 1 {
		t.Fatalf("asked %d times", n)
	}
}

func TestListPaginationFallbackAndRouteAttrs(t *testing.T) {
	f := jiratest.New("me@example.com", "tok")
	defer f.Close()
	for i, s := range []string{"To Do", "In Progress", "Done"} {
		f.AddIssue("PROJ-"+string(rune('1'+i)), "issue", s, "web")
	}
	f.AddIssue("WEB-1", "another project", "To Do")
	f.Issues["PROJ-1"].Custom["customfield_10010"] = map[string]any{"value": "Team Rocket"}
	c, s := newClient(t, f, entry)
	cs := s
	_ = cs
	list := func(c *jira.Client) []tracker.Issue {
		var all []tracker.Issue
		cursor := ""
		for {
			page, err := c.ListIssues(context.Background(), f.Now().Add(-time.Hour), cursor)
			if err != nil {
				t.Fatal(err)
			}
			all = append(all, page.Issues...)
			if page.Next == "" {
				return all
			}
			cursor = page.Next
		}
	}
	got := list(c)
	if len(got) != 3 || got[0].Key != "PROJ-1" || got[2].Open {
		t.Fatalf("enhanced search: %+v", got)
	}
	i := got[0]
	if i.Status != "To Do" || i.Body != "Fix **this**" || i.Attrs["customfield_10010"][0] != "Team Rocket" || i.Attrs["components"][0] != "Web" || i.Attrs["project"][0] != "PROJ" {
		t.Fatalf("attrs: %+v", i)
	}
	f.NoEnhancedSearch = true
	if got := list(c); len(got) != 3 || f.Calls["search"] == 0 {
		t.Fatalf("classic fallback: %+v %v", got, f.Calls)
	}
	several, _ := newClient(t, f, `{"namespace":"jira/acme/x","scope":"proj","projects":["PROJ","WEB"]}`)
	if got := list(several); len(got) != 4 || several.ProjectJQL() != `project in ("PROJ", "WEB")` || !several.Owns("web-1") {
		t.Fatalf("several projects: %d %s", len(got), several.ProjectJQL())
	}
	if refs := c.RefsIn("fixes proj-12 and PROJ-3, not XPROJ-4"); strings.Join(refs, ",") != "PROJ-12,PROJ-3" || c.RefFor("PROJ-2") != "PROJ-2" {
		t.Fatalf("refs %v", refs)
	}
}

func TestCommentsAndMarks(t *testing.T) {
	f := jiratest.New("me@example.com", "tok")
	defer f.Close()
	f.AddIssue("PROJ-1", "x", "To Do")
	f.AddComment("PROJ-1", "Ada", "please *add* tests")
	robot := f.AddComment("PROJ-1", "Robot", "by the agent account")
	_ = robot
	app := f.AddComment("PROJ-1", "CI", "deployed")
	app.App = true
	c, _ := newClient(t, f, entry)
	ctx := context.Background()
	posted, err := c.PostComment(ctx, "PROJ-1", "**Done**", tracker.Mark{Work: "w-1", Intent: "iabc"})
	if err != nil || posted.ID == "" {
		t.Fatal(posted, err)
	}
	comments, err := c.Comments(ctx, "PROJ-1")
	if err != nil || len(comments) != 4 {
		t.Fatal(comments, err)
	}
	if comments[0].Agent != nil || comments[0].Body != "please **add** tests" {
		t.Fatalf("human: %+v", comments[0])
	}
	if comments[1].Agent == nil {
		t.Fatal("the agent account's comment isn't marked")
	}
	if !comments[2].Bot {
		t.Fatal("an app's comment is a bot's")
	}
	a := comments[3].Agent
	if a == nil || a.Work != "w-1" || a.Intent != "iabc" || comments[3].Body != "**Done**" {
		t.Fatalf("marked: %+v %+v", comments[3], a)
	}
	_, _, raw := f.Snapshot("PROJ-1")
	var v map[string]any
	_ = json.Unmarshal(raw[3].Properties[jira.MarkProperty], &v)
	if v["agent"] != true || v["work"] != "w-1" || v["intent"] != "iabc" || len(v) != 3 || raw[3].Body != "*Done*" {
		t.Fatalf("mark property %s: %v %q", jira.MarkProperty, v, raw[3].Body)
	}
	key, one, err := c.ReadComment(ctx, tracker.CommentRef{Issue: "PROJ-1", ID: posted.ID})
	if err != nil || key != "PROJ-1" || one.Agent == nil || one.Agent.Intent != "iabc" {
		t.Fatalf("read back with properties: %v %+v", err, one)
	}
	// A comment Open Conduit posted under the mark's former key is still
	// its own; any other property doesn't mark a comment.
	former := f.AddComment("PROJ-1", "Agent", "earlier note")
	former.Properties = map[string]json.RawMessage{"open-supervisor": json.RawMessage(`{"agent":true,"work":"w-0","intent":"iold"}`)}
	other := f.AddComment("PROJ-1", "Ada", "not marked")
	other.Properties = map[string]json.RawMessage{"something-else": json.RawMessage(`{"agent":true,"work":"w-0"}`)}
	comments, err = c.Comments(ctx, "PROJ-1")
	if err != nil || len(comments) != 6 {
		t.Fatal(comments, err)
	}
	if a := comments[4].Agent; a == nil || a.Work != "w-0" || a.Intent != "iold" {
		t.Fatalf("former-key mark: %+v", comments[4])
	}
	if comments[5].Agent != nil {
		t.Fatalf("an unrelated property marked a comment: %+v", comments[5])
	}
}

func TestLabelsTransitionAndReopens(t *testing.T) {
	f := jiratest.New("me@example.com", "tok")
	defer f.Close()
	now := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return now }
	f.AddIssue("PROJ-1", "x", "To Do", "web", "agent-needs-help")
	c, _ := newClient(t, f, entry)
	ctx := context.Background()
	if err := c.EditLabels(ctx, "PROJ-1", []string{"ready-for-review"}, []string{"agent-needs-help"}); err != nil {
		t.Fatal(err)
	}
	if err := c.EditLabels(ctx, "PROJ-1", []string{"has space"}, nil); !errors.Is(err, jira.ErrLabelSpace) {
		t.Fatalf("space: %v", err)
	}
	var lands []string
	record := func(status string) error { lands = append(lands, status); return nil }
	if err := c.Transition(ctx, "PROJ-1", "in review", record); err != nil {
		t.Fatal(err)
	}
	labels, status, _ := f.Snapshot("PROJ-1")
	if strings.Join(labels, ",") != "ready-for-review,web" || status != "In Review" {
		t.Fatalf("%v %s", labels, status)
	}
	unrecorded := errors.New("not recorded")
	if err := c.Transition(ctx, "PROJ-1", "Done", func(string) error { return unrecorded }); !errors.Is(err, unrecorded) || f.Calls["transition"] != 1 {
		t.Fatalf("a move that couldn't be recorded: %v", err)
	}
	if err := c.Transition(ctx, "PROJ-1", "Move to Done", record); err != nil {
		t.Fatal(err)
	}
	if err := c.Transition(ctx, "PROJ-1", "Nowhere", record); !errors.Is(err, jira.ErrNoTransition) {
		t.Fatalf("no transition: %v", err)
	}
	if !slices.Equal(lands, []string{"In Review", "Done"}) {
		t.Fatalf("recorded %v, want the status each move led to", lands)
	}
	now = now.Add(time.Hour)
	f.Move("PROJ-1", "To Do")
	h, err := c.History(ctx, "PROJ-1")
	if err != nil || len(h.Reopens) != 1 || !h.Reopens[0].At.Equal(now) || h.Reopens[0].Status != "To Do" {
		t.Fatalf("reopens: %+v %v", h, err)
	}
}

// The whole changelog is read, however little of it the issue's own
// expansion holds.
func TestHistoryReadsALongChangelog(t *testing.T) {
	f := jiratest.New("me@example.com", "tok")
	defer f.Close()
	now := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return now }
	f.AddIssue("OLD-9", "x", "Done")
	now = now.Add(time.Hour)
	f.Move("OLD-9", "To Do")
	reopened := now
	f.MoveProject("OLD-9", "PROJ-1")
	for i := range 240 {
		now = now.Add(time.Minute)
		f.Move("PROJ-1", []string{"In Progress", "To Do"}[i%2])
	}
	c, _ := newClient(t, f, entry)
	check := func() {
		t.Helper()
		h, err := c.History(context.Background(), "PROJ-1")
		if err != nil || len(h.Reopens) != 1 || !h.Reopens[0].At.Equal(reopened) || h.Reopens[0].Status != "To Do" || strings.Join(h.PreviousKeys, ",") != "OLD-9" {
			t.Fatalf("history: %+v %v", h, err)
		}
	}
	// Data Center's expansion is whole, and it need not have the paged read.
	check()
	if f.Calls["changelog"] != 0 {
		t.Fatalf("paged a whole changelog: %v", f.Calls)
	}
	f.ChangelogLimit = 100
	check()
	if f.Calls["changelog"] != 3 {
		t.Fatalf("changelog pages: %v", f.Calls)
	}
}

func signed(event, issue, comment string) (http.Header, []byte) {
	p := map[string]any{"webhookEvent": event, "issue": map[string]any{"key": issue}}
	if comment != "" {
		p["comment"] = map[string]any{"id": comment}
	}
	body, _ := json.Marshal(p)
	h := http.Header{}
	h.Set("X-Hub-Signature", "sha256="+tracker.SignHMAC("s3cret", body))
	h.Set("X-Atlassian-Webhook-Identifier", "wh-"+tracker.Digest(string(body))[:8])
	return h, body
}

func TestParseHookAndEnsureWebhook(t *testing.T) {
	f := jiratest.New("me@example.com", "tok")
	defer f.Close()
	c, _ := newClient(t, f, entry)
	h, body := signed("jira:issue_updated", "PROJ-5", "")
	hook, err := c.ParseHook(h, body, "s3cret", time.Now())
	if err != nil || len(hook.Issues) != 1 || hook.Issues[0] != "PROJ-5" || !strings.HasPrefix(hook.ID, "wh-") {
		t.Fatalf("issue: %+v %v", hook, err)
	}
	h, body = signed("comment_created", "PROJ-5", "10001")
	if hook, _ := c.ParseHook(h, body, "s3cret", time.Now()); len(hook.Comments) != 1 || hook.Comments[0].Issue != "PROJ-5" {
		t.Fatalf("comment: %+v", hook)
	}
	h, body = signed("jira:issue_created", "WEB-1", "")
	if hook, _ := c.ParseHook(h, body, "s3cret", time.Now()); len(hook.Issues) != 0 {
		t.Fatalf("another project: %+v", hook)
	}
	h.Del("X-Hub-Signature")
	if _, err := c.ParseHook(h, body, "s3cret", time.Now()); !errors.Is(err, tracker.ErrSignature) {
		t.Fatal("an unsigned delivery was taken")
	}
	id, err := c.EnsureWebhook(context.Background(), "https://example.test/jira", "s3cret", "")
	if err != nil || id == "" || f.Webhooks[id]["url"] != "https://example.test/jira" {
		t.Fatal(id, err)
	}
	if again, err := c.EnsureWebhook(context.Background(), "https://example.test/new", "s3cret", id); err != nil || again != id {
		t.Fatal(again, err)
	}
	// A restart knows no id: the hook already at the URL is adopted, not doubled.
	if restarted, err := c.EnsureWebhook(context.Background(), "https://example.test/new", "s3cret", ""); err != nil || restarted != id || len(f.Webhooks) != 1 {
		t.Fatalf("restart: %s %v %d hooks", restarted, err, len(f.Webhooks))
	}
	if gone, err := c.EnsureWebhook(context.Background(), "https://example.test/new", "s3cret", "999"); err != nil || gone != id || len(f.Webhooks) != 1 {
		t.Fatalf("a gone hook gives way to the one at the URL: %s %v", gone, err)
	}
	if other, err := c.EnsureWebhook(context.Background(), "https://example.test/other", "s3cret", ""); err != nil || other == id || len(f.Webhooks) != 2 {
		t.Fatalf("none at the URL is made: %s %v", other, err)
	}
	f.NotAdmin = true
	if _, err := c.EnsureWebhook(context.Background(), "https://example.test/new", "s3cret", ""); !errors.Is(err, jira.ErrHookPermission) {
		t.Fatalf("needs admin: %v", err)
	}
}

func TestRateLimit(t *testing.T) {
	f := jiratest.New("me@example.com", "tok")
	defer f.Close()
	f.AddIssue("PROJ-1", "x", "To Do")
	c, _ := newClient(t, f, entry)
	f.TooMany = 1
	var limit *tracker.RateLimitError
	if _, err := c.Issue(context.Background(), "PROJ-1"); !errors.As(err, &limit) {
		t.Fatalf("429: %v", err)
	}
	if _, err := c.Issue(context.Background(), "PROJ-1"); !errors.As(err, &limit) {
		t.Fatalf("paused: %v", err)
	}
}

func TestIngressConformance(t *testing.T) {
	conformance.RunIngress(t, func() conformance.IngressFixture {
		f := jiratest.New("me@example.com", "tok")
		t.Cleanup(f.Close)
		fixed := time.Now().UTC()
		f.Now = func() time.Time { return fixed }
		f.AddIssue("PROJ-1", "first", "To Do")
		f.AddIssue("PROJ-2", "second", "To Do")
		f.AddComment("PROJ-2", "Ada", "please")
		c, s := newClient(t, f, entry)
		in := tracker.NewIngress(s.Settings, c, f.Now, tracker.IngressOptions{BatchUnits: 2})
		src := extension.Source{Namespace: "jira/acme/proj", ScopeID: "proj"}
		h, body := signed("jira:issue_updated", "PROJ-1", "")
		d, err := tracker.VerifyDelivery(jira.Type, c, "s3cret", h, body, f.Now())
		if err != nil {
			t.Fatal(err)
		}
		snap, err := in.Reconcile(context.Background(), extension.Scan{Source: src})
		if err != nil || len(snap.Observations) == 0 {
			t.Fatal(snap, err)
		}
		return conformance.IngressFixture{Ingress: in, Source: src, Delivery: d, Canonical: snap.Observations[0], OneShotType: "jira.delivery"}
	})
}

// A failed scan and a failed delivery say what happened, under a code of their
// own, so the host records it: never the credential, nor what the service sent
// beyond its own message.
func TestFailedScanSaysWhy(t *testing.T) {
	const token = "jira-s3cret"
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, strings.ReplaceAll(body, "CREDENTIAL", token+" "+r.Header.Get("Authorization")))
	}))
	defer srv.Close()
	conn, err := jira.ParseConnection([]byte(`{"base_url":"` + srv.URL + `","email":"me@example.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	s, err := jira.ParseExtension([]byte(entry), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := jira.NewClient(conn, s, func(context.Context, string) (string, error) { return token, nil }, jira.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	in := tracker.NewIngress(s.Settings, c, nil, tracker.IngressOptions{})
	src := extension.Source{Namespace: "jira/acme/proj", ScopeID: "proj"}
	delivery := extension.Delivery{ID: "d1", ContentType: tracker.DeliveryContentType("jira"), Body: []byte(`{"id":"d1","event":"updated","issues":["PROJ-1"]}`)}
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		code, message string
	}{
		{"a refused token", 401, `{"errorMessages":["bad token CREDENTIAL"]}`, "credential_rejected", "jira refused the connection's credential; it may be wrong, expired or revoked"},
		{"no permission", 403, `{"errorMessages":["You cannot browse this project."],"trace":"CREDENTIAL"}`, "http_403", "jira answered HTTP 403: You cannot browse this project."},
		{"a proxy's error page", 502, `<html>proxy error CREDENTIAL</html>`, "http_502", "jira answered HTTP 502"},
		{"a page that isn't JSON", 200, `<html>proxy error CREDENTIAL</html>`, "bad_answer", "jira gave an answer that could not be used: it is not the expected JSON"},
		{"unreachable", 0, "", "unreachable", "jira could not be reached"},
	} {
		if status, body = tc.status, tc.body; status == 0 {
			srv.Close()
		}
		_, scan := in.Reconcile(context.Background(), extension.Scan{Source: src})
		_, push := in.Push(context.Background(), src, delivery)
		for call, err := range map[string]error{"scan": scan, "delivery": push} {
			if e := protocol.Encode(err); !e.Own || e.Code != tc.code || e.Message != tc.message {
				t.Errorf("%s: a failed %s crossed as %+v (%v), want %s: %s", tc.name, call, e, err, tc.code, tc.message)
			}
		}
		if tc.code == "credential_rejected" && !errors.Is(scan, tracker.ErrCredential) {
			t.Errorf("%s: the cause is lost: %v", tc.name, scan)
		}
	}
}

// Jira doesn't offer an issue the transition into the status it is in, so where
// one leads is read from the other issues of its workflow.
func TestTransitionByNameToWhereTheIssueIs(t *testing.T) {
	for _, classic := range []bool{false, true} {
		f := jiratest.New("me@example.com", "tok")
		defer f.Close()
		now := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
		f.Now = func() time.Time { return now }
		f.NoEnhancedSearch = classic
		f.AddIssue("PROJ-1", "x", "In Progress")
		c, _ := newClient(t, f, entry)
		move := func(name string) error {
			return c.Transition(context.Background(), "PROJ-1", name, func(string) error {
				t.Fatalf("classic %v: %q is to be made", classic, name)
				return nil
			})
		}
		searches := func() int { return f.Calls["search"] + f.Calls["search/jql"] }

		// No other issue to ask about, which isn't asked again at once.
		if err := move("Move to In Progress"); !errors.Is(err, jira.ErrNoTransition) {
			t.Fatalf("classic %v: nothing to tell by: %v", classic, err)
		}
		f.AddIssue("OTHER-1", "x", "To Do")
		asked := searches()
		if err := move("move to in progress"); !errors.Is(err, jira.ErrNoTransition) || searches() != asked {
			t.Fatalf("classic %v: asked again at once: %v, %d searches after %d", classic, err, searches(), asked)
		}
		now = now.Add(16 * time.Minute)
		if err := move("Move to In Progress"); !errors.Is(err, jira.ErrNoTransition) || searches() == asked {
			t.Fatalf("classic %v: another project's issue: %v", classic, err)
		}

		f.AddIssue("PROJ-2", "x", "To Do")
		now = now.Add(16 * time.Minute)
		if err := move("Move to In Progress"); !errors.Is(err, tracker.ErrThere) {
			t.Fatalf("classic %v: already there: %v", classic, err)
		}
		if err := move("Nowhere"); !errors.Is(err, jira.ErrNoTransition) {
			t.Fatalf("classic %v: no such transition: %v", classic, err)
		}
		if f.Calls["transition"] != 0 {
			t.Fatalf("classic %v: %d moves", classic, f.Calls["transition"])
		}
	}
}
