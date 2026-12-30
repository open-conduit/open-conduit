package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// flowEnv is two projects, app and site, each with a repository whose issues
// have an agent and whose pull requests have a reviewer, and the management API
// over them.
type flowEnv struct {
	*toolsEnv
	site    *githubtest.Server
	server  *management.Server
	control *runtime.Control
	owner   string
	reviews int
}

const flowSiteNS = "github/github.com/octo/site"

func newFlowEnv(t *testing.T) *flowEnv {
	t.Helper()
	fake, site := githubtest.New(ghRepo, "tok"), githubtest.New("octo/site", "tok")
	t.Cleanup(fake.Close)
	t.Cleanup(site.Close)
	ext := strings.TrimSuffix(ghExtensionConfig(), "}") + `,"track_pull_requests":true}`
	siteExt := `{"namespace":"` + flowSiteNS + `","scope":"site","repo":"octo/site","track_pull_requests":true}`
	e := &flowEnv{site: site, toolsEnv: &toolsEnv{ghEnv: &ghEnv{t: t, fake: fake, clock: &ghClock{t: fake.Now()}, path: filepath.Join(t.TempDir(), "conduit.db"), extConfig: ext}, tokens: map[domain.ID]string{}, aliasOK: true, fileOK: true}}
	e.open()
	agent := domain.Capabilities{Toolbelt: extension.ToolbeltCLI}
	e.read(func(tx storage.Tx) error {
		for id, config := range map[domain.ID]string{ghScope: ext, "site": siteExt} {
			meta, _ := json.Marshal(map[string]any{"enabled": true, "extensions": []map[string]any{{"name": "code", "type": "github", "connection": "github", "config": json.RawMessage(config), "secret_names": []string{"hook"}}}})
			name := map[domain.ID]string{ghScope: "app", "site": "site"}[id]
			if err := tx.PutScope(domain.Scope{ID: id, Name: name,
				Bindings: []domain.Binding{{Name: "agent", Executor: "fixture", Requires: agent}, {Name: "reviewer", Executor: "fixture", Requires: agent}},
				Routes: []domain.Route{{Name: "issues", Handler: "github", Binding: "agent", ActivePolicy: "queue"},
					{Name: "pulls", Handler: "github", Binding: "reviewer", ActivePolicy: "queue", Config: domain.Payload{Data: json.RawMessage(`{"claim":"pull_requests"}`)}}},
				Config: domain.Payload{Schema: "core.config.scope.v1", Data: meta}}, 0); err != nil {
				return err
			}
		}
		return nil
	})
	e.register()
	conn, _ := gh.ParseConnection([]byte(`{"api_url":"` + site.URL + `"}`))
	c, _ := gh.NewClient(conn, func(context.Context, string) (string, error) { return "tok", nil }, gh.ClientOptions{Now: e.clock.Now})
	s, err := gh.ParseExtension([]byte(siteExt), nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := gh.NewProjector(gh.ProjectorOptions{Store: e.store, Client: c, Settings: s, Now: e.clock.Now, Scope: "site", Opened: gh.Opener{Declare: hostOpened(e.clock.Now), Entries: e.entries}})
	if err != nil {
		t.Fatal(err)
	}
	e.extra, e.others = []gh.Source{{Settings: s, Client: c, Projector: p}}, []gh.Settings{s}
	if err := e.ingress.Register(context.Background(), "github/site", extension.Source{Namespace: s.Namespace, ScopeID: "site"}, gh.NewIngress(s, c, e.clock.Now, gh.IngressOptions{}), 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	e.compose()
	// So that the numbers are those the picture has.
	for range 9 {
		fake.OpenIssue("Another day", "", ghAlice, "backlog")
	}
	for range 19 {
		site.OpenIssue("Another day", "", ghAlice, "backlog")
	}
	e.serve()
	return e
}

func (e *flowEnv) serve() {
	t := e.t
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.SaveAtomic(path, []byte(`{"version": 1, "settings": {}, "connections": [], "scopes": []}`)); err != nil {
		t.Fatal(err)
	}
	// Its own store: the test's scopes aren't from a config document.
	other := newManagementHarness(t)
	var err error
	if e.control, err = runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{}); err != nil {
		t.Fatal(err)
	}
	if e.server, err = management.NewServer(management.Options{Store: e.store, Now: e.clock.Now, Control: e.control, Toolbelt: e.belt, Config: other.configs, Version: "test", InstanceID: "instance-1",
		Describers: func() map[string]extension.EventDescriber {
			return map[string]extension.EventDescriber{"github": e}
		}}); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(t.TempDir(), "operator.token")
	if err := management.BootstrapOperator(context.Background(), e.store, e.clock.Now, token); err != nil {
		t.Fatal(err)
	}
	f, err := client.ReadTokenFile(token)
	if err != nil {
		t.Fatal(err)
	}
	e.owner = f.Token
}

// DescribeEvents says what the Events are, as the GitHub extension does.
func (e *flowEnv) DescribeEvents(ctx context.Context, w domain.Work, events []domain.Event) (map[domain.ID]extension.EventDescription, error) {
	out := map[domain.ID]extension.EventDescription{}
	for _, ev := range events {
		p := e.projector
		if ev.Source == flowSiteNS {
			p = e.extra[0].Projector
		}
		if d, ok := gh.DescribeEvent(w, ev, func(a *gh.Agent, id int64) domain.ID { by, _ := p.PostedBy(ctx, a, id); return by }); ok {
			out[ev.ID] = d
		}
	}
	return out, nil
}

// after lets time pass everywhere, and then hears what happened.
func (e *flowEnv) after(d time.Duration) {
	e.t.Helper()
	e.clock.Add(d)
	e.fake.Advance(d)
	e.site.Advance(d)
	e.hear()
}

func (e *flowEnv) hear() {
	e.t.Helper()
	for i := 0; ; i++ {
		res, err := e.ingress.Reconcile(context.Background(), "github/site")
		if err != nil || i > 50 {
			e.t.Fatalf("site: %v", err)
		}
		if res.Complete {
			break
		}
	}
	e.sync()
}

// at is the Work on a key of either project.
func (e *flowEnv) at(ns, external string) domain.Work {
	e.t.Helper()
	var w domain.Work
	e.read(func(tx storage.Tx) error {
		var err error
		if w, err = tx.WorkByCorrelation(domain.CorrelationKey{Source: ns, ExternalID: external}); err != nil {
			e.t.Fatalf("no Work on %s %s: %v", ns, external, err)
		}
		return nil
	})
	return w
}

func (e *flowEnv) ends(a runtime.Attempt, kind domain.OutcomeKind, status string) {
	e.t.Helper()
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: kind, Data: statusData(status)}})
}

