package integration_test

import (
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
)

// lateUnlabelled holds an issue until cond, then delivers the version of it
// from before its scheduled label was put on, which the daemon never saw.
func (e *toolsEnv) lateUnlabelled(cond string) (int, domain.Work) {
	e.t.Helper()
	n := e.fake.OpenIssue("Wave 2", "<!-- waitFor: "+cond+" -->", ghAlice)
	late := e.fake.IssuesHook("opened", n)
	e.fake.SetLabels(n, "scheduled")
	e.sync()
	w, ok := e.workFor(gh.IssueKey(n, ""))
	if !ok || w.Kind != gh.WorkKindHeld {
		e.t.Fatalf("not held: %v %+v", ok, w)
	}
	if why := e.runHold(w.ID); why != "" {
		e.t.Fatalf("released before what it waits for: %q", why)
	}
	seen := e.countType(gh.TypeIssueOpen)
	e.hook("issues", "late", late)
	if got := e.countType(gh.TypeIssueOpen); got != seen+1 {
		e.t.Fatalf("the late version was recorded %d times", got-seen)
	}
	return n, w
}

// An older version of a held issue, from before its scheduled label was put
// on, doesn't start it: the issue has the label now (#1505).
func TestGitHubHeldIssueIgnoresALateUnlabelledVersion(t *testing.T) {
	e := newToolsEnv(t)
	dep := e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog")
	_, w := e.lateUnlabelled("issue:" + itoa(dep) + ":closed")
	if why := e.runHold(w.ID); why != "" {
		t.Fatalf("the late version started the issue: %q", why)
	}
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		t.Fatalf("held Work after the late version: %v", got.State)
	}
	e.fake.CloseIssue(dep, "completed")
	e.sync()
	if why := e.runHold(w.ID); !strings.Contains(why, "waiting for #"+itoa(dep)+" to close. That has happened") {
		t.Fatalf("release: %q", why)
	}
}

// A release the daemon hears of before GitHub's API shows it isn't lost: the
// hold asks again a minute later. An older version costs that one more look.
func TestGitHubHeldIssueAsksAgainWhenGitHubStillShowsTheLabel(t *testing.T) {
	e := newToolsEnv(t)
	dep := e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog")
	n, w := e.lateUnlabelled("issue:" + itoa(dep) + ":closed")
	if got := e.tryHold(w.ID); !strings.HasPrefix(got, "held: waiting for #"+itoa(dep)+" to close; the scheduled label was seen off, but GitHub shows it on, so it asks again at ") {
		t.Fatalf("attempt while GitHub shows the label: %q", got)
	}
	// GitHub shows it off only now. The version without it was recorded
	// already, so no Event says so.
	e.fake.SetLabels(n)
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		t.Fatalf("a version already recorded woke the hold: %v", got.State)
	}
	if e.tick(59*time.Second, w.ID) != domain.WorkWaiting || e.tick(2*time.Second, w.ID) != domain.WorkReady {
		t.Fatalf("GitHub isn't asked again after a minute: %v", e.work(w.ID).State)
	}
	if why := e.runHold(w.ID); why != "The scheduled label was taken off this issue, so it starts now." {
		t.Fatalf("release: %q", why)
	}

	n, w = e.lateUnlabelled("issue:" + itoa(dep) + ":closed")
	e.tryHold(w.ID)
	e.tick(2*time.Minute, w.ID)
	if got := e.tryHold(w.ID); got != "held: waiting for #"+itoa(dep)+" to close" {
		t.Fatalf("second look at #%d, which has the label: %q", n, got)
	}
	if e.tick(24*time.Hour, w.ID) != domain.WorkWaiting {
		t.Fatal("GitHub is asked again and again about a label that is on")
	}
}

// Taking the label off starts the issue even when GitHub can't be read as the
// daemon hears of it.
func TestGitHubHeldIssueStartsWhenUnscheduledInAnOutage(t *testing.T) {
	e := newToolsEnv(t)
	dep := e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog")
	n, w := e.heldClaim("Wave 2", "<!-- waitFor: issue:"+itoa(dep)+":closed -->")
	if why := e.runHold(w.ID); why != "" {
		t.Fatalf("released before what it waits for: %q", why)
	}
	e.fake.SetLabels(n)
	e.sync()
	e.fake.FailNext("/repos/"+ghRepo+"/issues/"+itoa(n), 1)
	if got := e.tryHold(w.ID); !strings.Contains(got, "GitHub couldn't be read, so it asks again at ") {
		t.Fatalf("attempt while GitHub fails: %q", got)
	}
	if e.tick(6*time.Minute, w.ID) != domain.WorkReady {
		t.Fatalf("GitHub isn't asked again: %v", e.work(w.ID).State)
	}
	if why := e.runHold(w.ID); why != "The scheduled label was taken off this issue, so it starts now." {
		t.Fatalf("release: %q", why)
	}
}
