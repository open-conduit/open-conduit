package integration_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// missing is where an agent's secrets come from: every run needs the one it
// names, which isn't stored, or none when it is "".
type missing struct{ name string }

func (m *missing) serve(o *runtime.SchedulerOptions) {
	o.Secrets = func(context.Context, runtime.AttemptState) (map[string]string, error) {
		if m.name != "" {
			return nil, &runtime.MissingSecretError{Name: m.name}
		}
		return nil, nil
	}
}

// refusedFor starts work, which must be held for want of a secret.
func refusedFor(t *testing.T, s *runtime.Scheduler, work domain.ID) {
	t.Helper()
	if _, err := s.Start(context.Background(), work); !errors.Is(err, runtime.ErrSecretHeld) {
		t.Fatalf("%s started with no secret: %v", work, err)
	}
}

// storedNow stores the secret and has the scheduler look.
func (m *missing) storedNow(t *testing.T, s *runtime.Scheduler) {
	t.Helper()
	m.name = ""
	s.RecheckLimitsNow()
	if ended, err := s.RecheckLimits(context.Background()); err != nil || len(ended) != 1 {
		t.Fatalf("storing it started %v (%v)", ended, err)
	}
}

const waitsForModelKey = "Waiting for the secret `model-key` to be stored." + gh.WaitingNotice

// An issue, and a PR of its own Work, says once which secret its agent waits
// for: not again after a restart or when the Work is held for it again, but
// for another secret it does. Nothing else about it changes, and the agent runs
// once it is stored (#1823).
func TestGitHubSaysWhichSecretItsAgentWaitsFor(t *testing.T) {
	for name, open := range map[string]func(t *testing.T) (*toolsEnv, func() (int, domain.Work), []string){
		"issue": func(t *testing.T) (*toolsEnv, func() (int, domain.Work), []string) {
			e := newToolsEnv(t)
			return e, func() (int, domain.Work) { return e.claim("Header wobbles", "On mobile.") }, atWork
		},
		"pull request": func(t *testing.T) (*toolsEnv, func() (int, domain.Work), []string) {
			e := newPullEnv(t)
			return e, func() (int, domain.Work) {
				n := e.fake.OpenPull("Fix", "", "fix", "s1", ghAlice)
				e.sync()
				w, ok := e.workFor(gh.PullRequestKey(n))
				if !ok {
					t.Fatal("the PR has no Work")
				}
				return n, w
			}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, claim, labels := open(t)
			m := &missing{name: "model-key"}
			e.limits = m.serve
			e.compose()
			control, err := runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{})
			if err != nil {
				t.Fatal(err)
			}
			e.converge()
			n, w := claim()
			refusedFor(t, e.scheduler, w.ID)
			e.converge()
			e.converge()
			e.shows("held", n, labels, waitsForModelKey)

			if _, err := control.ReleaseWork(context.Background(), w.ID, e.work(w.ID).Revision, "try", "release-1"); err != nil {
				t.Fatal(err)
			}
			refusedFor(t, e.scheduler, w.ID)
			e.converge()
			e.reopen()
			e.compose()
			e.clock.Add(time.Hour)
			e.converge()
			e.shows("held again", n, labels, waitsForModelKey)

			m.name = "deploy-key"
			e.scheduler.RecheckLimitsNow()
			if _, err := e.scheduler.RecheckLimits(context.Background()); err != nil {
				t.Fatal(err)
			}
			e.converge()
			other := "Waiting for the secret `deploy-key` to be stored." + gh.WaitingNotice
			e.shows("held for another", n, labels, waitsForModelKey, other)

			m.storedNow(t, e.scheduler)
			e.finish(e.start(w.ID), nil)
			e.converge()
			e.shows("once stored", n, labels, waitsForModelKey, other)
		})
	}
}

// The comment isn't left where the entry turns failure comments off, for Work
// that an operator holds, or once the Work no longer waits.
func TestGitHubWaitingNoticeIsLeftOut(t *testing.T) {
	e := newToolsEnv(t)
	m := &missing{name: "model-key"}
	e.limits = m.serve
	e.configured(gh.FailureComment{Disabled: true})
	e.converge()
	n, w := e.claim("Header wobbles", "On mobile.")
	refusedFor(t, e.scheduler, w.ID)
	e.converge()
	e.shows("with comments off", n, atWork)

	e = newToolsEnv(t)
	e.limits = m.serve
	e.compose()
	e.converge()
	n, w = e.claim("Header wobbles", "On mobile.")
	refusedFor(t, e.scheduler, w.ID)
	control, err := runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := control.HoldWork(context.Background(), w.ID, e.work(w.ID).Revision, "not now", "hold-1"); err != nil {
		t.Fatal(err)
	}
	e.converge()
	e.shows("with an operator's hold", n, atWork)

	n, w = e.claim("Footer wobbles", "On mobile.")
	refusedFor(t, e.scheduler, w.ID)
	e.fake.RefuseNext("/repos/"+ghRepo+"/issues/"+itoa(n)+"/comments", http.StatusForbidden, "Resource not accessible by integration")
	if res := e.converge(); !slices.Contains(res.Codes, "comment:http_403") {
		t.Fatalf("the refusal went unreported: %+v", res)
	}
	m.storedNow(t, e.scheduler)
	e.clock.Add(48 * time.Hour)
	if res := e.converge(); len(res.Codes) != 0 {
		t.Fatalf("the dropped comment is still tried: %+v", res)
	}
	e.shows("once it no longer waits", n, atWork)
}

// A Linear or Jira issue says it too, once.
func TestTrackerSaysWhichSecretItsAgentWaitsFor(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newFailing(t, make)
			m := &missing{name: "model-key"}
			e.secrets = m
			e.compose()
			e.converge()
			key := e.f.key1
			w := e.claim(key)
			says := "Waiting for the secret `model-key` to be stored." + tracker.WaitingNotice
			if name == "jira" { // whose markup writes code its own way
				says = strings.ReplaceAll(strings.Replace(says, "`", "{{", 1), "`", "}}")
			}
			refusedFor(t, e.scheduler, w.ID)
			e.converge()
			e.shows("held", key, atWork, "In Progress", says)
			e.restart()
			e.clock.Add(time.Hour)
			e.converge()
			e.shows("after a restart", key, atWork, "In Progress", says)
			m.storedNow(t, e.scheduler)
			e.fails(w.ID, 0, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff}})
			e.converge()
			e.shows("once stored", key, atWork, "In Progress", says)
		})
	}
}
