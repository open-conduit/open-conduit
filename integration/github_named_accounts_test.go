package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// namedEnv is the tools environment with the GitHub extension beside it, which
// looks up the logins the config names.
type namedEnv struct {
	*toolsEnv
	p *githubProcess
}

func newNamedEnv(t *testing.T) *namedEnv {
	t.Helper()
	e := newAdmitEnv(t, "")
	return &namedEnv{e, e.githubProcess()}
}

// apply gives the config a route for what authors open, before the one for
// everyone admitted, and the entry's admit.commenters.
func (e *namedEnv) apply(authors, commenters []string) {
	e.t.Helper()
	admit, _ := json.Marshal(map[string]any{"commenters": commenters})
	e.putScope(ghScope, strings.TrimSuffix(ghExtensionConfig(), "}")+`,"admit":`+string(admit)+`}`)
	if len(authors) > 0 {
		config, _ := json.Marshal(map[string]any{"authors": authors})
		e.read(func(tx storage.Tx) error {
			s, err := tx.Scope(ghScope)
			if err != nil {
				return err
			}
			s.Routes = append([]domain.Route{{Name: "named", Handler: gh.Type, Binding: "agent", ActivePolicy: "queue", Config: domain.Payload{Schema: "core.route.v1", Data: config}}}, s.Routes...)
			return tx.PutScope(s, s.Revision)
		})
	}
	e.p.configure(ghRepo)
}

// opened reports whether an issue opened by user, a stranger to the
// repository, starts Work.
func (e *namedEnv) opened(user githubtest.User) (domain.Work, int, bool) {
	e.t.Helper()
	n := e.fake.OpenIssue("Help", "", user)
	e.fake.SetAssociation(n, "NONE")
	e.sync()
	w, ok := e.workFor(gh.IssueKey(n, ""))
	if !ok {
		e.refusedFor(n) // it was seen
	}
	return w, n, ok
}

// refusedFor is why the route that names authors left issue n.
func (e *namedEnv) refusedFor(n int) string {
	e.t.Helper()
	for _, a := range e.events() {
		var p gh.IssuePayload
		if a.Event.Type == gh.TypeIssueOpen && json.Unmarshal(a.Event.Data.Data, &p) == nil && p.Number == n {
			return reasons(e.trace(a.Event))["named"]
		}
	}
	e.t.Fatalf("issue %d was not accepted", n)
	return ""
}

// later is an hour on, here and at GitHub, when the logins are looked up again.
func (e *namedEnv) later() {
	e.t.Helper()
	e.clock.Add(time.Hour)
	e.fake.Advance(time.Hour)
	e.p.run("named_logins")
}

// heard reports whether work, which has handed back, is started by a comment
// on issue n by user, a stranger to the repository.
func (e *namedEnv) heard(work domain.ID, n int, user githubtest.User) bool {
	e.t.Helper()
	said := e.commentBy(n, user, "NONE", "And this.")
	e.sync()
	e.comment(said) // it was seen
	if len(e.queued(work)) == 0 {
		return false
	}
	e.handBack(work)
	return true
}

