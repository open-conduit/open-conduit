package integration_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	gh "github.com/open-conduit/open-conduit/extensions/github"
)

// reruns are the requests to run jobs again that GitHub was sent.
func (e *toolsEnv) reruns() (paths []string) {
	for _, w := range e.fake.Writes() {
		if strings.Contains(w.Path, "/rerun") {
			paths = append(paths, strings.TrimPrefix(w.Path, "/repos/"+ghRepo))
		}
	}
	return paths
}

// An agent runs its PR's failed jobs again on the same commit, and hears how
// they end: that they failed again as well as that they passed. A retried call
// starts nothing more (#1449).
func TestGitHubChecksRerun(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Flaky CI", "", "bug")
	pr := e.fake.OpenPull("Change", "", "agent/issue-"+itoa(n), "h1", ghAlice)
	for name, conclusion := range map[string]string{"build": "success", "lint": "failure", "unit": "failure", "deploy": "failure"} {
		e.fake.SetCheck("h1", name, "completed", conclusion)
	}
	ci, _ := e.fake.GroupRun("h1", "build", "lint", "unit")
	cd, _ := e.fake.GroupRun("h1", "deploy")
	e.sync()
	a := e.start(w.ID)
	out := e.must(a, gh.OpChecksRerun, "", map[string]any{})
	if out["state"] != "rerunning" || out["pr"] != float64(pr) || out["sha"] != "h1" || len(out["runs"].([]any)) != 2 {
		t.Fatalf("rerun: %v", out)
	}
	for _, r := range out["runs"].([]any) {
		if r := r.(map[string]any); r["attempt"] != float64(2) {
			t.Fatalf("run: %v, want attempt 2", r)
		}
	}
	got := e.reruns()
	slices.Sort(got)
	want := []string{fmt.Sprintf("/actions/runs/%d/rerun-failed-jobs", ci), fmt.Sprintf("/actions/runs/%d/rerun-failed-jobs", cd)}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("GitHub was asked %v, want %v", got, want)
	}
	for _, in := range []map[string]any{{}, {"check": "unit"}} {
		if out := e.must(a, gh.OpChecksRerun, "", in); out["state"] != "rerunning" || !strings.Contains(fmt.Sprint(out["note"]), "already running again") {
			t.Fatalf("retry with %v: %v", in, out)
		}
	}
	if n := len(e.reruns()); n != 2 {
		t.Fatalf("a retry started more: %d requests", n)
	}
	if out := e.must(a, gh.OpChecks, "", map[string]any{}); out["state"] != "pending" {
		t.Fatalf("checks while they run again: %v", out["state"])
	}
	e.finish(a, handoff("building"))

	ends := func(conclusion string, want string) {
		t.Helper()
		for _, name := range []string{"lint", "unit", "deploy"} {
			e.fake.SetCheck("h1", name, "completed", conclusion)
		}
		e.sync()
		if q := e.queued(w.ID); len(q) == 0 || q[len(q)-1] != want {
			t.Fatalf("after the jobs ended in %s: queued %v, want %s", conclusion, q, want)
		}
	}
	ends("failure", gh.TypeChecksFailed)
	a = e.start(w.ID)
	out = e.must(a, gh.OpChecksRerun, "", map[string]any{"check": "unit"})
	if r := out["runs"].([]any)[0].(map[string]any); r["attempt"] != float64(3) || fmt.Sprint(r["checks"]) != "[unit]" {
		t.Fatalf("one job again: %v", out)
	}
	if got := e.reruns(); len(got) != 3 || !strings.HasPrefix(got[2], "/actions/jobs/") {
		t.Fatalf("one job again: GitHub was asked %v", got)
	}
	e.finish(a, handoff("building"))
	ends("success", gh.TypeChecksPassed)
	if e.fake.Pull(pr).HeadSHA != "h1" {
		t.Fatal("the head moved")
	}
}

