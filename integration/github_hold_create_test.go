package integration_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/storage"
)

// labelledEntry is the GitHub entry's config with labels.
func labelledEntry(labels string) string {
	return strings.TrimSuffix(ghExtensionConfig(), "}") + `,"labels":` + labels + `}`
}

// dropHoldRoute takes the hold route out of the scope.
func (e *toolsEnv) dropHoldRoute() {
	e.t.Helper()
	if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
		s, err := tx.Scope(ghScope)
		if err != nil {
			return err
		}
		s.Routes = slices.DeleteFunc(slices.Clone(s.Routes), func(r domain.Route) bool { return r.Handler == gh.HoldHandler })
		return tx.PutScope(s, s.Revision)
	}); err != nil {
		e.t.Fatal(err)
	}
}

// An issue an agent opens with until or wait is held, and starts when it is
// due, whatever labels its project requires of the issues it works.
func TestGitHubHeldIssueCarriesTheLabelItsProjectRequires(t *testing.T) {
	for _, c := range []struct {
		name, labels string
		want         []string
	}{
		{"one required", `{"require":["agent"]}`, []string{"agent", "scheduled"}},
		{"any of several", `{"require":["agent","bot"]}`, []string{"agent", "scheduled"}},
		{"the first is a skip label", `{"require":["later","bot"],"skip":["later"]}`, []string{"bot", "scheduled"}},
		// The scheduled label itself satisfies the rule, so nothing is added.
		{"the scheduled label is required", `{"scheduled":"agent-scheduled","require":["agent","agent-scheduled"]}`, []string{"agent-scheduled"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newToolsEnv(t)
			_, w := e.claim("Orchestrate", "", "bug")
			a := e.start(w.ID)
			e.putScope(ghScope, labelledEntry(c.labels))

			pull := e.fake.OpenPull("Groundwork", "", "elsewhere", "s12", ghAlice)
			held := func(request string, input map[string]any) domain.Work {
				t.Helper()
				input["title"], input["body"] = request, "Later."
				out := e.must(a, gh.OpIssueCreate, request, input)
				n := int(out["number"].(float64))
				if got := e.fake.Labels(n); out["held"] == nil || !equal(got, c.want...) {
					t.Fatalf("%s opened with %v: %v", request, got, out)
				}
				e.sync()
				h, ok := e.workFor(gh.IssueKey(n, ""))
				if !ok || h.Kind != gh.WorkKindHeld {
					t.Fatalf("%s is not held: %+v", request, h)
				}
				if why := e.runHold(h.ID); why != "" || e.work(h.ID).State != domain.WorkWaiting {
					t.Fatalf("%s is not parked: %q %v", request, why, e.work(h.ID).State)
				}
				return h
			}
			until := held("until", map[string]any{"until": e.clock.Now().Add(2 * time.Hour).UTC().Format("2006-01-02T15:04Z")})
			wait := held("wait", map[string]any{"wait": []string{"pr:" + itoa(pull) + ":merged"}})

			e.fake.MergePull(pull)
			e.sync()
			if why := e.runHold(wait.ID); !strings.Contains(why, "PR #"+itoa(pull)+" was merged") {
				t.Fatalf("wait released: %q", why)
			}
			if state := e.tick(3*time.Hour, until.ID); state != domain.WorkReady {
				t.Fatalf("until is %v once its time has come", state)
			}
			if why := e.runHold(until.ID); !strings.Contains(why, "that time has come") {
				t.Fatalf("until released: %q", why)
			}
			// What the release starts is the agent.
			for _, id := range []domain.ID{wait.ID, until.ID} {
				next := e.start(id)
				var x domain.Execution
				e.read(func(tx storage.Tx) error { var err error; x, err = tx.Execution(next.Lease.ExecutionID); return err })
				if x.ExecutorBinding != "agent" {
					t.Fatalf("the release started %s", x.ExecutorBinding)
				}
				e.finish(next, nil)
			}
		})
	}
}

// An issue that no hold route would take is refused rather than opened with a
// label that keeps it from ever starting.
func TestGitHubIssueNothingWouldStartIsNotHeld(t *testing.T) {
	for _, c := range []struct {
		name   string
		set    func(*toolsEnv)
		saying string
	}{
		{"no hold route", (*toolsEnv).dropHoldRoute, "it has no github-hold route"},
		{"the scheduled label is a skip label", func(e *toolsEnv) { e.putScope(ghScope, labelledEntry(`{"skip":["scheduled"]}`)) }, "the issue carries the skip label scheduled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newToolsEnv(t)
			_, w := e.claim("Orchestrate", "", "bug")
			a := e.start(w.ID)
			pull := e.fake.OpenPull("Groundwork", "", "elsewhere", "s12", ghAlice)
			c.set(e)
			before := len(e.fake.Issues())
			for _, input := range []map[string]any{{"until": "2030-01-01T00:00Z"}, {"wait": []string{"pr:" + itoa(pull) + ":merged"}}} {
				input["title"], input["body"] = "Later", "Later."
				_, err := e.call(a, gh.OpIssueCreate, "", input)
				refusedSaying(t, err, "hold_unsupported", c.saying, gh.OpWait, "backlog")
			}
			if after := len(e.fake.Issues()); after != before {
				t.Fatalf("%d issues opened", after-before)
			}
			// One that isn't held is opened as before.
			if out := e.must(a, gh.OpIssueCreate, "now", map[string]any{"title": "Now", "body": "Now."}); out["state"] != "posted" {
				t.Fatalf("unheld create: %v", out)
			}
		})
	}
}

// Nor is one held in a repository whose issues the project doesn't read, which
// is where the Work of one of its PRs files.
func TestGitHubIssueInARepositoryWhoseIssuesAreNotReadIsNotHeld(t *testing.T) {
	e := newPullEnv(t)
	pr := e.fake.OpenPull("Steady the header", "", "elsewhere", "sha1", ghAlice)
	e.sync()
	w, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok {
		t.Fatalf("no Work for PR %d", pr)
	}
	e.settings.TrackIssues = false
	a := e.start(w.ID)
	_, err := e.call(a, gh.OpIssueCreate, "", map[string]any{"title": "Later", "body": "Later.", "until": "2030-01-01T00:00Z"})
	refusedSaying(t, err, "hold_unsupported", "doesn't work the issues of "+ghRepo, gh.OpWait, "backlog")
}
