package linear_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/linear"
	"github.com/open-conduit/open-conduit/extensions/linear/lineartest"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/protocol"
)

const entry = `{"namespace":"linear/eng","scope":"eng","teams":["ENG"],"webhook_secret":"hook","transitions":{"claimed":"In Progress","review":"in review"}}`

func newClient(t *testing.T, f *lineartest.Fake, cfg string, token string) (*linear.Client, linear.Settings) {
	t.Helper()
	conn, err := linear.ParseConnection([]byte(`{"api_url":"` + f.URL() + `","agent_account":"robot@example.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	s, err := linear.ParseExtension([]byte(cfg), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := linear.NewClient(conn, s, func(context.Context, string) (string, error) { return token, nil }, linear.ClientOptions{Now: f.Now})
	if err != nil {
		t.Fatal(err)
	}
	return c, s
}

func TestConfigValidation(t *testing.T) {
	for _, bad := range []string{`{"api_url":"ftp://x"}`, `{"api_url":"https://u:p@x"}`, `{"token":"x"}`} {
		if linear.ValidateConnection(json.RawMessage(bad)) == nil {
			t.Errorf("connection %s accepted", bad)
		}
	}
	for _, bad := range []string{
		`{"namespace":"linear/eng","scope":"eng","teams":["not a key"]}`,
		`{"namespace":"linear/eng","scope":"eng","teams":[]}`,
		`{"namespace":"core.x","scope":"eng","teams":["ENG"]}`,
		`{"namespace":"linear/eng","scope":"eng","teams":["ENG"],"transitions":{"wat":"Done"}}`,
		`{"namespace":"linear/eng","scope":"eng","teams":["ENG"],"webhook_secret":"missing"}`,
		`{"namespace":"linear/eng","scope":"eng","teams":["ENG"],"repo":"x"}`,
		`{"namespace":"linear/eng","scope":"eng","teams":["ENG"],"admit":{"authors":["member","customer"]}}`,
		`{"namespace":"linear/eng","scope":"eng","teams":["ENG"],"admit":{"authors":["guest"]}}`,
	} {
		if linear.ValidateExtension(json.RawMessage(bad), []string{"hook"}) == nil {
			t.Errorf("entry %s accepted", bad)
		}
	}
	s, err := linear.ParseExtension([]byte(`{"namespace":"linear/eng","scope":"eng","teams":["eng"," Ops"],"states":["Backlog","started"]}`), nil)
	if err != nil || strings.Join(s.Teams, ",") != "ENG,OPS" || strings.Join(s.States, ",") != "backlog,started" {
		t.Fatalf("%+v %v", s, err)
	}
}

// An author is outside the team only when Linear says so: a guest, somebody
// with no account, or an application. The workspace's own automation and
// agent_account's user are the team's, and so is one Linear says nothing of.
func TestAuthorKinds(t *testing.T) {
	f := lineartest.New("k", "ENG")
	defer f.Close()
	c, _ := newClient(t, f, entry, "k")
	ctx := context.Background()
	for n, tc := range []struct {
		name, user string
		by         lineartest.Author
		author     string
		want       string
		bot        bool
	}{
		{"a member", "Ada", lineartest.Author{}, "Ada", "", false},
		{"nobody says", "Ada", lineartest.Author{Unsaid: true}, "Ada", "", false},
		{"a guest", "Gus", lineartest.Author{Guest: true}, "Gus", "guest", false},
		{"an external requester", "Ada", lineartest.Author{External: "Eve"}, "Eve", "external", false},
		{"an integration", "Ada", lineartest.Author{Bot: "Sentry"}, "Sentry", "app", true},
		{"an app's own user", "Helper", lineartest.Author{App: true}, "Helper", "app", true},
		{"the workspace's automation", "Ada", lineartest.Author{Bot: "Recurring", BotType: "workflow"}, "Recurring", "", true},
		{"agent_account's user", "robot", lineartest.Author{App: true}, "robot", "", true},
	} {
		i := f.AddIssue("ENG", n+1, "one", "Todo")
		i.Creator, i.By = tc.user, tc.by
		got, err := c.Issue(ctx, i.Identifier)
		if err != nil || got.Author != tc.author || got.AuthorKind != tc.want {
			t.Errorf("%s: %+v %v, want %s of kind %q", tc.name, got, err, tc.author, tc.want)
		}
		said := f.AddComment(i.Identifier, tc.user, "hello")
		said.By = tc.by
		_, heard, err := c.ReadComment(ctx, tracker.CommentRef{Issue: i.Identifier, ID: said.ID})
		if err != nil || heard.Author != tc.author || heard.AuthorKind != tc.want || heard.Bot != tc.bot {
			t.Errorf("a comment by %s: %+v %v, want %s of kind %q", tc.name, heard, err, tc.author, tc.want)
		}
	}
}

func TestListIssuesWaitingAndAttrs(t *testing.T) {
	f := lineartest.New("lin_api_x", "ENG", "OPS")
	defer f.Close()
	f.AddIssue("ENG", 1, "first", "Todo", "web")
	f.AddIssue("ENG", 2, "second", "Backlog")
	f.AddIssue("ENG", 3, "third", "In Progress")
	f.AddIssue("OPS", 1, "other team", "Todo")
	c, _ := newClient(t, f, entry, "lin_api_x")
	var all []tracker.Issue
	cursor := ""
	for {
		page, err := c.ListIssues(context.Background(), f.Now().Add(-time.Hour), cursor)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, page.Issues...)
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	if len(all) != 3 || all[0].Key != "ENG-1" || all[1].Key != "ENG-2" || all[2].Key != "ENG-3" {
		t.Fatalf("listing: %+v", all)
	}
	if all[0].Waiting || !all[1].Waiting || all[2].Waiting {
		t.Fatalf("only the backlog issue waits: %v %v %v", all[0].Waiting, all[1].Waiting, all[2].Waiting)
	}
	i := all[0]
	if !i.Open || i.Status != "Todo" || i.Labels[0] != "web" || strings.Join(i.Attrs["team"], ",") != "ENG,ENG team" || i.Attrs["priority"][0] != "High" || i.Attrs["statetype"][0] != "unstarted" {
		t.Fatalf("issue: %+v", i)
	}
	// Claiming from Backlog too, by state name.
	c2, _ := newClient(t, f, `{"namespace":"linear/eng","scope":"eng","teams":["ENG"],"states":["Backlog","started"]}`, "lin_api_x")
	page, err := c2.ListIssues(context.Background(), f.Now(), "")
	if err != nil || !page.Issues[0].Waiting || page.Issues[1].Waiting || page.Issues[2].Waiting {
		t.Fatalf("by name, ENG-1 (Todo) waits and the backlog doesn't: %+v %v", page, err)
	}
	if !c.Owns("eng-9") || c.Owns("OPS-1") || c.RefFor("ENG-9") != "Closes ENG-9" {
		t.Fatal("ownership or reference")
	}
	if refs := c.RefsIn("Closes eng-12; not XENG-4 or OPS-5. ENG-12"); strings.Join(refs, ",") != "ENG-12" {
		t.Fatalf("refs %v", refs)
	}
}

func TestMarks(t *testing.T) {
	body := linear.WithMark("Done.\n", tracker.Mark{Work: "w-1", Intent: "iabc"})
	a := linear.ParseMark(body)
	if a == nil || a.Work != "w-1" || a.Intent != "iabc" || body != "Done.\n\n*open-conduit work=w-1 intent=iabc*\n" {
		t.Fatalf("mark lost: %q -> %+v", body, a)
	}
	// Linear may rewrite the emphasis.
	if a := linear.ParseMark("ok\n\n_open-conduit work=w-1 intent=iabc_"); a == nil || a.Work != "w-1" || a.Intent != "iabc" {
		t.Fatalf("rewritten mark: %+v", a)
	}
	if linear.ParseMark("I set open-conduit work=w-1 up yesterday") != nil {
		t.Fatal("a mention mid-sentence isn't a mark")
	}
	// A person quoting the agent's comment writes their own.
	quote := "> Done.\n>\n> *open-conduit work=w-1 intent=iabc*"
	for _, body := range []string{quote + "\n\nThis is wrong, please redo it", "Please redo this:\n\n" + quote, "> " + quote,
		"Done.\n\n*open-conduit work=w-1 intent=iabc*\n\nThis is wrong, please redo it"} {
		if a := linear.ParseMark(body); a != nil {
			t.Fatalf("a quoted mark counts: %q -> %+v", body, a)
		}
	}
	if a := linear.ParseMark(linear.WithMark(quote+"\n\nRedone.", tracker.Mark{Work: "w-2"})); a == nil || a.Work != "w-2" {
		t.Fatalf("an agent quoting another keeps its own mark: %+v", a)
	}
	for _, forged := range []string{"> *open-conduit work=w-1 intent=iabc*", body + "\nI disagree.", "> Done.\n>\n> *open-conduit work=w-1*\n"} {
		if a := linear.ParseMark(forged); a != nil {
			t.Fatalf("a repeated mark in %q: %+v", forged, a)
		}
	}
	f := lineartest.New("k", "ENG")
	defer f.Close()
	f.AddIssue("ENG", 1, "x", "Todo")
	f.AddComment("ENG-1", "Robot@example.com", "hi")
	bot := f.AddComment("ENG-1", "GitHub", "deployed")
	bot.Bot = true
	c, _ := newClient(t, f, entry, "k")
	comments, err := c.Comments(context.Background(), "ENG-1")
	if err != nil || len(comments) != 2 {
		t.Fatal(comments, err)
	}
	if comments[0].Agent == nil {
		t.Fatal("the agent account's comment isn't marked")
	}
	if !comments[1].Bot || comments[1].Author != "GitHub" {
		t.Fatalf("bot: %+v", comments[1])
	}
}

func signed(t *testing.T, payload map[string]any) (http.Header, []byte) {
	t.Helper()
	if _, ok := payload["webhookTimestamp"]; !ok {
		payload["webhookTimestamp"] = time.Now().UnixMilli()
	}
	body, _ := json.Marshal(payload)
	h := http.Header{}
	h.Set("Linear-Signature", tracker.SignHMAC("s3cret", body))
	h.Set("Linear-Delivery", "d-"+tracker.Digest(string(body))[:8])
	return h, body
}

func TestParseHook(t *testing.T) {
	f := lineartest.New("k", "ENG")
	defer f.Close()
	c, _ := newClient(t, f, entry, "k")
	body := []byte(`{"type":"Issue"}`)
	h := http.Header{}
	h.Set("Linear-Signature", tracker.SignHMAC("wrong", body))
	if _, err := c.ParseHook(h, body, "s3cret", time.Now()); !errors.Is(err, tracker.ErrSignature) {
		t.Fatal("a bad signature was taken")
	}
	h, body = signed(t, map[string]any{"type": "Issue", "action": "create", "webhookTimestamp": time.Now().Add(-time.Hour).UnixMilli(), "data": map[string]any{"identifier": "ENG-5"}})
	if _, err := c.ParseHook(h, body, "s3cret", time.Now()); err == nil {
		t.Fatal("an hour-old delivery was taken")
	}
	h, body = signed(t, map[string]any{"type": "Issue", "action": "create", "webhookTimestamp": time.Now().Add(time.Hour).UnixMilli(), "data": map[string]any{"identifier": "ENG-5"}})
	if _, err := c.ParseHook(h, body, "s3cret", time.Now()); !errors.Is(err, tracker.ErrSignature) {
		t.Fatal("a delivery from the future was taken")
	}
	body = []byte(`{"type":"Issue","action":"create","data":{"identifier":"ENG-5"}}`)
	h = http.Header{}
	h.Set("Linear-Signature", tracker.SignHMAC("s3cret", body))
	if _, err := c.ParseHook(h, body, "s3cret", time.Now()); !errors.Is(err, tracker.ErrSignature) {
		t.Fatal("a delivery without a timestamp was taken")
	}
	h, body = signed(t, map[string]any{"type": "Issue", "action": "create", "data": map[string]any{"identifier": "eng-5"}})
	hook, err := c.ParseHook(h, body, "s3cret", time.Now())
	if err != nil || len(hook.Issues) != 1 || hook.Issues[0] != "ENG-5" || hook.ID == "" {
		t.Fatalf("issue: %+v %v", hook, err)
	}
	h, body = signed(t, map[string]any{"type": "Issue", "action": "create", "data": map[string]any{"identifier": "OPS-1"}})
	if hook, _ := c.ParseHook(h, body, "s3cret", time.Now()); len(hook.Issues) != 0 {
		t.Fatalf("another team's issue: %+v", hook)
	}
	h, body = signed(t, map[string]any{"type": "Comment", "action": "create", "data": map[string]any{"id": "c9"}})
	if hook, _ := c.ParseHook(h, body, "s3cret", time.Now()); len(hook.Comments) != 1 || hook.Comments[0].ID != "c9" {
		t.Fatalf("comment: %+v", hook)
	}
	// The boundary answers without reading the API.
	if f.Calls["issue"] != 0 || f.Calls["comment"] != 0 {
		t.Fatalf("parse read the API: %v", f.Calls)
	}
}

func TestEditLabelsAndTransition(t *testing.T) {
	f := lineartest.New("k", "ENG")
	defer f.Close()
	f.AddIssue("ENG", 1, "x", "Todo", "web", "agent-needs-help")
	c, _ := newClient(t, f, entry, "k")
	ctx := context.Background()
	if err := c.EditLabels(ctx, "ENG-1", []string{"ready-for-review"}, []string{"agent-needs-help"}); err != nil {
		t.Fatal(err)
	}
	labels, state, _ := f.Snapshot("ENG-1")
	if strings.Join(labels, ",") != "ready-for-review,web" || state != "Todo" {
		t.Fatalf("labels %v state %s", labels, state)
	}
	var lands []string
	record := func(status string) error { lands = append(lands, status); return nil }
	if err := c.Transition(ctx, "ENG-1", "in review", record); err != nil {
		t.Fatal(err)
	}
	updates := f.Calls["issueUpdate"]
	if err := c.Transition(ctx, "ENG-1", "In Review", record); err != nil || f.Calls["issueUpdate"] != updates {
		t.Fatalf("already there is a no-op: %v %d", err, f.Calls["issueUpdate"])
	}
	if _, state, _ = f.Snapshot("ENG-1"); state != "In Review" {
		t.Fatalf("state %s", state)
	}
	if err := c.Transition(ctx, "ENG-1", "Nowhere", record); !errors.Is(err, linear.ErrNoState) {
		t.Fatalf("unknown state: %v", err)
	}
	if !slices.Equal(lands, []string{"In Review"}) {
		t.Fatalf("recorded %v, want only the move that was made", lands)
	}
	unrecorded := errors.New("not recorded")
	if err := c.Transition(ctx, "ENG-1", "Done", func(string) error { return unrecorded }); !errors.Is(err, unrecorded) || f.Calls["issueUpdate"] != updates {
		t.Fatalf("a move that couldn't be recorded: %v", err)
	}
}

func TestRateLimitAndCredential(t *testing.T) {
	f := lineartest.New("lin_oauth_t", "ENG")
	defer f.Close()
	f.AddIssue("ENG", 1, "x", "Todo")
	resolved := 0
	conn, _ := linear.ParseConnection([]byte(`{"api_url":"` + f.URL() + `"}`))
	s, _ := linear.ParseExtension([]byte(entry), []string{"hook"})
	c, _ := linear.NewClient(conn, s, func(context.Context, string) (string, error) { resolved++; return "lin_oauth_t", nil }, linear.ClientOptions{Now: f.Now})
	ctx := context.Background()
	f.RateLimited = 1
	var limit *tracker.RateLimitError
	if _, err := c.Issue(ctx, "ENG-1"); !errors.As(err, &limit) {
		t.Fatalf("rate limit: %v", err)
	}
	if _, err := c.Issue(ctx, "ENG-1"); !errors.As(err, &limit) || f.Calls["issue"] != 0 {
		t.Fatalf("a paused client calls nobody: %v %v", err, f.Calls)
	}
	c2, _ := linear.NewClient(conn, s, func(context.Context, string) (string, error) { resolved++; return "lin_oauth_t", nil }, linear.ClientOptions{Now: f.Now})
	f.Unauthorized = 1
	if _, err := c2.Issue(ctx, "ENG-1"); err != nil || resolved < 3 {
		t.Fatalf("a 401 re-resolves the token and retries once: %v (resolved %d)", err, resolved)
	}
	f.Unauthorized = 2
	if _, err := c2.Issue(ctx, "ENG-1"); !errors.Is(err, tracker.ErrCredential) {
		t.Fatalf("credential: %v", err)
	}
	if _, err := c2.Issue(ctx, "ENG-404"); !errors.Is(err, tracker.ErrNotFound) {
		t.Fatalf("missing issue: %v", err)
	}
}

func TestIngressConformance(t *testing.T) {
	conformance.RunIngress(t, func() conformance.IngressFixture {
		f := lineartest.New("k", "ENG")
		t.Cleanup(f.Close)
		fixed := time.Now().UTC()
		f.Now = func() time.Time { return fixed }
		f.AddIssue("ENG", 1, "first", "Todo", "web")
		f.AddIssue("ENG", 2, "second", "Todo")
		f.AddComment("ENG-2", "Ada", "please")
		c, s := newClient(t, f, entry, "k")
		in := tracker.NewIngress(s.Settings, c, f.Now, tracker.IngressOptions{BatchUnits: 2})
		src := extension.Source{Namespace: "linear/eng", ScopeID: "eng"}
		h, body := signed(t, map[string]any{"type": "Issue", "action": "update", "data": map[string]any{"identifier": "ENG-1"}})
		d, err := tracker.VerifyDelivery(linear.Type, c, "s3cret", h, body, f.Now())
		if err != nil {
			t.Fatal(err)
		}
		snap, err := in.Reconcile(context.Background(), extension.Scan{Source: src})
		if err != nil || len(snap.Observations) == 0 {
			t.Fatal(snap, err)
		}
		return conformance.IngressFixture{Ingress: in, Source: src, Delivery: d, Canonical: snap.Observations[0], OneShotType: "linear.delivery"}
	})
}

func TestReopenGenerations(t *testing.T) {
	f := lineartest.New("k", "ENG")
	defer f.Close()
	now := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return now }
	f.AddIssue("ENG", 1, "x", "Todo")
	f.AddComment("ENG-1", "Ada", "before")
	now = now.Add(time.Hour)
	f.Move("ENG-1", "Done")
	now = now.Add(time.Hour)
	f.Move("ENG-1", "Todo")
	now = now.Add(time.Hour)
	f.AddComment("ENG-1", "Ada", "after")
	c, s := newClient(t, f, entry, "k")
	in := tracker.NewIngress(s.Settings, c, f.Now, tracker.IngressOptions{})
	snap, err := in.Reconcile(context.Background(), extension.Scan{Source: extension.Source{Namespace: "linear/eng", ScopeID: "eng"}})
	if err != nil || !snap.Complete || len(snap.Observations) != 3 {
		t.Fatal(snap, err)
	}
	gen := "issue/ENG-1/generation/reopen-" + jsonInt(now.Add(-time.Hour).Unix())
	if k := snap.Observations[0].Event.CorrelationKey.ExternalID; k != gen {
		t.Fatalf("issue key %s, want %s", k, gen)
	}
	var p tracker.IssuePayload
	_ = json.Unmarshal(snap.Observations[0].Event.Data.Data, &p)
	if p.Predecessor != "issue/ENG-1" || p.Status != "Todo" {
		t.Fatalf("payload %+v", p)
	}
	if k := snap.Observations[1].Event.CorrelationKey.ExternalID; k != "issue/ENG-1" {
		t.Fatalf("an older comment stays with the first generation: %s", k)
	}
	if k := snap.Observations[2].Event.CorrelationKey.ExternalID; k != gen {
		t.Fatalf("a newer comment joins the reopened generation: %s", k)
	}
}

// A reopening is found however much history came after it.
func TestHistoryReadsEveryPage(t *testing.T) {
	f := lineartest.New("k", "ENG", "OPS")
	defer f.Close()
	now := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return now }
	f.AddIssue("OPS", 9, "x", "Done")
	now = now.Add(time.Hour)
	f.Move("OPS-9", "Todo")
	reopened := now
	f.MoveTeam("OPS-9", "ENG", 1)
	for i := range 240 {
		now = now.Add(time.Minute)
		f.Move("ENG-1", []string{"In Progress", "Todo"}[i%2])
	}
	c, _ := newClient(t, f, entry, "k")
	h, err := c.History(context.Background(), "ENG-1")
	if err != nil || len(h.Reopens) != 1 || !h.Reopens[0].At.Equal(reopened) || h.Reopens[0].Status != "Todo" || strings.Join(h.PreviousKeys, ",") != "OPS-9" || f.Calls["history"] != 3 {
		t.Fatalf("history: %+v %v (%d pages)", h, err, f.Calls["history"])
	}
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestWebhookHandlerAndEnsure(t *testing.T) {
	f := lineartest.New("k", "ENG")
	defer f.Close()
	f.AddIssue("ENG", 1, "x", "Todo")
	c, s := newClient(t, f, entry, "k")
	in := tracker.NewIngress(s.Settings, c, f.Now, tracker.IngressOptions{})
	var pushed []extension.PushResult
	handler := tracker.WebhookHandler(linear.Type, c, func(context.Context) (string, error) { return "s3cret", nil }, func(ctx context.Context, d extension.Delivery) error {
		res, err := in.Push(ctx, extension.Source{Namespace: "linear/eng", ScopeID: "eng"}, d)
		pushed = append(pushed, res)
		return err
	}, f.Now)
	h, body := signed(t, map[string]any{"type": "Issue", "action": "update", "data": map[string]any{"identifier": "ENG-1"}})
	req := httptest.NewRequest(http.MethodPost, "/linear/eng/eng", strings.NewReader(string(body)))
	req.Header = h
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted || len(pushed) != 1 || len(pushed[0].Observations) != 1 || len(pushed[0].Events) != 1 {
		t.Fatalf("delivery: %d %+v", w.Code, pushed)
	}
	req = httptest.NewRequest(http.MethodPost, "/linear/eng/eng", strings.NewReader(string(body)))
	req.Header = http.Header{"Linear-Signature": {"00"}}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || len(pushed) != 1 {
		t.Fatalf("forged: %d", w.Code)
	}
	id, err := c.EnsureWebhook(context.Background(), "https://example.test/linear/eng/eng", "s3cret", "")
	if err != nil || id == "" {
		t.Fatal(id, err)
	}
	again, err := c.EnsureWebhook(context.Background(), "https://example.test/new", "s3cret", id)
	if err != nil || again != id || f.Webhooks[id]["url"] != "https://example.test/new" {
		t.Fatalf("re-point: %s %v", again, err)
	}
	// A restart knows no id: the hook already at the URL is adopted, not doubled.
	restarted, err := c.EnsureWebhook(context.Background(), "https://example.test/new", "s3cret", "")
	if err != nil || restarted != id || len(f.Webhooks) != 1 || f.Calls["webhookCreate"] != 1 {
		t.Fatalf("restart: %s %v %d hooks", restarted, err, len(f.Webhooks))
	}
	gone, err := c.EnsureWebhook(context.Background(), "https://example.test/new", "s3cret", "hook-missing")
	if err != nil || gone != id || len(f.Webhooks) != 1 {
		t.Fatalf("a gone hook gives way to the one at the URL: %s %v", gone, err)
	}
	other, err := c.EnsureWebhook(context.Background(), "https://example.test/other", "s3cret", "hook-missing")
	if err != nil || other == id || other == "hook-missing" || len(f.Webhooks) != 2 {
		t.Fatalf("a gone hook with none at the URL is made again: %s %v", other, err)
	}
}

// Linear cannot change a hook's teams, so a hook at the URL scoped to other
// teams is replaced, never adopted.
func TestEnsureWebhookReplacesAHookScopedToOtherTeams(t *testing.T) {
	f := lineartest.New("k", "ENG", "OPS")
	defer f.Close()
	url := "https://example.test/linear/eng/eng"
	f.Webhooks["by-hand"] = map[string]any{"url": url, "teamId": f.TeamID("OPS")}
	f.Webhooks["elsewhere"] = map[string]any{"url": "https://other.example/x", "teamId": f.TeamID("OPS")}
	c, _ := newClient(t, f, entry, "k")
	id, err := c.EnsureWebhook(context.Background(), url, "s3cret", "")
	if err != nil || id == "by-hand" || f.Webhooks[id]["teamId"] != f.TeamID("ENG") || f.Webhooks["by-hand"] != nil || f.Webhooks["elsewhere"] == nil {
		t.Fatalf("another team's hook at the URL: %s %v %v", id, err, f.Webhooks)
	}
	// The entry grows to two teams: its one-team hook gives way to an all-public-teams one.
	both, _ := newClient(t, f, strings.Replace(entry, `["ENG"]`, `["ENG","OPS"]`, 1), "k")
	again, err := both.EnsureWebhook(context.Background(), url, "s3cret", "")
	if err != nil || again == id || f.Webhooks[again]["allPublicTeams"] != true || f.Webhooks[id] != nil || len(f.Webhooks) != 2 {
		t.Fatalf("teams changed: %s %v %v", again, err, f.Webhooks)
	}
	if same, err := both.EnsureWebhook(context.Background(), url, "s3cret", ""); err != nil || same != again || len(f.Webhooks) != 2 {
		t.Fatalf("restart: %s %v", same, err)
	}
}

// Linear takes a team's UUID, never its key, for a new webhook or issue.
func TestTeamsAreGivenByTheirUUID(t *testing.T) {
	f := lineartest.New("k", "OPS", "ENG")
	defer f.Close()
	c, _ := newClient(t, f, entry, "k")
	ctx, url := context.Background(), "https://example.test/linear/eng/eng"
	id, err := c.EnsureWebhook(ctx, url, "s3cret", "")
	if err != nil || f.TeamID("ENG") == "" || f.Webhooks[id]["teamId"] != f.TeamID("ENG") {
		t.Fatalf("webhook: %q %v %v", id, err, f.Webhooks)
	}
	// After a restart the hook is known by its team, so it is kept.
	restarted, _ := newClient(t, f, entry, "k")
	if same, err := restarted.EnsureWebhook(ctx, url, "s3cret", ""); err != nil || same != id || len(f.Webhooks) != 1 || f.Calls["webhookCreate"] != 1 {
		t.Fatalf("restart: %q %v %v", same, err, f.Webhooks)
	}
	if i, err := c.CreateIssue(ctx, tracker.NewIssue{Title: "x"}); err != nil || !strings.HasPrefix(i.Key, "ENG-") {
		t.Fatalf("issue: %+v %v", i, err)
	}

	// A team the connection can't see gets neither.
	none := lineartest.New("k", "OPS")
	defer none.Close()
	c, _ = newClient(t, none, entry, "k")
	if _, err := c.EnsureWebhook(ctx, url, "s3cret", ""); !errors.Is(err, tracker.ErrNotFound) || len(none.Webhooks) != 0 {
		t.Fatalf("webhook for an unknown team: %v %v", err, none.Webhooks)
	}
	if _, err := c.CreateIssue(ctx, tracker.NewIssue{Title: "x"}); !tracker.Refused(err) || tracker.Unsent(err) || len(none.Issues) != 0 {
		t.Fatalf("issue in an unknown team: %v", err)
	}
}

// A failed scan and a failed delivery say what happened, under a code of their
// own, so the host records it: never the credential, nor what the service sent
// beyond its own message.
func TestFailedScanSaysWhy(t *testing.T) {
	const token = "lin_api_s3cret"
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, strings.ReplaceAll(body, "CREDENTIAL", token+" "+r.Header.Get("Authorization")))
	}))
	defer srv.Close()
	conn, err := linear.ParseConnection([]byte(`{"api_url":"` + srv.URL + `/graphql"}`))
	if err != nil {
		t.Fatal(err)
	}
	s, err := linear.ParseExtension([]byte(entry), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := linear.NewClient(conn, s, func(context.Context, string) (string, error) { return token, nil }, linear.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	in := tracker.NewIngress(s.Settings, c, nil, tracker.IngressOptions{})
	src := extension.Source{Namespace: "linear/eng", ScopeID: "eng"}
	delivery := extension.Delivery{ID: "d1", ContentType: tracker.DeliveryContentType("linear"), Body: []byte(`{"id":"d1","event":"updated","issues":["ENG-1"]}`)}
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		code, message string
	}{
		{"a refused key", 401, `{"errors":[{"message":"bad key CREDENTIAL"}]}`, "credential_rejected", "linear refused the connection's credential; it may be wrong, expired or revoked"},
		{"a refused key, as a GraphQL error", 400, `{"errors":[{"message":"bad key CREDENTIAL","extensions":{"code":"AUTHENTICATION_ERROR"}}]}`, "credential_rejected", "linear refused the connection's credential; it may be wrong, expired or revoked"},
		{"no permission", 403, `{"errors":[{"message":"x","extensions":{"type":"forbidden","userPresentableMessage":"You need access to this team."}}]}`, "refused", "linear refused the request: You need access to this team."},
		{"a proxy's error page", 502, `<html>proxy error CREDENTIAL</html>`, "http_502", "linear answered HTTP 502"},
		{"its own failure", 500, `{"errors":[{"message":"internal CREDENTIAL"}]}`, "http_500", "linear answered HTTP 500"},
		{"its own failure, on a 200", 200, `{"errors":[{"message":"internal CREDENTIAL"}]}`, "bad_answer", "linear gave an answer that could not be used: it reports errors of its own"},
		{"a page that isn't JSON", 200, `<html>proxy error CREDENTIAL</html>`, "bad_answer", "linear gave an answer that could not be used: it is not the expected JSON"},
		{"unreachable", 0, "", "unreachable", "linear could not be reached"},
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
