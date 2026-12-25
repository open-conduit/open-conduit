package github

import (
	"cmp"
	"context"
	"slices"
	"time"
)

// A check can run more than once on a commit: a workflow that also runs when
// a PR is edited starts a run each time, and may cancel the one before. Each
// run is a check suite of its own, so GitHub lists every run's checks
// (filter=latest only drops a suite's own earlier attempts). Only a check's
// newest run says where the check stands (#1326).

// actionsApp is the slug of the App that reports GitHub Actions jobs.
const actionsApp = "github-actions"

// checkKey is what makes two runs on one commit runs of the same check. The
// name alone doesn't: two workflows can each have a job called test. Nor does
// adding the workflow, whose push and pull_request runs test different code.
// `gh pr checks` tells checks apart the same way.
type checkKey struct {
	app, workflow int64
	event, name   string
	// suite is set only when an Actions run's workflow isn't known, so the
	// run supersedes nothing and nothing supersedes it: counting a stale
	// failure is safer than hiding a real one.
	suite int64
}

// ranRun is one run of a check: the suite or workflow run it was part of, when
// that started (zero when not known), and the ID that orders two that started
// together.
type ranRun struct {
	key  checkKey
	part int64
	at   time.Time
	id   int64
}

// newestRuns keeps the newest run of each check: the one whose workflow run
// started last. Two of one name in the same part are two jobs, not two runs
// of one, so both are kept.
func newestRuns[T any](runs []T, by func(T) ranRun) []T {
	last := map[checkKey]ranRun{}
	for _, r := range runs {
		x := by(r)
		if have, seen := last[x.key]; !seen || cmp.Or(x.at.Compare(have.at), cmp.Compare(x.id, have.id)) > 0 {
			last[x.key] = x
		}
	}
	return slices.DeleteFunc(slices.Clone(runs), func(r T) bool {
		x := by(r)
		return last[x.key].part != x.part
	})
}

// workflowRun is one run of a GitHub Actions workflow. A re-run keeps its ID
// and its suite, and starts again.
type workflowRun struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	WorkflowID int64      `json:"workflow_id"`
	SuiteID    int64      `json:"check_suite_id"`
	Event      string     `json:"event"`
	Status     string     `json:"status"`
	Conclusion string     `json:"conclusion"`
	HTMLURL    string     `json:"html_url"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"run_started_at"`
	UpdatedAt  *time.Time `json:"updated_at"`
}

// key is the check the job called name is in this run's workflow, or the
// workflow itself without a name.
func (r workflowRun) key(name string) checkKey {
	if r.WorkflowID == 0 {
		return checkKey{suite: r.ID, name: name}
	}
	return checkKey{workflow: r.WorkflowID, event: r.Event, name: name}
}

// job is a job of this workflow run, or its check run, as a run of its check.
// It is as new as the attempt it ran in, whatever its own ID: a job is only made
// once the jobs it needs are done, so an older run's can be made after a newer
// run's. Re-running only some of a run's jobs copies the rest into the new
// attempt under new IDs, and only their start, before the attempt's, tells
// that they are results of an earlier one.
func (r workflowRun) job(name string, started *time.Time) ranRun {
	x := ranRun{key: r.key(name), part: r.ID, at: r.CreatedAt, id: r.ID}
	if r.StartedAt != nil && (started == nil || !started.Before(*r.StartedAt)) {
		x.at = *r.StartedAt
	}
	return x
}

// checkRun is the whole workflow run as one check run, for a connection that
// can't read check runs.
func (r workflowRun) checkRun() rawCheckRun {
	run := rawCheckRun{ID: r.ID, Name: r.Name, Status: r.Status, Conclusion: r.Conclusion, HTMLURL: r.HTMLURL, StartedAt: r.StartedAt, until: r.SuiteID}
	if r.Status == "completed" {
		run.CompletedAt = r.UpdatedAt
	}
	return run
}

// newestWorkflowRuns keeps the newest run of each workflow, for each event
// that starts it.
func newestWorkflowRuns(runs []workflowRun) []workflowRun {
	return newestRuns(runs, func(r workflowRun) ranRun { return r.job("", nil) })
}

// newestCheckRuns keeps the newest run of each check on a commit. A check run
// doesn't name its workflow, so the commit's workflow runs are read as well,
// but only when they could change the answer. A connection that may not read
// them (Actions: read) counts every run of an Actions check.
func (c *Client) newestCheckRuns(ctx context.Context, repo, sha string, runs []rawCheckRun) ([]rawCheckRun, error) {
	suites, newest := map[int64]workflowRun{}, map[checkKey]workflowRun{}
	if workflowsMatter(runs) {
		list, err := c.workflowRuns(ctx, repo, sha)
		if err != nil && !refusedRead(err) {
			return nil, err
		}
		for _, w := range list {
			suites[w.SuiteID] = w
		}
		for _, w := range newestWorkflowRuns(list) {
			newest[w.key("")] = w
		}
	}
	runs = newestRuns(runs, func(r rawCheckRun) ranRun {
		if w, ok := suites[r.Suite.ID]; ok {
			return w.job(r.Name, r.StartedAt)
		}
		key := checkKey{app: r.App.ID, name: r.Name}
		if r.App.Slug == actionsApp {
			key.suite = r.Suite.ID
		}
		return ranRun{key: key, part: r.Suite.ID, id: r.ID}
	})
	// GitHub makes a job's check run only once the job can start, so a newer
	// run of the workflow may not have reached this check yet. Until that
	// run finishes the check is pending, whatever the older run said.
	for i, r := range runs {
		w, ok := suites[r.Suite.ID]
		if !ok {
			continue
		}
		if next := newest[w.key("")]; next.ID != w.ID && next.Status != "completed" {
			runs[i] = rawCheckRun{ID: r.ID, Name: r.Name, Status: next.Status, HTMLURL: next.HTMLURL, StartedAt: next.StartedAt, App: r.App, Suite: r.Suite, until: next.SuiteID}
		}
	}
	return runs, nil
}

// workflowsMatter reports whether knowing which workflow each Actions check
// belongs to could change what a commit's checks say: one failed, so a newer
// run may replace it, or a name is in more than one suite.
func workflowsMatter(runs []rawCheckRun) bool {
	suite := map[string]int64{}
	for _, r := range runs {
		if r.App.Slug != actionsApp {
			continue
		}
		if in, seen := suite[r.Name]; badConclusions[r.Conclusion] || seen && in != r.Suite.ID {
			return true
		}
		suite[r.Name] = r.Suite.ID
	}
	return false
}