func (e *namedEnv) handBack(work domain.ID) {
	e.t.Helper()
	e.finish(e.start(work), &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
}

// doctor is the github check's code and items.
func (e *namedEnv) doctor() (code, items string) {
	c := e.p.x.Checks()[0].Run(context.Background(), protocol.CheckConfig{})
	return c.Code, strings.Join(c.Items, "\n")
}

// A login a route's authors or admit.commenters names admits the account that
// had it when the config first named it. Once another account has the login it
// starts no Work and is heard nowhere, and doctor names it. Taking the login
// out of the config and putting it back accepts that account.
func TestGitHubNamedLoginAdmitsOnlyTheAccountItNamed(t *testing.T) {
	bob := githubtest.User{Login: "bob", Type: "User"}
	e := newNamedEnv(t)
	e.apply([]string{"mallory"}, []string{"bob"})
	e.p.run("named_logins")

	w, n, ok := e.opened(ghMallory)
	if !ok || w.Route != "named" {
		t.Fatalf("the named author's issue: claimed %v by %q", ok, w.Route)
	}
	e.handBack(w.ID)
	if !e.heard(w.ID, n, ghMallory) || !e.heard(w.ID, n, bob) {
		t.Fatal("the accounts the config named weren't heard")
	}
	if code, items := e.doctor(); code == "login_moved" || strings.Contains(items, "login") {
		t.Fatalf("doctor while nothing has moved: %s %s", code, items)
	}

	mallory2, bob2 := ghMallory, bob
	mallory2.ID, bob2.ID = 99, 98
	e.fake.SetAccount("mallory", mallory2.ID)
	e.fake.SetAccount("bob", bob2.ID)
	_, refused, ok := e.opened(mallory2)
	if ok {
		t.Fatal("another account with the named login started Work")
	}
	if e.heard(w.ID, n, mallory2) || e.heard(w.ID, n, bob2) {
		t.Fatal("another account with a named login was heard")
	}
	if why := e.refusedFor(refused); !strings.Contains(why, "isn't the GitHub account") || !strings.Contains(why, "put it back") {
		t.Fatalf("the route says %q", why)
	}
	said := e.commentBy(n, bob2, "NONE", "Hello?")
	e.sync()
	if why := reasons(e.trace(e.comment(said).Event))["named"]; !strings.Contains(why, "isn't the GitHub account") {
		t.Fatalf("the route says of the comment %q", why)
	}
	// In the thread, the same login is admitted or not by its account.
	e.commentBy(n, ghAlice, "OWNER", "Go on.")
	e.sync()
	run := e.start(w.ID)
	var bobs []bool
	for _, c := range e.must(run, gh.OpIssueView, "", nil)["comments"].([]any) {
		if c := c.(map[string]any); c["author"] == "bob" {
			bobs = append(bobs, c["not_admitted"] == true)
		}
	}
	if len(bobs) != 3 || bobs[0] == bobs[2] {
		t.Fatalf("bob's comments marked as not admitted: %v", bobs)
	}
	e.finish(run, nil)

	e.later()
	code, items := e.doctor()
	for _, login := range []string{"mallory", "bob"} {
		if !strings.Contains(items, "the login "+login+" belongs to another GitHub account") || !strings.Contains(items, "take "+login+" out of the config") {
			t.Errorf("doctor doesn't name %s: %s", login, items)
		}
	}
	if code != "login_moved" {
		t.Errorf("doctor: %s", code)
	}

	// Naming someone else meanwhile, or applying again, accepts nobody.
	e.apply([]string{"mallory", "trent"}, []string{"bob"})
	e.p.run("named_logins")
	if _, _, ok := e.opened(mallory2); ok {
		t.Fatal("an apply that kept the login accepted its new account")
	}
	// The two applies, with no task run between them.
	e.apply(nil, []string{"bob"})
	e.apply([]string{"mallory"}, []string{"bob"})
	e.p.run("named_logins")
	w, n, ok = e.opened(mallory2)
	if !ok {
		t.Fatal("the account the config names again started no Work")
	}
	e.handBack(w.ID)
	if !e.heard(w.ID, n, mallory2) || e.heard(w.ID, n, bob2) {
		t.Fatal("putting one login back didn't accept its account alone")
	}
	if _, _, ok := e.opened(ghMallory); ok {
		t.Fatal("the account named before still starts Work")
	}
	if _, items := e.doctor(); strings.Contains(items, "mallory") || !strings.Contains(items, "the login bob") {
		t.Fatalf("doctor afterwards: %s", items)
	}
}

// A login that belonged to nobody when the config first named it admits
// nobody, whoever takes it later.
func TestGitHubNamedLoginOfNobodyAdmitsNobody(t *testing.T) {
	e := newNamedEnv(t)
	e.fake.SetAccount("mallory", 0)
	e.apply([]string{"mallory"}, nil)
	e.p.run("named_logins")
	if code, items := e.doctor(); code != "login_moved" || !strings.Contains(items, "no GitHub account has the login mallory") {
		t.Fatalf("doctor: %s %s", code, items)
	}
	e.fake.SetAccount("mallory", 99)
	if _, _, ok := e.opened(githubtest.User{ID: 99, Login: "mallory", Type: "User"}); ok {
		t.Fatal("whoever took the login started Work")
	}
}

// What doesn't change the account leaves the person named admitted: another
// letter case, a bot's login, and the one login GitHub can't look up.
func TestGitHubNamedLoginStillAdmitsWhoeverItNames(t *testing.T) {
	for name, c := range map[string]struct {
		named string
		user  githubtest.User
	}{
		"another letter case": {"MALLORY", ghMallory},
		"a bot":               {"Dependabot[bot]", githubtest.User{Login: "dependabot[bot]", Type: "Bot"}},
		"GitHub's Copilot":    {"Copilot", githubtest.User{ID: 198982749, Login: "Copilot", Type: "Bot"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newNamedEnv(t)
			e.fake.SetAccount("copilot", 0) // as GET /users/Copilot answers
			e.apply([]string{c.named}, []string{c.named})
			e.p.run("named_logins")
			w, n, ok := e.opened(c.user)
			if !ok {
				t.Fatal("started no Work")
			}
			e.handBack(w.ID)
			if !e.heard(w.ID, n, c.user) {
				t.Fatal("wasn't heard")
			}
			if code, items := e.doctor(); code == "login_moved" {
				t.Fatalf("doctor: %s", items)
			}
		})
	}
}

// While GitHub can't be asked whose a login is, it admits whoever has it. The
// lookup is tried again, and from then on the login is that account's.
func TestGitHubNamedLoginWorksWhileItCantBeLookedUp(t *testing.T) {
	for name, status := range map[string]int{"an outage": 502, "a refusal": 403} {
		t.Run(name, func(t *testing.T) {
			e := newNamedEnv(t)
			e.fake.Answer("/users/", status)
			e.apply([]string{"mallory"}, []string{"mallory"})
			e.p.run("named_logins")
			w, n, ok := e.opened(ghMallory)
			if !ok {
				t.Fatal("started no Work")
			}
			e.handBack(w.ID)
			if !e.heard(w.ID, n, ghMallory) {
				t.Fatal("wasn't heard")
			}
			e.fake.Answer("/users/", 0)
			e.later()
			other := githubtest.User{ID: 99, Login: "mallory", Type: "User"}
			if _, _, ok := e.opened(other); ok || e.heard(w.ID, n, other) {
				t.Fatal("the lookup wasn't tried again")
			}
			if !e.heard(w.ID, n, ghMallory) {
				t.Fatal("wasn't heard once looked up")
			}
			// A later look that fails changes nothing.
			e.fake.Answer("/users/", status)
			e.later()
			if !e.heard(w.ID, n, ghMallory) {
				t.Fatal("a failed look shut out the account named")
			}
			if e.heard(w.ID, n, other) {
				t.Fatal("a failed look let another account in")
			}
		})
	}
}

// Disabling a scope isn't taking its logins out of the config: enabled again,
// they still name the accounts they did.
func TestGitHubNamedLoginOutlastsADisabledScope(t *testing.T) {
	e := newNamedEnv(t)
	e.apply([]string{"mallory"}, nil)
	e.p.run("named_logins")
	e.p.x.Configure(context.Background(), protocol.ConfigureParams{Generation: "2", Disabled: []protocol.ConfigEntry{{ScopeID: ghScope, Type: gh.Type, Name: "octo-widgets", Config: json.RawMessage(ghExtensionConfig())}}})
	e.p.run("named_logins")
	e.fake.SetAccount("mallory", 99)
	e.p.configure(ghRepo)
	e.p.run("named_logins")
	if _, _, ok := e.opened(githubtest.User{ID: 99, Login: "mallory", Type: "User"}); ok {
		t.Fatal("whoever took the login while the scope was disabled started Work")
	}
}