// reviewed has a pull request's reviewer read, approve and wait, and then merges
// it and has everyone it concerns finish.
func (e *flowEnv) reviewed(on *githubtest.Server, ns string, pr int, part func(string)) {
	e.t.Helper()
	w := e.at(ns, gh.PullRequestKey(pr))
	a := e.start(w.ID)
	e.after(4 * time.Minute)
	part("PR #" + itoa(pr) + " is reviewed")
	e.reviews++
	// GitHub lets no account approve its own pull request, so the reviewer's
	// binding has another.
	on.AddReview(pr, githubtest.User{Login: "reviewer[bot]", Type: "Bot"}, "APPROVED", "Reads well.")
	e.must(a, gh.OpWait, "merge-"+itoa(e.reviews), map[string]any{"reason": "Approved; waiting for the merge."})
	e.ends(a, domain.OutcomeHandoff, "done")
	e.after(time.Minute)
	on.MergePull(pr)
	e.after(time.Minute)
	a = e.start(w.ID)
	e.ends(a, domain.OutcomeCompleted, "finished")
}

func (e *flowEnv) opensPR(a runtime.Attempt, title string) int {
	e.t.Helper()
	return int(e.must(a, gh.OpPRCreate, title, map[string]any{"title": title, "body": "Done."})["number"].(float64))
}

