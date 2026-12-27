package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// oneTurnEach gives each person one turn a month.
func oneTurnEach(o *runtime.SchedulerOptions) {
	o.Budgets = []runtime.Budget{{Unit: "turns", Per: runtime.BudgetPerPerson, Period: "month", Max: 1}}
}

// overTheirs starts work, which must be held for its person's own budget.
func overTheirs(t *testing.T, s *runtime.Scheduler, work domain.ID) {
	t.Helper()
	if _, err := s.Start(context.Background(), work); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("%s started past its person's budget: %v", work, err)
	}
}

// handOn has work hand on a task, which is about to start.
func handOn(t *testing.T, store storage.Store, router *runtime.Router, s *runtime.Scheduler, now func() time.Time, parent domain.Work, binding string) domain.ID {
	t.Helper()
	control, err := runtime.NewControl(store, now, router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	w, _, err := control.CreateWork(context.Background(), runtime.ManualWork{ScopeID: parent.ScopeID, ParentID: parent.ID, Kind: "fixture.task", Binding: binding, DeliveryID: "task-of-" + string(parent.ID)})
	if err != nil {
		t.Fatal(err)
	}
	if w.RequestedBy == "" || w.RequestedBy != parent.RequestedBy {
		t.Fatalf("a hand-off of %q's is asked for by %q", parent.RequestedBy, w.RequestedBy)
	}
	return w.ID
}

// TestGitHubTellsWhoseBudgetHoldsTheirIssue (#1933): the issue, the PR or the
// hand-off that somebody's own used-up budget holds says so where they asked, to
// them and once. Another person's issue starts and says nothing, and so does one a
// bot opened, which is nobody's.
func TestGitHubTellsWhoseBudgetHoldsTheirIssue(t *testing.T) {
	const told = "@alice, " + gh.LimitNotice
	e := newToolsEnv(t)
	e.limits = oneTurnEach
	e.compose()
	e.converge()
	first, w := e.claim("Header wobbles", "")
	if w.RequestedBy != "github:alice" {
		t.Fatalf("alice's issue was asked for by %q", w.RequestedBy)
	}
	e.finish(e.start(w.ID), nil)
	second, held := e.claim("Footer wobbles", "")
	overTheirs(t, e.scheduler, held.ID)
	e.converge()
	e.converge()
	e.shows("held", second, atWork, told)
	e.shows("the one that ran", first, atWork)

	// Let go for one more turn and held again for the same limit, it says no more.
	control, err := runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := control.ReleaseWork(context.Background(), held.ID, e.work(held.ID).Revision, "once", "release-1"); err != nil {
		t.Fatal(err)
	}
	e.finish(e.start(held.ID), nil)
	e.says(second, "c-1", "And the sidebar.")
	overTheirs(t, e.scheduler, held.ID)
	e.reopen()
	e.compose()
	e.clock.Add(time.Hour)
	e.converge()
	e.shows("held again", second, atWork, told)

	// The next month's is news.
	e.clock.Add(31 * 24 * time.Hour)
	third, next := e.claim("Sidebar wobbles", "")
	e.finish(e.start(next.ID), nil)
	e.says(third, "c-2", "And the menu.")
	overTheirs(t, e.scheduler, next.ID)
	child := handOn(t, e.store, e.router, e.scheduler, e.clock.Now, e.work(next.ID), "agent")
	overTheirs(t, e.scheduler, child)
	e.converge()
	e.converge()
	e.shows("held with its hand-off", third, atWork, told, told)

	for _, by := range []githubtest.User{{Login: "bob", Type: "User"}, {Login: "ci[bot]", Type: "Bot"}} {
		n := e.fake.OpenIssue("Another", "", by)
		data, _ := json.Marshal(gh.IssuePayload{Repo: ghRepo, Number: n, Title: "Another", State: "open", Author: by.Login, AuthorType: by.Type, AuthorAssociation: "OWNER"})
		key := domain.CorrelationKey{Source: ghNS, ExternalID: gh.IssueKey(n, "")}
		if _, _, err := e.ingress.Accept(context.Background(), ghScope, domain.Event{ID: domain.ID("open-" + by.Login), Type: gh.TypeIssueOpen, Source: ghNS, DeliveryID: "open-" + by.Login,
			OccurredAt: e.clock.Now(), ReceivedAt: e.clock.Now(), CorrelationKey: &key, Data: domain.Payload{Schema: gh.SchemaIssue, Data: data}}); err != nil {
			t.Fatal(err)
		}
		e.route()
		theirs, ok := e.workFor(gh.IssueKey(n, ""))
		want := map[string]string{"User": "github:" + by.Login}[by.Type]
		if !ok || theirs.RequestedBy != want {
			t.Fatalf("%s's issue: claimed %v, asked for by %q, want %q", by.Login, ok, theirs.RequestedBy, want)
		}
		e.start(theirs.ID)
		e.converge()
		e.shows(by.Login+"'s", n, atWork)
	}
}

// An issue an operator claimed by hand is theirs, not its author's, and says so
// without a name GitHub would take for somebody else's.
func TestGitHubClaimedByHandIsTheClaimers(t *testing.T) {
	e := newToolsEnv(t)
	e.limits = oneTurnEach
	e.compose()
	e.converge()
	n := e.fake.OpenIssue("Header wobbles", "", ghAlice, "backlog")
	e.sync()
	if _, err := e.claimAction(n, "claim-1"); err != nil {
		t.Fatal(err)
	}
	w, ok := e.workFor(gh.IssueKey(n, ""))
	if !ok || w.RequestedBy != extension.LocalOperator.String() {
		t.Fatalf("claimed %v, asked for by %q", ok, w.RequestedBy)
	}
	e.finish(e.start(w.ID), nil)
	e.says(n, "c-1", "And the footer.")
	overTheirs(t, e.scheduler, w.ID)
	e.converge()
	e.shows("held", n, append(slices.Clone(atWork), "backlog"), gh.OthersLimitNotice)
}

// A Linear or Jira issue says it too, once, and for what its Work handed on.
func TestTrackerTellsThatABudgetHoldsTheIssue(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newFailing(t, make)
			e.limits, e.result = oneTurnEach, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff}}
			e.compose()
			e.converge()
			key := e.f.key1
			w := e.claim(key)
			if kind, id, _ := strings.Cut(w.RequestedBy, ":"); kind != name || id == "" {
				t.Fatalf("asked for by %q", w.RequestedBy)
			}
			if _, err := e.scheduler.Start(context.Background(), w.ID); err != nil {
				t.Fatal(err)
			}
			child := handOn(t, e.store, e.router, e.scheduler, e.clock.Now, w, "agent")
			overTheirs(t, e.scheduler, child)
			for range 2 {
				e.converge()
			}
			e.shows("with a hand-off held", key, atWork, "In Progress", tracker.LimitNotice)
			e.restart()
			e.clock.Add(time.Hour)
			e.converge()
			e.shows("after a restart", key, atWork, "In Progress", tracker.LimitNotice)
		})
	}
}

