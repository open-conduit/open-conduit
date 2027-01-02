package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// OpChecksRerun runs the failed GitHub Actions jobs on the head of the Work's
// own PR again (#1449).
const OpChecksRerun = "github.checks.rerun"

type checksRerunInput struct {
	Number int    `json:"number,omitempty" doc:"the PR whose failed checks to run again, one of this Work's own; defaults to the open PR of this Work's issue, and is required without one"`
	Check  string `json:"check,omitempty" doc:"the one failed check to run again, by its name as github.checks shows it; left out, every GitHub Actions job that failed on the PR's head runs again"`
	Repo   string `json:"repo,omitempty" doc:"the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one"`
}

// rerunRun is a workflow run whose failed jobs GitHub runs again.
type rerunRun struct {
	Run int64 `json:"run"`
	// Attempt is the run's attempt that the jobs run in: 2 the first time.
	Attempt int      `json:"attempt"`
	Checks  []string `json:"checks"`
	job     int64    // the one job asked for, 0 for every failed one
}

// checksRerun runs failed jobs again. It is for the Work's own PR alone,
// whose jobs the Work can already run again by pushing to its branch, so it
// gives an agent no reach it lacks. How often a run may be run again is
// GitHub's to limit, and whether a check that passed the second time is good
// enough to merge is the repository's: neither is decided here, and the
// answer says which attempt this is.
//
// It keeps no record of the call. A job stops being a failed one once it is
// running again, so a retried call finds that and starts nothing.
func (t *Tools) checksRerun(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in checksRerunInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	if err := t.inherit(ctx, b); err != nil {
		return nil, err
	}
	p, err := t.checksPull(ctx, b, src, in.Number, "")
	if err != nil {
		return nil, err
	}
	if !b.ownHead(src, p) || b.number > 0 && !b.ownRepo(src) {
		return nil, refuse("not_own_pull_request", "PR #%d isn't this Work's own, so its checks can't be run again from here", p.Number)
	}
	if state := pullState(p); state != "open" {
		return nil, refuse("pull_request_closed", "PR #%d is %s, so its checks aren't run again", p.Number, state)
	}
	repo, c := src.Settings.Repo, src.Client
	jobs, err := c.HeadJobs(ctx, repo, p.Head.SHA)
	if IsStatus(err, http.StatusForbidden) {
		return nil, refuse("github_forbidden", "this connection can't read GitHub Actions jobs on %s, or run them again: it needs Actions write; ask the owner to grant it to the connection", repo)
	}
	if err != nil {
		return nil, err
	}
	runs, again, err := rerunnable(jobs, strings.TrimSpace(in.Check), fmt.Sprintf("PR #%d's head", p.Number))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"pr": p.Number, "sha": p.Head.SHA, "runs": runs}
	if again {
		out["state"], out["note"] = "rerunning", "these are already running again; nothing more was started"
		return out, nil
	}
	if src.Settings.Projection.DryRun {
		out["state"], out["note"] = "dry_run", "dry run: would run "+joinWords(checksOf(runs))+" again"
		return out, nil
	}
	var started []rerunRun
	var refusals []string
	for _, r := range runs {
		if r.job != 0 {
			err = c.RerunJob(ctx, repo, r.job)
		} else {
			err = c.RerunFailedJobs(ctx, repo, r.Run)
		}
		if err == nil {
			started = append(started, r)
			continue
		}
		err = rerunRefusal(ctx, c, repo, r, err)
		if len(runs) == 1 {
			return nil, err
		}
		refusals = append(refusals, refusal(err).Error())
	}
	if len(started) == 0 {
		return nil, err
	}
	out["state"], out["runs"] = "rerunning", started
	out["note"] = "GitHub runs them again at the same commit, with the jobs that need them; the result arrives as news once every check has finished"
	if len(refusals) > 0 {
		out["not_started"] = refusals
	}
	return out, nil
}

// rerunnable is what to run again among the jobs of where, a PR's head: every
// failed job by its run, or the one check names. again is true when none is
// left to start because they are running again already.
func rerunnable(jobs []ActionsJob, check, where string) (runs []rerunRun, again bool, err error) {
	if check != "" {
		job, err := pickJob(jobs, check, where, "")
		if err != nil {
			return nil, false, err
		}
		switch {
		case job.Status != "completed" && job.RunAttempt > 1:
			return []rerunRun{{Run: job.RunID, Attempt: job.RunAttempt, Checks: []string{job.Name}}}, true, nil
		case job.Status != "completed":
			return nil, false, refuse("job_running", "%q is still %s on %s; only a job that failed is run again", job.Name, job.Status, where)
		case !failedJob(job):
			return nil, false, refuse("not_failed", "%q concluded %s on %s; only a job that failed is run again", job.Name, job.Conclusion, where)
		}
		return []rerunRun{{Run: job.RunID, Attempt: job.RunAttempt + 1, Checks: []string{job.Name}, job: job.ID}}, false, nil
	}
	group := func(next int, want func(ActionsJob) bool) (out []rerunRun) {
		for _, j := range jobs {
			if !want(j) {
				continue
			}
			i := slices.IndexFunc(out, func(r rerunRun) bool { return r.Run == j.RunID })
			if i < 0 {
				i = len(out)
				out = append(out, rerunRun{Run: j.RunID, Attempt: j.RunAttempt + next})
			}
			out[i].Checks = append(out[i].Checks, j.Name)
		}
		return out
	}
	if runs = group(1, failedJob); len(runs) > 0 {
		return runs, false, nil
	}
	if runs = group(0, func(j ActionsJob) bool { return j.Status != "completed" && j.RunAttempt > 1 }); len(runs) > 0 {
		return runs, true, nil
	}
	return nil, false, refuse("no_failed_job", "no GitHub Actions job has failed on %s; a check from another CI is run again there, at the link github.checks gives", where)
}

func checksOf(runs []rerunRun) (names []string) {
	for _, r := range runs {
		names = append(names, r.Checks...)
	}
	return names
}

// rerunRefusal says why GitHub won't run r again. It answers 403 both for a
// permission the connection lacks and for a run it won't run again (one still
// going, too old, or run again too often), and only its message tells them
// apart.
func rerunRefusal(ctx context.Context, c *Client, repo string, r rerunRun, err error) error {
	var se *StatusError
	if !errors.As(err, &se) {
		return err
	}
	said := strings.ToLower(se.Message)
	switch {
	case se.Status == http.StatusForbidden && (said == "" || strings.Contains(said, "resource not accessible")):
		return forbidden(ctx, c, repo, OpChecksRerun, "run GitHub Actions jobs again", err)
	case se.Status == http.StatusForbidden, se.Status == http.StatusConflict, se.Status == http.StatusUnprocessableEntity:
		return refuse("rerun_refused", "GitHub won't run %s again (run %d): %s", joinWords(r.Checks), r.Run, statusMessage(err))
	}
	return err
}
