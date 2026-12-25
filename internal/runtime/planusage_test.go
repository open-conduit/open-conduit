package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// planRig is a limitRig whose turns are told how much of their plan is used.
type planRig struct {
	*limitRig
	told map[string]*extension.PlanUsage
	fail bool
	n    int
}

func newPlanRig(t *testing.T) *planRig {
	t.Helper()
	r := &planRig{limitRig: newLimitRig(t), told: map[string]*extension.PlanUsage{}}
	base := r.e.OnRun
	r.e.OnRun = func(ctx context.Context, req extension.RunRequest) (extension.RunHandle, error) {
		h, err := base(ctx, req)
		if err != nil {
			return h, err
		}
		result := &h.(*schedulerHandle).Result
		if r.fail {
			result.Outcome = domain.Outcome{Kind: domain.OutcomeFailed, Summary: "broken"}
		}
		for _, value := range req.Context.Secrets {
			if u := r.told[value]; u != nil && strings.Contains(string(req.Context.Config.Data), secretNamed(req.Context.Secrets, value)) {
				result.Plan = u
			}
		}
		return h, nil
	}
	return r
}

func secretNamed(secrets map[string]string, value string) string {
	for name, v := range secrets {
		if v == value {
			return `"secret":"` + name + `"`
		}
	}
	return "\x00"
}

// used is a reading of the week, percent of it used, made ago.
func (r *planRig) used(percent float64, ago time.Duration) *extension.PlanUsage {
	resets := r.f.Clock.Now().Add(40 * time.Hour)
	return &extension.PlanUsage{ReadAt: r.f.Clock.Now().Add(-ago), Windows: []extension.PlanWindow{{ID: "seven_day", Name: "week", UsedPercent: &percent, ResetsAt: &resets, Length: 7 * 24 * time.Hour}}}
}

// turn runs new Work on binding, whose turn is told usage on the credential
// value.
func (r *planRig) turn(binding, value string, usage *extension.PlanUsage) {
	r.t.Helper()
	r.told = map[string]*extension.PlanUsage{value: usage}
	r.n++
	r.run(r.work(fmt.Sprint("plan-", r.n), binding))
}

func everyScope(domain.ID) bool { return true }

// shown is each account a reader is shown: its name, bindings, windows and the
// age of its reading.
func (r *planRig) shown(sees func(domain.ID) bool) []string {
	r.t.Helper()
	accounts, err := r.s.PlanUsage(context.Background(), sees)
	if err != nil {
		r.t.Fatal(err)
	}
	out := []string{}
	for _, a := range accounts {
		s := a.Name + ":"
		for _, b := range a.Bindings {
			s += " " + string(b.ScopeID) + "/" + b.Name
		}
		for _, w := range a.Windows {
			s += fmt.Sprintf(" %s=%v", w.ID, *w.UsedPercent)
		}
		out = append(out, s+" "+r.f.Clock.Now().Sub(a.ReadAt).String())
	}
	return out
}

func (r *planRig) want(when string, want ...string) {
	r.t.Helper()
	if got := r.shown(everyScope); !slices.Equal(got, want) && len(got)+len(want) > 0 {
		r.t.Fatalf("%s:\n got %q\nwant %q", when, got, want)
	}
}

// rows is how many readings are kept.
func (r *planRig) rows() (n int) {
	r.t.Helper()
	r.read(func(tx storage.Tx) error {
		rows, err := tx.List("core.plan.usage", "")
		n = len(rows)
		for _, row := range rows {
			for _, secret := range r.secrets {
				if strings.Contains(string(row.Value)+row.Key, secret) {
					r.t.Fatalf("a reading keeps the credential: %s", row.Value)
				}
			}
		}
		return err
	})
	return n
}

const onPlan = "plan: routing-scope/fixture routing-scope/light routing-scope/second "

