package github_test

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// checksOf observes a PR whose head h1 has the checks ci gives it.
func checksOf(t *testing.T, ci func(f *githubtest.Server)) (typ string, got gh.ChecksPayload) {
	t.Helper()
	f := newFixture(t, "")
	pr := f.fake.OpenPull("Change", "", "feature", "h1", githubtest.User{Login: "alice", Type: "User"})
	ci(f.fake)
	o, ok := f.scan(t)["pr/"+strconv.Itoa(pr)+"/checks"]
	if !ok {
		t.Fatal("no checks observed")
	}
	return o.Event.Type, payload[gh.ChecksPayload](t, o)
}

// job starts a run of a workflow on h1 with one finished job.
func job(f *githubtest.Server, workflow, event, name, conclusion string) int64 {
	run := f.StartRun("h1", workflow, event)
	f.SetJob(run, name, "completed", conclusion)
	f.FinishRun(run, conclusion)
	return run
}

// Only a check's newest run decides whether a PR's checks passed (#1326).
func TestChecksCountOnlyTheNewestRun(t *testing.T) {
	const pull = "pull_request"
	for _, tc := range []struct {
		name   string
		ci     func(f *githubtest.Server)
		typ    string
		failed string
		runs   int
	}{
		{"cancelled, then passed", func(f *githubtest.Server) {
			job(f, "commitlint", pull, "commitlint", "cancelled")
			job(f, "commitlint", pull, "commitlint", "success")
		}, gh.TypeChecksPassed, "", 1},
		{"failed, then passed", func(f *githubtest.Server) {
			job(f, "commitlint", pull, "commitlint", "failure")
			job(f, "commitlint", pull, "commitlint", "success")
		}, gh.TypeChecksPassed, "", 1},
		{"passed, then failed", func(f *githubtest.Server) {
			job(f, "commitlint", pull, "commitlint", "success")
			job(f, "commitlint", pull, "commitlint", "failure")
		}, gh.TypeChecksFailed, "commitlint", 1},
		{"failed, and the newer run still going", func(f *githubtest.Server) {
			job(f, "commitlint", pull, "commitlint", "failure")
			f.SetJob(f.StartRun("h1", "commitlint", pull), "commitlint", "in_progress", "")
		}, gh.TypeChecksPending, "", 1},
		// GitHub makes a job's check run only once the job can start.
		{"cancelled, and the newer run has no check yet", func(f *githubtest.Server) {
			job(f, "commitlint", pull, "commitlint", "cancelled")
			f.StartRun("h1", "commitlint", pull)
		}, gh.TypeChecksPending, "", 1},
		{"failed, and the newer run is between jobs", func(f *githubtest.Server) {
			old := f.StartRun("h1", "ci", pull)
			f.SetJob(old, "build", "completed", "success")
			f.SetJob(old, "test", "completed", "failure")
			f.FinishRun(old, "failure")
			f.SetJob(f.StartRun("h1", "ci", pull), "build", "completed", "success")
		}, gh.TypeChecksPending, "", 2},
		{"failed, and the newer run ended without that check", func(f *githubtest.Server) {
			job(f, "ci", pull, "test (18)", "failure")
			job(f, "ci", pull, "test (20)", "success")
		}, gh.TypeChecksFailed, "test (18)", 2},
		{"an older run finishing last", func(f *githubtest.Server) {
			old := f.StartRun("h1", "ci", pull)
			f.SetJob(old, "test", "in_progress", "")
			job(f, "ci", pull, "test", "success")
			f.SetJob(old, "test", "completed", "failure")
			f.FinishRun(old, "failure")
		}, gh.TypeChecksPassed, "", 1},
		// Its job waits for the jobs it needs, so its check is made last.
		{"an older run's check made after the newer run's", func(f *githubtest.Server) {
			old := f.StartRun("h1", "ci", pull)
			f.SetJob(old, "build", "in_progress", "")
			job(f, "ci", pull, "test", "failure")
			f.SetJob(old, "build", "completed", "success")
			f.SetJob(old, "test", "completed", "success")
			f.FinishRun(old, "success")
		}, gh.TypeChecksFailed, "test", 2},
		// The controls: a name shared by different checks hides nothing.
		{"two workflows with a job of one name", func(f *githubtest.Server) {
			job(f, "api", pull, "test", "failure")
			job(f, "web", pull, "test", "success")
		}, gh.TypeChecksFailed, "test", 2},
		{"one workflow run for a push and for the PR", func(f *githubtest.Server) {
			job(f, "ci", "push", "test", "failure")
			job(f, "ci", pull, "test", "success")
		}, gh.TypeChecksFailed, "test", 2},
		{"workflows that can't be read", func(f *githubtest.Server) {
			job(f, "commitlint", pull, "commitlint", "cancelled")
			job(f, "commitlint", pull, "commitlint", "success")
			f.Answer("/repos/"+repo+"/actions/runs", http.StatusForbidden)
		}, gh.TypeChecksFailed, "commitlint", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typ, got := checksOf(t, tc.ci)
			if typ != tc.typ || strings.Join(got.Failed, ",") != tc.failed || len(got.Runs) != tc.runs {
				t.Fatalf("%s %+v, want %s, failed %q, %d runs", typ, got, tc.typ, tc.failed, tc.runs)
			}
		})
	}
}

// With check runs refused, whole workflow runs stand in for them, and only a
// workflow's newest run counts there too.
func TestWorkflowRunsCountOnlyTheNewest(t *testing.T) {
	typ, got := checksOf(t, func(f *githubtest.Server) {
		job(f, "commitlint", "pull_request", "lint", "cancelled")
		job(f, "commitlint", "pull_request", "lint", "success")
		f.RefuseCheckRuns(true)
	})
	if typ != gh.TypeChecksPassed || len(got.Runs) != 1 {
		t.Fatalf("%s %+v", typ, got)
	}
	typ, got = checksOf(t, func(f *githubtest.Server) {
		job(f, "api", "pull_request", "test", "failure")
		job(f, "web", "pull_request", "test", "success")
		f.RefuseCheckRuns(true)
	})
	if typ != gh.TypeChecksFailed || strings.Join(got.Failed, ",") != "api" {
		t.Fatalf("control: %s %+v", typ, got)
	}
}

// github.checks.log looks for a failed job among the runs github.checks
// counts, so a superseded failure is never offered as one.
func TestHeadJobsAreTheNewestRuns(t *testing.T) {
	f := newFixture(t, "")
	old := f.fake.StartRun("h1", "commitlint", "pull_request")
	job(f.fake, "commitlint", "pull_request", "commitlint", "success")
	f.fake.SetJob(old, "commitlint", "completed", "cancelled") // made last, but older
	f.fake.FinishRun(old, "cancelled")
	job(f.fake, "api", "pull_request", "test", "failure")
	job(f.fake, "web", "pull_request", "test", "success")
	cfg, err := gh.ParseConnection([]byte(`{"api_url":"` + f.fake.URL + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	c, err := gh.NewClient(cfg, func(context.Context, string) (string, error) { return "tok", nil }, gh.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := c.HeadJobs(context.Background(), repo, "h1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, j := range jobs {
		got = append(got, j.Name+" "+j.Conclusion)
	}
	if want := []string{"commitlint success", "test failure", "test success"}; !slices.Equal(got, want) {
		t.Fatalf("jobs %q, want %q", got, want)
	}
}
