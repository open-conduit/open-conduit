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

// newestRuns keeps the newest run of each check, given runs oldest first. by
// is a run's check and the suite or workflow run it was part of. Two of one
// name in the same one are two jobs, not two runs of one, so both are kept.
func newestRuns[T any](runs []T, by func(T) (checkKey, int64)) []T {
	last := map[checkKey]int64{}
	for _, r := range runs {
		key, part := by(r)
		last[key] = part
	}
	return slices.DeleteFunc(runs, func(r T) bool {
		key, part := by(r)
		return last[key] != part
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

// checkRun is the whole workflow run as one check run, for a connection that
// can't read check runs.
func (r workflowRun) checkRun() rawCheckRun {
	run := rawCheckRun{ID: r.ID, Name: r.Name, Status: r.Status, Conclusion: r.Conclusion, HTMLURL: r.HTMLURL, StartedAt: r.StartedAt}
	if r.Status == "completed" {
		run.CompletedAt = r.UpdatedAt
	}
	return run
}

// newestWorkflowRuns keeps the newest run of each workflow, for each event
// that starts it.
func newestWorkflowRuns(runs []workflowRun) []workflowRun {
	runs = slices.Clone(runs)
	slices.SortFunc(runs, func(a, b workflowRun) int {
		var at, bt time.Time
		if a.StartedAt != nil {
			at = *a.StartedAt
		}
		if b.StartedAt != nil {
			bt = *b.StartedAt
		}
		return cmp.Or(at.Compare(bt), cmp.Compare(a.ID, b.ID))
	})
	return newestRuns(runs, func(r workflowRun) (checkKey, int64) { return r.key(""), r.ID })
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
	slices.SortFunc(runs, func(a, b rawCheckRun) int { return cmp.Compare(a.ID, b.ID) })
	runs = newestRuns(runs, func(r rawCheckRun) (checkKey, int64) {
		if w, ok := suites[r.Suite.ID]; ok {
			return w.key(r.Name), r.Suite.ID
		}
		key := checkKey{app: r.App.ID, name: r.Name}
		if r.App.Slug == actionsApp {
			key.suite = r.Suite.ID
		}
		return key, r.Suite.ID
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
			runs[i] = rawCheckRun{ID: r.ID, Name: r.Name, Status: next.Status, HTMLURL: next.HTMLURL, StartedAt: next.StartedAt, App: r.App, Suite: r.Suite}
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