// The latest reading of a turn is its account's, whether the turn succeeded or
// failed, and is shown with every binding on the account and no other.
func TestPlanUsageIsKeptForTheAccount(t *testing.T) {
	r := newPlanRig(t)
	r.want("before any turn")
	r.turn("fixture", "plan-token-1", nil)
	r.want("a turn told nothing")

	r.turn("fixture", "plan-token-1", r.used(62, time.Minute))
	r.want("a turn that succeeded", onPlan+"seven_day=62 1m0s")
	r.fail = true
	r.turn("second", "plan-token-1", r.used(63, 0))
	r.fail = false
	r.want("a turn that failed", onPlan+"seven_day=63 0s")
	r.turn("light", "plan-token-1", r.used(12, 30*time.Second))
	r.want("an older reading that came later", onPlan+"seven_day=63 0s")
	r.turn("fixture", "plan-token-1", &extension.PlanUsage{ReadAt: r.f.Clock.Now()})
	r.turn("fixture", "plan-token-1", &extension.PlanUsage{Windows: r.used(1, 0).Windows})
	r.want("readings that say nothing, or not when", onPlan+"seven_day=63 0s")

	r.f.Clock.Advance(time.Minute)
	r.turn("key", "api-key-1", r.used(5, 0))
	r.want("another account's", "key: routing-scope/key seven_day=5 0s", onPlan+"seven_day=63 1m0s")
	r.restart()
	r.want("after a restart", "key: routing-scope/key seven_day=5 0s", onPlan+"seven_day=63 1m0s")
	if n := r.rows(); n != 2 {
		t.Fatalf("%d readings kept, want one for each account", n)
	}
	r.read(func(tx storage.Tx) error {
		rows, err := tx.List("core.scheduler.attempts", "")
		for _, row := range rows {
			if strings.Contains(string(row.Value), "seven_day") {
				t.Fatalf("a run's record keeps a reading: %s", row.Value)
			}
		}
		return err
	})
}

// A turn at the account's limit, and one that was stopped, were told too.
func TestPlanUsageOfATurnThatDidNotEndByItself(t *testing.T) {
	r := newPlanRig(t)
	resets := r.f.Clock.Now().Add(3 * time.Hour)
	r.e.limit("plan-token-1", &extension.UsageLimit{ResetsAt: &resets})
	r.turn("fixture", "plan-token-1", r.used(100, 0))
	r.want("at the limit", onPlan+"seven_day=100 0s")
	r.e.limit("plan-token-1", nil)

	r.f.Clock.Advance(time.Minute)
	work := r.work("stopped", "key")
	r.told = map[string]*extension.PlanUsage{"api-key-1": r.used(7, 0)}
	a, err := r.s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.control.CancelWork(context.Background(), work, r.revision(work), "enough", "stop"); err != nil {
		t.Fatal(err)
	}
	if err = r.s.Observe(context.Background(), a); err == nil {
		t.Fatal("the stopped turn's result was applied")
	}
	r.want("stopped", "key: routing-scope/key seven_day=7 0s", onPlan+"seven_day=100 1m0s")
}

// A window whose reset has passed is about a count that is over.
func TestPlanUsageEndsWithItsWindow(t *testing.T) {
	r := newPlanRig(t)
	u := r.used(62, 0)
	soon, used := r.f.Clock.Now().Add(2*time.Hour), 18.0
	u.Windows = append(u.Windows, extension.PlanWindow{ID: "five_hour", UsedPercent: &used, ResetsAt: &soon})
	r.turn("fixture", "plan-token-1", u)
	r.want("both under way", onPlan+"seven_day=62 five_hour=18 0s")
	r.f.Clock.Advance(2 * time.Hour)
	r.want("one reset", onPlan+"seven_day=62 2h0m0s")
	if n, err := r.s.ForgetPlanUsage(context.Background()); n != 0 || err != nil {
		t.Fatalf("forgot %d (%v) with a window under way", n, err)
	}
	r.f.Clock.Advance(38 * time.Hour)
	r.want("both reset")
	if n, err := r.s.ForgetPlanUsage(context.Background()); n != 1 || err != nil || r.rows() != 0 {
		t.Fatalf("forgot %d (%v), %d left", n, err, r.rows())
	}
}

// When its credential is replaced, or no binding uses it, a reading is shown
// to nobody and then goes.
func TestPlanUsageGoesWithItsCredential(t *testing.T) {
	r := newPlanRig(t)
	forget := func(want int) {
		t.Helper()
		if n, err := r.s.ForgetPlanUsage(context.Background()); n != want || err != nil {
			t.Fatalf("forgot %d (%v), want %d", n, err, want)
		}
	}
	r.turn("fixture", "plan-token-1", r.used(62, 0))
	r.want("before", onPlan+"seven_day=62 0s")
	r.secrets = map[string]string{"plan": "plan-token-2", "key": "api-key-1"}
	r.s.RecheckLimitsNow() // what storing a secret does
	r.want("replaced")
	forget(1)

	r.turn("fixture", "plan-token-2", r.used(3, 0))
	r.want("the new credential's", onPlan+"seven_day=3 0s")
	forget(0)
	r.bindings(map[string]string{"fixture": `{"secret":"key"}`, "second": `{"secret":"key"}`, "light": `{"secret":"key"}`, "key": `{"secret":"key"}`})
	r.want("no binding on it")

	// While a binding can't be asked, it may be on the account.
	r.secrets = map[string]string{"plan": "plan-token-2"}
	r.s.RecheckLimitsNow()
	forget(0)
	r.want("nor while they can't be asked")
	r.secrets["key"] = "api-key-1"
	r.s.RecheckLimitsNow()
	forget(1)
	if n := r.rows(); n != 0 {
		t.Fatalf("%d readings left", n)
	}
}