// Somebody whose own budget is used up is told in their Slack thread, by name and
// once for each message, with failure_replies off as well as on. Work held for any
// other budget is nobody's to be told of.
func TestSlackTellsWhoseBudgetHoldsTheirThread(t *testing.T) {
	resets := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	over := inproc.HoldStatus{Kind: inproc.HoldBudget, Reason: "Over budget: …", ReasonCode: extension.ReasonPersonBudget, Detail: "50 usd per month", ResetsAt: resets}
	told := fmt.Sprintf("<@%s>, you've reached your limit of 50 usd per month, so I've put this on hold. Someone who runs me can let it go on, or raise the limit. The count starts again on <!date^%d^{date_short} at {time}|1 Jan at 00:00 UTC>, but this stays on hold until they do.", slAlice, resets.Unix())
	for name, c := range map[string]struct {
		extra string
		hold  inproc.HoldStatus
		want  string
	}{
		"replies off":     {"", over, told},
		"replies on":      {slFailureReplies, over, told},
		"in other words":  {`,"failure_replies":{"enabled":true,"reasons":{"person_budget":"Ask finance."}}`, over, "Ask finance."},
		"a dry run":       {`,"projection":{"dry_run":true}`, over, ""},
		"another budget":  {slFailureReplies, inproc.HoldStatus{Kind: inproc.HoldBudget, Reason: "Over budget: …"}, ""},
		"an unsaid limit": {"", inproc.HoldStatus{Kind: inproc.HoldUsageLimit}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSlackEnv(t, c.extra, sl.IngressOptions{})
			root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
			e.sync()
			e.reconcile()
			e.route()
			w, _ := e.workFor(root)
			if w.RequestedBy != "slack:"+slAlice {
				t.Fatalf("asked for by %q", w.RequestedBy)
			}
			var want []string
			says := func(when string) {
				t.Helper()
				if c.want != "" {
					want = append(want, c.want)
				}
				e.converge()
				e.converge()
				var got []string
				for _, m := range e.fake.AgentReplies(slChannel, root) {
					got = append(got, m.Text)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("%s: told %q, want %q", when, got, want)
				}
			}
			asked := 0
			c.hold.At = e.clock.Now()
			e.holdWork(w.ID, &c.hold, &asked)
			says("held")
			// Somebody else writes in it: it is still Alice's budget.
			e.say(w.ID, root, slBob, "Same here.")
			e.sync()
			e.reconcile()
			e.route()
			c.hold.At = e.clock.Now()
			e.holdWork(w.ID, &c.hold, &asked)
			says("another message")
		})
	}
}