// usageReports runs the flow of the picture in issue #2018: app #10 opens PR #12
// and issue #11 for a person, carries on when that is closed with site #20, which
// opens PR #21, and carries on when that is closed with PR #13. parts are called
// as it goes, with where it has got to.
func (e *flowEnv) usageReports(part func(string)) {
	t := e.t
	t.Helper()
	n, _ := e.claim("Add usage reports", "Finance wants them monthly.", "bug")
	app := e.at(ghNS, gh.IssueKey(n, ""))
	a := e.start(app.ID)
	e.after(6 * time.Minute)
	wording := int(e.must(a, gh.OpIssueCreate, "wording", map[string]any{"title": "Approve the wording", "body": "Finance signs this off.", "backlog": true})["number"].(float64))
	e.after(time.Minute)
	build := e.opensPR(a, "Build it, switched off")
	if n != 10 || wording != 11 || build != 12 {
		t.Fatalf("numbers: #%d #%d #%d", n, wording, build)
	}
	e.must(a, gh.OpWait, "wording-wait", map[string]any{"conditions": []string{"issue:11:closed"}, "reason": "Finance has to approve the wording."})
	e.ends(a, domain.OutcomeHandoff, "review")
	e.after(2 * time.Minute)
	e.reviewed(e.fake, ghNS, build, part)
	// Its own PR merging wakes #10, which goes back to waiting: no new stage.
	a = e.start(app.ID)
	e.must(a, gh.OpWait, "wording-wait-2", map[string]any{"conditions": []string{"issue:11:closed"}, "reason": "Finance has to approve the wording."})
	e.ends(a, domain.OutcomeHandoff, "review")
	part("the wording waits for a person")

	e.after(3 * time.Hour)
	e.fake.CloseIssue(wording, "completed")
	e.after(time.Minute)
	e.fake.AddComment(n, ghAlice, "Approved, with one change: call it a usage summary.")
	e.after(time.Minute)
	a = e.start(app.ID)
	e.after(2 * time.Minute)
	site := int(e.must(a, gh.OpIssueCreate, "site", map[string]any{"project": "site", "title": "Publish the wording", "body": "For the help pages."})["number"].(float64))
	e.must(a, gh.OpWait, "site-wait", map[string]any{"conditions": []string{"issue:site/" + itoa(site) + ":closed"}, "reason": "The help pages come first."})
	e.ends(a, domain.OutcomeHandoff, "review")
	e.after(time.Minute)

	siteWork := e.at(flowSiteNS, gh.IssueKey(site, ""))
	a = e.start(siteWork.ID)
	e.after(5 * time.Minute)
	words := e.opensPR(a, "The new wording")
	if site != 20 || words != 21 {
		t.Fatalf("site numbers: #%d #%d", site, words)
	}
	e.ends(a, domain.OutcomeHandoff, "building")
	e.after(time.Minute)
	e.reviewed(e.site, flowSiteNS, words, part)
	e.site.CloseIssue(site, "completed")
	e.after(time.Minute)
	e.ends(e.start(siteWork.ID), domain.OutcomeCompleted, "finished")

	a = e.start(app.ID)
	e.after(3 * time.Minute)
	on := e.opensPR(a, "Switch it on")
	e.ends(a, domain.OutcomeHandoff, "building")
	e.after(time.Minute)
	e.reviewed(e.fake, ghNS, on, part)
	e.fake.CloseIssue(n, "completed")
	e.after(time.Minute)
	e.ends(e.start(app.ID), domain.OutcomeCompleted, "finished")
	e.after(time.Minute)
	part("it is over")
}

// flow reads the flow of a Work as token's holder.
func (e *flowEnv) flow(token string, work domain.ID) client.WorkFlow {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/work/"+url.PathEscape(string(work))+"/flow", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	e.server.ServeHTTP(w, req)
	var out struct{ Data client.WorkFlow }
	if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 || err != nil {
		e.t.Fatalf("flow of %s: %d %s", work, w.Code, w.Body)
	}
	return out.Data
}