// A secret may be a command of the operator's to run, so none is asked for
// while there is no reading to show, nor by the sweep once it has looked.
func TestPlanUsageAsksForSecretsOnlyWhenItMust(t *testing.T) {
	r := newPlanRig(t)
	var asked atomic.Int32
	secrets := r.options.Secrets
	r.options.Secrets = func(ctx context.Context, state runtime.AttemptState) (map[string]string, error) {
		asked.Add(1)
		return secrets(ctx, state)
	}
	r.restart()
	sweep := func(when string, want int32) {
		t.Helper()
		asked.Store(0)
		r.f.Clock.Advance(10 * time.Minute)
		if n, err := r.s.ForgetPlanUsage(context.Background()); n != 0 || err != nil || asked.Load() != want {
			t.Fatalf("%s: forgot %d (%v), and asked for secrets %d times, want %d", when, n, err, asked.Load(), want)
		}
	}
	r.want("no reading")
	sweep("no reading", 0)
	r.turn("fixture", "plan-token-1", r.used(62, 0))
	r.restart()
	sweep("a new scheduler", 4)
	sweep("the next sweep", 0)
	r.s.RecheckLimitsNow()
	sweep("after a secret was stored", 4)
	r.want("the readers'", onPlan+"seven_day=62 30m0s")
	if asked.Load() != 4 {
		t.Fatalf("a reader asked for secrets again at once: %d", asked.Load())
	}
}

// teamRig is a planRig with two scopes beneath the first, team and squad under
// it, that inherit its bindings. own is what a scope resolves in place of the
// first one's secrets, and scopes whether each is enabled; one that isn't is
// refused secrets, as the host does. stored has a scope's row hold what it
// inherits, as config writes it; the chain is followed for one that doesn't.
type teamRig struct {
	*planRig
	own    map[domain.ID]map[string]string
	scopes map[domain.ID]bool
}

func newTeamRig(t *testing.T, stored bool) *teamRig {
	t.Helper()
	r := &teamRig{newPlanRig(t), map[domain.ID]map[string]string{}, map[domain.ID]bool{"routing-scope": true, "team": true, "squad": true}}
	r.options.Secrets = func(_ context.Context, state runtime.AttemptState) (map[string]string, error) {
		if !r.scopes[state.ScopeID] {
			return nil, errors.New("denied")
		}
		if s := r.own[state.ScopeID]; s != nil {
			return s, nil
		}
		return r.secrets, nil
	}
	r.restart()
	r.read(func(tx storage.Tx) error {
		top, err := tx.Scope("routing-scope")
		if err != nil {
			return err
		}
		if !stored {
			top.Bindings = nil
		}
		if err = tx.PutScope(domain.Scope{ID: "team", Name: "Team", ParentID: "routing-scope", Bindings: top.Bindings}, 0); err != nil {
			return err
		}
		return tx.PutScope(domain.Scope{ID: "squad", Name: "Squad", ParentID: "team", Bindings: top.Bindings}, 0)
	})
	// A reading for each of two credentials.
	r.secrets["plan"] = "team-token"
	r.turn("fixture", "team-token", r.used(9, 0))
	r.secrets["plan"] = "plan-token-1"
	r.turn("fixture", "plan-token-1", r.used(62, 0))
	r.s.RecheckLimitsNow()
	return r
}

func (r *teamRig) forget(want int) {
	r.t.Helper()
	if n, err := r.s.ForgetPlanUsage(context.Background()); n != want || err != nil {
		r.t.Fatalf("forgot %d (%v), want %d", n, err, want)
	}
}

func eitherWayStored(t *testing.T, test func(*testing.T, *teamRig)) {
	for _, stored := range []bool{true, false} {
		t.Run(fmt.Sprint("stored=", stored), func(t *testing.T) { test(t, newTeamRig(t, stored)) })
	}
}