// What a Slack conversation handed on is told of in its thread.
func TestSlackTellsOfABudgetThatHoldsAHandOff(t *testing.T) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	const child domain.ID = "work/handed-on"
	e.read(func(tx storage.Tx) error {
		return tx.PutWork(domain.Work{ID: child, Kind: "fixture.task", ScopeID: w.ScopeID, ParentID: w.ID, RequestedBy: w.RequestedBy, State: domain.WorkReady}, 0)
	})
	asked := 0
	e.holdWork(child, &inproc.HoldStatus{Kind: inproc.HoldBudget, At: e.clock.Now(), ReasonCode: extension.ReasonPersonBudget, Detail: "5 usd"}, &asked)
	for range 3 {
		e.converge()
	}
	got := e.fake.AgentReplies(slChannel, root)
	if want := "<@" + slAlice + ">, you've reached your limit of 5 usd, so I've put this on hold. Someone who runs me can let it go on, or raise the limit."; len(got) != 1 || got[0].Text != want {
		t.Fatalf("told %+v, want %q once", got, want)
	}
}

// TestDaemonBudgetOnEachPerson (#1933): on a real daemon, a person's second issue
// is held once their own budget is used up, with a reason that names them, and
// says so to them on GitHub. Another's issue and Work an operator starts run.
// GET /v1/usage says what each has used, and what one has alone.
func TestDaemonBudgetOnEachPerson(t *testing.T) {
	ctx := context.Background()
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	alice, bob := githubtest.User{Login: "Alice", Type: "User"}, githubtest.User{Login: "bob", Type: "User"}
	first := fake.OpenIssue("Header wobbles", "", alice)
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	cfg, err := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"budgets": []any{
			map[string]any{"unit": "attempts", "per": "person", "period": "month", "max": 1},
			map[string]any{"unit": "attempts", "per": "person", "period": "month", "max": 5, "person": "operator:local"},
			map[string]any{"unit": "turns", "per": "person", "scope": "app", "max": 50}}},
		"connections": []any{map[string]any{"id": "github", "type": "github", "config": map[string]any{"api_url": fake.URL}, "secret_refs": map[string]any{"token": "env:OC_TEST_GITHUB_TOKEN"}}},
		"scopes": []any{map[string]any{
			"id": "app", "name": "App",
			"authorization": map[string]any{"connections": []string{"github"}, "operations": []string{}, "read_scopes": []any{}},
			"bindings":      []any{map[string]any{"name": "run", "executor": "shell", "operations": []string{}, "config": map[string]any{"command": "true"}}},
			"routes":        []any{map[string]any{"name": "issues", "handler": "github", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			"extensions": []any{map[string]any{"name": "entry", "type": "github", "connection": "github", "secret_names": []any{},
				"config": map[string]any{"scope": "app", "namespace": "github/octo/widgets", "repo": "octo/widgets", "reconcile_seconds": 1}}},
		}}})
	if err != nil {
		t.Fatal(err)
	}
	d := newDrill(t)
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	workOf := func(n int, ready func(client.Work) bool) (out client.Work) {
		t.Helper()
		d.until(fmt.Sprintf("issue %d's Work", n), 60*time.Second, func() bool {
			works, err := d.c.Works(ctx, url.Values{"scope_id": {"app"}})
			if err != nil {
				return false
			}
			for _, w := range works.Items {
				if len(w.CorrelationKeys) == 0 || w.CorrelationKeys[0].ExternalID != gh.IssueKey(n, "") {
					continue
				}
				// A list leaves out what holds each.
				if out, err = d.c.Work(ctx, w.ID); err == nil && ready(out) {
					return true
				}
			}
			return false
		})
		return out
	}
	ran := func(w client.Work) bool {
		return slices.ContainsFunc(d.runsOf(w.ID), func(r client.Run) bool { return r.State == "completed" || r.State == "handoff" })
	}
	workOf(first, ran)
	second, others := fake.OpenIssue("Footer wobbles", "", alice), fake.OpenIssue("Sidebar wobbles", "", bob)
	held := workOf(second, func(w client.Work) bool { return w.Hold != nil })
	if held.Hold.Kind != "budget" || !strings.HasPrefix(held.Hold.Reason, "Over budget: 1 attempts used by github:Alice of 1 attempts per person per month. ") {
		t.Fatalf("held with %+v", held.Hold)
	}
	workOf(others, ran)
	mine, err := d.c.CreateWork(ctx, client.WorkRequest{ScopeID: "app", Kind: "drill.work", Binding: "run"}, "mine")
	if err != nil {
		t.Fatal(err)
	}
	d.ends(mine.Work.ID)
	d.until("alice's issue telling her", 60*time.Second, func() bool {
		said := withoutFinishedNotice(fake.Comments(second))
		return len(said) == 1 && strings.HasPrefix(said[0].Body, "@Alice, "+gh.LimitNotice)
	})
	if said := withoutFinishedNotice(fake.Comments(others)); len(said) != 0 {
		t.Fatalf("bob's issue says %+v", said)
	}
	counts := func(u client.UsageReport) string {
		var out []string
		for _, b := range u.Budgets {
			for _, c := range b.Counts {
				out = append(out, fmt.Sprintf("%s %g/%g", c.Person, c.Used, b.Max))
			}
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	today := time.Now().UTC().Format(time.DateOnly)
	all, err := d.c.Usage(ctx, today, today)
	if err != nil || counts(all) != "github:Alice 1/1, github:Alice 1/50, github:bob 1/1, github:bob 1/50, operator:local 1/5, operator:local 1/50" {
		t.Fatalf("everybody's: %s (%v)", counts(all), err)
	}
	one, err := d.c.UsagePerson(ctx, "github:ALICE")
	if err != nil || counts(one) != "github:Alice 1/1, github:Alice 1/50" || len(one.Days) != 0 {
		t.Fatalf("Alice's alone: %s, %d days (%v)", counts(one), len(one.Days), err)
	}
	if _, err := d.c.UsagePerson(ctx, "Alice"); err == nil {
		t.Fatal("a person with no kind was taken")
	}
	// Who may read some scopes isn't told what a person used across them all.
	issued, err := d.c.IssueOperator(ctx, client.OperatorRequest{Name: "vera", Grants: []client.Grant{{Scope: "app", Role: "view"}}})
	if err != nil {
		t.Fatal(err)
	}
	vera, err := client.New("unix://"+filepath.Join(d.state, "management.sock"), issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	some, err := vera.UsagePerson(ctx, "github:Alice")
	if err != nil || counts(some) != "github:Alice 1/50" || !slices.ContainsFunc(some.Budgets, func(b client.UsageBudget) bool { return b.Withheld && b.Unit == "attempts" }) {
		t.Fatalf("who may read app is shown %+v (%v)", some.Budgets, err)
	}
	spend := func(args ...string) (string, int) {
		var out, errOut bytes.Buffer
		code := cli.RunOperator("v", "c", append([]string{"--data-dir", d.state, "spend"}, args...), cli.Env{Getenv: func(string) string { return "" }, Cwd: d.root}, &out, &errOut)
		return out.String() + errOut.String(), code
	}
	if got, code := spend("--person", "github:alice"); code != 0 || !regexp.MustCompile(`(?m)^1 attempts? per person per month +\S+ 00:00 UTC +github:Alice +1 +100%, used up$`).MatchString(got) || strings.Contains(got, "bob") || strings.Contains(got, "MODEL") {
		t.Errorf("spend --person printed (%d)\n%s", code, got)
	}
	var printed client.UsageReport
	if got, code := spend("--person", "github:bob", "--json"); code != 0 || json.Unmarshal([]byte(got), &printed) != nil || counts(printed) != "github:bob 1/1, github:bob 1/50" {
		t.Errorf("spend --person --json printed (%d)\n%s", code, got)
	}
	for _, args := range [][]string{{"--person", "alice"}, {"--person", ""}, {"--person", "github:alice", "--days", "7"}, {"--person", "github:alice", "--top", "3"}} {
		if got, code := spend(args...); code != 2 || !strings.Contains(got, "--person KIND:ID") {
			t.Errorf("spend %q exited %d: %s", args, code, got)
		}
	}
}