// flowText is a flow a line for each box and link, by what the boxes say.
func flowText(f client.WorkFlow) string {
	name := map[string]string{}
	var b strings.Builder
	for _, x := range f.Boxes {
		n := strings.TrimSpace(x.ScopeName + " " + x.Ref)
		switch {
		case x.Hidden:
			n = "hidden"
		case x.Erased:
			n = "erased"
		}
		if x.Stage > 1 {
			n += " again"
			for _, y := range name {
				if y == n {
					n += " and again"
				}
			}
		}
		name[x.ID] = n
		line := n + ": " + strings.Join(slices.DeleteFunc([]string{x.Title, x.State, x.Detail, strings.Join(x.Words, ", ")}, func(s string) bool { return s == "" }), "; ")
		if x.AskedBy != "" {
			line += "; asked for by " + x.AskedBy
		}
		if x.ForPerson {
			line += "; for a person"
		}
		for i, r := range x.After {
			line += map[bool]string{true: "; after ", false: " and "}[i == 0] + r.Text
		}
		b.WriteString(line + "\n")
	}
	for _, l := range f.Links {
		line := name[l.From] + " -> " + name[l.To] + " " + l.Kind
		if l.For != "" {
			line += " (" + l.For + ")"
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// reader is the token of an operator who may read only the scopes named.
func (e *flowEnv) reader(scopes ...string) string {
	e.t.Helper()
	var grants []map[string]string
	for _, s := range scopes {
		grants = append(grants, map[string]string{"scope": s, "role": "view"})
	}
	body, _ := json.Marshal(map[string]any{"name": "reads-" + strings.Join(scopes, "-"), "grants": grants})
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/operators", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+e.owner)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.server.ServeHTTP(w, req)
	var out struct{ Data client.IssuedOperator }
	if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code/100 != 2 || err != nil || out.Data.Token == "" {
		e.t.Fatalf("operator: %d %s", w.Code, w.Body)
	}
	return out.Data.Token
}

// usageFlow is the flow of the picture in issue #2018, over.
const usageFlow = `app #10: Add usage reports; finished; asked for by alice
app #11: Approve the wording; finished; closed; for a person
app PR #12: Build it, switched off; finished; approved, merged
app #10 again: Add usage reports; finished; after #11 was closed and alice commented on the issue
site #20: Publish the wording; finished; closed
site PR #21: The new wording; finished; approved, merged
app #10 again and again: Add usage reports; finished; after site #20 was closed
app PR #13: Switch it on; finished; approved, merged
app #10 -> app #11 opened
app #10 -> app PR #12 opened
app #11 -> app #10 again woke (#11 to close)
app #10 again -> site #20 opened
site #20 -> site PR #21 opened
site PR #21 -> app #10 again and again woke (#20 in site to close)
app #10 again and again -> app PR #13 opened
`

// unmarked is a flow without the mark of the Work it was asked for from.
func unmarked(f client.WorkFlow) client.WorkFlow {
	f.WorkID, f.Boxes = "", slices.Clone(f.Boxes)
	for i := range f.Boxes {
		f.Boxes[i].Here = false
	}
	return f
}

// here are the boxes marked as the Work the flow was asked for from.
func here(f client.WorkFlow) (out []string) {
	for _, b := range f.Boxes {
		if b.Here {
			out = append(out, b.Ref)
		}
	}
	return out
}

func wantFlow(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n%s\nwant:\n%s", what, got, want)
	}
}

// The flow of issue #2018, from the Events, waits and operations of the Work in
// it, as it goes and once it is over: the same from every Work, with no loop,
// and with nothing of a scope the reader may not read or of erased Work.
func TestWorkFlowAcrossTwoProjects(t *testing.T) {
	e := newFlowEnv(t)
	at := map[string]string{}
	e.usageReports(func(part string) {
		at[part] = flowText(e.flow(e.owner, e.at(ghNS, gh.IssueKey(10, "")).ID))
	})
	wantFlow(t, "while a person has the wording to approve", at["the wording waits for a person"], `app #10: Add usage reports; finished; asked for by alice
app #11: Approve the wording; needs_person; for a person
app PR #12: Build it, switched off; finished; approved, merged
app #10 again: Add usage reports; waiting; #11 to close
app #10 -> app #11 opened
app #10 -> app PR #12 opened
app #11 -> app #10 again woke (#11 to close)
`)
	wantFlow(t, "while PR #21 is reviewed", at["PR #21 is reviewed"], `app #10: Add usage reports; finished; asked for by alice
app #11: Approve the wording; finished; closed; for a person
app PR #12: Build it, switched off; finished; approved, merged
app #10 again: Add usage reports; finished; after #11 was closed and alice commented on the issue
site #20: Publish the wording; open
app #10 again and again: Add usage reports; waiting; #20 in site to close
site PR #21: The new wording; running
app #10 -> app #11 opened
app #10 -> app PR #12 opened
app #11 -> app #10 again woke (#11 to close)
app #10 again -> site #20 opened
site #20 -> app #10 again and again woke (#20 in site to close)
site #20 -> site PR #21 opened
`)
	wantFlow(t, "once it is over", at["it is over"], usageFlow)

	app, site, review := e.at(ghNS, gh.IssueKey(10, "")).ID, e.at(flowSiteNS, gh.IssueKey(20, "")).ID, e.at(flowSiteNS, gh.PullRequestKey(21)).ID
	whole := e.flow(e.owner, app)
	for _, c := range []struct {
		from domain.ID
		here string
	}{{app, "#10 #10 #10"}, {site, "#20"}, {review, "PR #21"}} {
		f := e.flow(e.owner, c.from)
		if got := strings.Join(here(f), " "); got != c.here {
			t.Errorf("from %s, %q is marked", c.here, got)
		}
		if a, b := mustJSON(unmarked(f)), mustJSON(unmarked(whole)); string(a) != string(b) {
			t.Errorf("from %s:\n%s\nfrom #10:\n%s", c.here, a, b)
		}
	}
	// It has an order that every link follows, so there is no loop.
	place := map[string]int{}
	for i, b := range whole.Boxes {
		place[b.ID] = i
	}
	for _, l := range whole.Links {
		if place[l.From] >= place[l.To] {
			t.Errorf("a link goes back: %+v", l)
		}
	}

	// Someone who may read only the app sees that something is there.
	f := e.flow(e.reader(ghScope), app)
	hidden := 0
	for _, b := range f.Boxes {
		if b.Hidden {
			hidden++
			b.ID, b.Stage, b.State, b.Hidden = "", 0, "", false
			if string(mustJSON(b)) != string(mustJSON(client.FlowBox{})) {
				t.Errorf("a box of the site says %s", mustJSON(b))
			}
		}
	}
	if hidden != 2 || len(f.Boxes) != len(whole.Boxes) {
		t.Errorf("%d of %d boxes are hidden:\n%s", hidden, len(f.Boxes), flowText(f))
	}
	for _, word := range []string{"site", "Publish", "new wording", "#20", "#21"} {
		if strings.Contains(string(mustJSON(f)), word) {
			t.Errorf("a reader of the app is told %q:\n%s", word, mustJSON(f))
		}
	}
	// And from the other side.
	f = e.flow(e.reader("site"), site)
	for _, word := range []string{"usage", "Approve", "alice", "Switch", "octo/widgets", "#10", "#11"} {
		if strings.Contains(string(mustJSON(f)), word) {
			t.Errorf("a reader of the site is told %q:\n%s", word, mustJSON(f))
		}
	}

	if _, err := e.scheduler.RequestErasure(context.Background(), site, "operator:alice", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.scheduler.Erase(context.Background(), site); err != nil {
		t.Fatal(err)
	}
	f = e.flow(e.owner, app)
	if len(f.Boxes) != len(whole.Boxes) || strings.Contains(string(mustJSON(f)), "Publish the wording") {
		t.Errorf("after an erasure:\n%s", mustJSON(f))
	}
	for i, b := range f.Boxes {
		if was := whole.Boxes[i]; was.Ref == "#20" && (!b.Erased || b.ID != was.ID || b.Title+b.Ref+b.Detail+strings.Join(b.Words, "") != "" || b.Links != nil) {
			t.Errorf("the erased Work's box: %s", mustJSON(b))
		}
	}
}

// Anyone who may open an issue may write what an agent's mark says in it. That
// alone links nothing, whether the issue comes now or is read back from before
// operations said what they opened; an issue this connection wrote is linked
// then by the mark in it.
func TestWorkFlowNeedsMoreThanACopiedMark(t *testing.T) {
	e := newFlowEnv(t)
	_, w := e.claim("Add usage reports", "", "bug")
	mark := "<!-- open-conduit:agent work=" + string(w.ID) + " intent=i1 -->"
	n, copied := e.claim("Mine, really", "Look what I found.\n\n"+mark, "bug")
	issue := func(number int, own bool, revises bool) {
		data, _ := json.Marshal(gh.IssuePayload{Repo: ghRepo, Number: number, Title: "From before", Body: "Do this too.\n\n" + mark, State: "open", ByConnection: own, CreatedAt: e.clock.Now()})
		at := e.clock.Now()
		key := domain.CorrelationKey{Source: ghNS, ExternalID: gh.IssueKey(number, "")}
		ev := domain.Event{ID: domain.ID("before-" + itoa(number)), Type: gh.TypeIssueOpen, Source: ghNS, DeliveryID: "before-" + itoa(number), OccurredAt: at, ReceivedAt: at, Revises: revises, CorrelationKey: &key, Data: domain.Payload{Schema: gh.SchemaIssue, Data: data}}
		e.read(func(tx storage.Tx) error {
			if _, _, err := tx.AcceptEvent(ev); err != nil {
				return err
			}
			return tx.SetEventScope(ev.ID, ghScope)
		})
	}
	issue(501, true, false)
	issue(502, false, false)
	issue(503, true, true) // somebody may have edited the mark in
	e.converge()
	var keys []string
	e.read(func(tx storage.Tx) error {
		items, err := runtime.OpenedByWorkInTx(tx, w.ID)
		for _, i := range items {
			for _, k := range i.Keys {
				keys = append(keys, k.ExternalID)
			}
		}
		return err
	})
	if strings.Join(keys, " ") != "issue/501" {
		t.Fatalf("read back: %v", keys)
	}
	if f := e.flow(e.owner, copied.ID); len(f.Boxes) != 1 || len(f.Links) != 0 {
		t.Fatalf("the flow of #%d, whose mark is copied:\n%s", n, flowText(f))
	}
}

// A flow holds only so many things, and says that it left some out. Work that a
// Work asked for is in its flow as what it opened is.
func TestWorkFlowIsBounded(t *testing.T) {
	e := newFlowEnv(t)
	_, w := e.claim("Tidy every page", "", "bug")
	e.read(func(tx storage.Tx) error {
		if err := tx.PutWork(domain.Work{ID: "child", ParentID: w.ID, ScopeID: ghScope, Kind: "fixture.task", State: domain.WorkReady, CreatedAt: e.clock.Now(), Display: &domain.WorkDisplay{Title: "Count the pages"}}, 0); err != nil {
			return err
		}
		for n := range 5 {
			if err := runtime.OpenedInTx(tx, e.clock.Now().Add(time.Second), gh.Type, extension.Opened{ID: "page-" + itoa(n), WorkID: w.ID, Keys: []domain.CorrelationKey{{Source: ghNS, ExternalID: "issue/" + itoa(600+n)}}}); err != nil {
				return err
			}
		}
		return nil
	})
	f := e.flow(e.owner, "child")
	if len(f.Boxes) != 7 || f.LeftOut != 0 || !strings.Contains(flowText(f), ": Count the pages; queued") || !strings.Contains(flowText(f), "app #10 -> app asked") {
		t.Fatalf("the flow of a child: %d left out\n%s", f.LeftOut, flowText(f))
	}
	e.read(func(tx storage.Tx) error {
		for n := range 90 {
			if err := runtime.OpenedInTx(tx, e.clock.Now(), gh.Type, extension.Opened{ID: "more-" + itoa(n), WorkID: w.ID, Keys: []domain.CorrelationKey{{Source: ghNS, ExternalID: "issue/" + itoa(700+n)}}}); err != nil {
				return err
			}
		}
		return nil
	})
	if f = e.flow(e.owner, w.ID); len(f.Boxes) != 60 || f.LeftOut != 37 {
		t.Fatalf("%d boxes, %d left out", len(f.Boxes), f.LeftOut)
	}
}

// An issue whose number GitHub's answer never brought is linked once it is
// found, long after the call that opened it.
func TestWorkFlowOfAnIssueWhoseNumberCameLater(t *testing.T) {
	e := newFlowEnv(t)
	_, w := e.claim("Add usage reports", "", "bug")
	a := e.start(w.ID)
	e.fake.LoseNextResponse("/repos/"+ghRepo+"/issues", 1)
	out := e.must(a, gh.OpIssueCreate, "follow-up", map[string]any{"title": "Follow up", "body": "Later."})
	if out["state"] != "pending" {
		t.Fatalf("control: the call has its number: %v", out)
	}
	e.ends(a, domain.OutcomeHandoff, "done")
	if f := e.flow(e.owner, w.ID); len(f.Boxes) != 1 {
		t.Fatalf("an issue that may not be there is shown:\n%s", flowText(f))
	}
	for range 5 {
		e.after(time.Minute)
		e.converge()
	}
	wantFlow(t, "once it is found", flowText(e.flow(e.owner, w.ID)), `app #10: Add usage reports; idle; asked for by alice
app #11: Follow up; queued
app #10 -> app #11 opened
`)
}