// A scope that inherits a binding may resolve its secret to another credential,
// whose account is then shown too, and kept. While they are on one account the
// binding is listed once, under the scope it comes from.
func TestPlanUsageOfAnInheritedBinding(t *testing.T) {
	eitherWayStored(t, func(t *testing.T, r *teamRig) {
		r.want("all on one account", onPlan+"seven_day=62 0s")

		team := map[string]string{"plan": "team-token", "key": "api-key-1"}
		r.own["team"], r.own["squad"] = team, team
		r.s.RecheckLimitsNow()
		r.want("the team on its own", onPlan+"seven_day=62 0s", "plan: team/fixture team/light team/second seven_day=9 0s")
		r.forget(0)
		if n := r.rows(); n != 2 {
			t.Fatalf("%d readings left, want both", n)
		}
		// Someone who isn't shown the team is told of its account by the squad.
		if got, want := r.shown(func(id domain.ID) bool { return id != "team" }), []string{onPlan + "seven_day=62 0s", "plan: squad/fixture squad/light squad/second seven_day=9 0s"}; !slices.Equal(got, want) {
			t.Fatalf("without the team:\n got %q\nwant %q", got, want)
		}

		// The squad isn't where the team is, though it is where the first is.
		delete(r.own, "squad")
		r.s.RecheckLimitsNow()
		r.want("the squad on the first", "plan: routing-scope/fixture routing-scope/light routing-scope/second squad/fixture squad/light squad/second seven_day=62 0s", "plan: team/fixture team/light team/second seven_day=9 0s")
	})
}

// A scope that is disabled or removed keeps its row but starts nothing, so an
// account that only it was on is used by none, and its reading goes.
func TestPlanUsageGoesWithItsScope(t *testing.T) {
	for name, change := range map[string]func(map[domain.ID]bool){
		"disabled": func(scopes map[domain.ID]bool) { scopes["team"], scopes["squad"] = false, false },
		"removed":  func(scopes map[domain.ID]bool) { delete(scopes, "team"); delete(scopes, "squad") },
	} {
		t.Run(name, func(t *testing.T) {
			eitherWayStored(t, func(t *testing.T, r *teamRig) {
				r.own["team"] = map[string]string{"plan": "team-token", "key": "api-key-1"}
				r.own["squad"] = r.own["team"]
				r.s.RecheckLimitsNow()
				r.forget(0)
				change(r.scopes)
				r.read(func(tx storage.Tx) error { return runtime.SyncScopeStatesInTx(tx, r.scopes) })
				r.restart() // as applying a config does
				r.want("without the team", onPlan+"seven_day=62 0s")
				r.forget(1)
			})
		})
	}
}

// A reader is shown the accounts of the scopes they may read, under the names
// those scopes give them, and is told of no other scope.
func TestPlanUsageShowsOnlyTheScopesAReaderSees(t *testing.T) {
	r := newPlanRig(t)
	r.read(func(tx storage.Tx) error {
		// child inherits every binding but second, which it declares itself.
		own := domain.Binding{Name: "second", Executor: "fixture", Config: domain.Payload{Schema: "fixture.config.v1", Data: []byte(`{"secret":"own"}`)}}
		other := domain.Binding{Name: "agent", Executor: "fixture", Config: domain.Payload{Schema: "fixture.config.v1", Data: []byte(`{"secret":"theirs"}`)}}
		if err := tx.PutScope(domain.Scope{ID: "child", Name: "Child", ParentID: "routing-scope", Bindings: []domain.Binding{own}}, 0); err != nil {
			return err
		}
		return tx.PutScope(domain.Scope{ID: "elsewhere", Name: "Elsewhere", Bindings: []domain.Binding{other}}, 0)
	})
	// Another scope's name for the same credential.
	r.secrets["theirs"] = "plan-token-1"
	r.secrets["own"] = "own-token"
	r.turn("fixture", "plan-token-1", r.used(62, 0))
	for _, c := range []struct {
		name string
		sees []domain.ID
		want []string
	}{
		{"nothing", nil, nil},
		{"every scope", []domain.ID{"routing-scope", "child", "elsewhere"}, []string{"theirs: elsewhere/agent routing-scope/fixture routing-scope/light routing-scope/second seven_day=62 0s"}},
		{"one scope", []domain.ID{"routing-scope"}, []string{onPlan + "seven_day=62 0s"}},
		{"the one that inherits it", []domain.ID{"child"}, []string{"plan: child/fixture child/light seven_day=62 0s"}},
		{"another on the same account", []domain.ID{"elsewhere"}, []string{"theirs: elsewhere/agent seven_day=62 0s"}},
	} {
		if got := r.shown(func(id domain.ID) bool { return slices.Contains(c.sees, id) }); !slices.Equal(got, c.want) && len(got)+len(c.want) > 0 {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
	// Someone who sees only a scope on another account is shown none.
	r.secrets["theirs"] = "their-token"
	r.s.RecheckLimitsNow()
	if got := r.shown(func(id domain.ID) bool { return id == "elsewhere" }); len(got) != 0 {
		t.Errorf("shown another scope's account: %q", got)
	}
}