// Only the failed jobs of the Work's own open PR run again.
func TestGitHubChecksRerunIsForTheWorksOwnFailures(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Flaky CI", "", "bug")
	branch := "agent/issue-" + itoa(n)
	pr := e.fake.OpenPull("Change", "", branch, "h1", ghAlice)
	e.fake.SetCheck("h1", "build", "completed", "success")
	e.fake.SetCheck("h1", "slow", "in_progress", "")
	other := e.fake.OpenPull("Another's", "Closes #"+itoa(n), "feature", "o1", ghBob)
	e.fake.SetCheck("o1", "unit", "completed", "failure")
	a := e.start(w.ID)
	refuses := func(code string, in map[string]any, says ...string) {
		t.Helper()
		_, err := e.call(a, gh.OpChecksRerun, "", in)
		refusedSaying(t, err, code, says...)
	}
	refuses("not_own_pull_request", map[string]any{"number": other})
	refuses("no_failed_job", map[string]any{"number": pr})
	refuses("not_failed", map[string]any{"number": pr, "check": "build"}, "concluded success")
	refuses("job_running", map[string]any{"number": pr, "check": "slow"}, "still in_progress")
	refuses("not_found", map[string]any{"number": pr, "check": "nope"})

	// Work without an issue has only the PRs it opened.
	thread := e.start(e.request("thread-rerun").ID)
	_, err := e.call(thread, gh.OpChecksRerun, "", map[string]any{"number": other})
	refused(t, err, "not_own_pull_request")
	_, err = e.call(thread, gh.OpChecksRerun, "", map[string]any{})
	refused(t, err, "missing_field")
	opened := int(e.must(thread, gh.OpPRCreate, "", map[string]any{"title": "Fix", "body": "Fixes it.", "head": "fix-header"})["number"].(float64))
	e.route()
	e.fake.SetCheck(e.fake.Pull(opened).HeadSHA, "unit", "completed", "failure")
	if len(e.reruns()) != 0 {
		t.Fatalf("a refused call asked GitHub: %v", e.reruns())
	}
	if out := e.must(thread, gh.OpChecksRerun, "", map[string]any{"number": opened}); out["state"] != "rerunning" || len(e.reruns()) != 1 {
		t.Fatalf("the PR it opened: %v", out)
	}

	e.fake.SetCheck("h1", "slow", "completed", "failure")
	e.fake.CloseIssue(pr, "")
	refuses("pull_request_closed", map[string]any{"number": pr})
}

// GitHub's refusal is passed on: the permission when that is what is missing,
// else its own reason. A dry run starts nothing, and a lost answer starts the
// jobs once.
func TestGitHubChecksRerunRefusedAndDry(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Flaky CI", "", "bug")
	e.fake.OpenPull("Change", "", "agent/issue-"+itoa(n), "h1", ghAlice)
	e.fake.SetCheck("h1", "unit", "completed", "failure")
	run, _ := e.fake.GroupRun("h1", "unit")
	path := fmt.Sprintf("/repos/%s/actions/runs/%d/rerun-failed-jobs", ghRepo, run)
	a := e.start(w.ID)
	dry := func(on bool) {
		e.mu.Lock()
		e.settings.Projection.DryRun = on
		e.mu.Unlock()
	}
	dry(true)
	if out := e.must(a, gh.OpChecksRerun, "", map[string]any{}); out["state"] != "dry_run" || out["note"] != "dry run: would run unit again" || len(e.reruns()) != 0 {
		t.Fatalf("dry run: %v, GitHub was asked %v", out, e.reruns())
	}
	dry(false)

	e.fake.RefuseNext(path, 403, "Resource not accessible by integration")
	_, err := e.call(a, gh.OpChecksRerun, "", map[string]any{})
	refusedSaying(t, err, "github_forbidden", "Actions write")
	const old = "Unable to retry this workflow run because it was created over a month ago"
	e.fake.RefuseNext(path, 403, old)
	_, err = e.call(a, gh.OpChecksRerun, "", map[string]any{})
	refusedSaying(t, err, "rerun_refused", "unit", old)
	if strings.Contains(err.Error(), "Actions write") {
		t.Fatalf("a run GitHub won't run again was taken for a missing permission: %v", err)
	}

	// Where GitHub runs one run's jobs again and not another's, the answer
	// says which.
	e.fake.SetCheck("h1", "deploy", "completed", "failure")
	e.fake.RefuseNext(path, 403, old)
	out := e.must(a, gh.OpChecksRerun, "", map[string]any{})
	if runs := out["runs"].([]any); len(runs) != 1 || fmt.Sprint(runs[0].(map[string]any)["checks"]) != "[deploy]" || !strings.Contains(fmt.Sprint(out["not_started"]), old) {
		t.Fatalf("one of two refused: %v", out)
	}
	e.fake.SetCheck("h1", "deploy", "completed", "success")

	e.fake.LoseNextResponse(path, 1)
	before := len(e.reruns())
	if _, err := e.call(a, gh.OpChecksRerun, "", map[string]any{}); err == nil {
		t.Fatal("a lost answer read as started")
	}
	if out := e.must(a, gh.OpChecksRerun, "", map[string]any{}); out["state"] != "rerunning" || len(e.reruns()) != before+1 {
		t.Fatalf("retry after a lost answer: %v, %v", out, e.reruns())
	}

	// Without even the read, it names the permission that covers both.
	e.fake.RefuseCheckRuns(false)
	_, err = e.call(a, gh.OpChecksRerun, "", map[string]any{})
	refusedSaying(t, err, "github_forbidden", "Actions write")
}
