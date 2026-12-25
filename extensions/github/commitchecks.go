package github

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"
)

// GitHub sends a webhook for each check that finishes, to each entry of the
// repository. When every one of them read the commit's checks again, a busy
// hour of CI spent a token's whole allowance (#1598). So the entries on one
// budget keep between them what they last read of a commit and what webhooks
// have said finished since. While another check is known to be going, the
// commit's checks are pending whatever the finished one's result, and nothing
// is read. A result itself always comes from a read, never from webhooks.

// goingPace is how often a commit whose checks are still going is read again,
// so that a webhook GitHub never sent holds a result back no longer than that
// while others arrive. It isn't while little of the allowance is left.
const goingPace = time.Minute

// readLag is how long GitHub may still list a check as unfinished after the
// webhook that said it finished. What was told longer than that before a read
// is dropped for what the read says, since a check can be run again.
const readLag = 10 * time.Second

// maxCommits bounds the commits remembered. One forgotten is read again.
const maxCommits = 256

// commits are the commits whose checks were lately told of, by budget,
// repository and commit.
type commits struct {
	mu   sync.Mutex
	last map[string]*commitChecks
}

func (c *commits) at(key string) *commitChecks {
	c.mu.Lock()
	defer c.mu.Unlock()
	known, ok := c.last[key]
	if !ok {
		if c.last == nil || len(c.last) >= maxCommits {
			c.last = map[string]*commitChecks{}
		}
		known = &commitChecks{turn: make(chan struct{}, 1), told: map[string]finishedCheck{}}
		c.last[key] = known
	}
	return known
}

// headChecks is one read of a commit: the open PRs whose head it is and, if
// there is one, its checks (Client.checkState).
type headChecks struct {
	// named are the PRs a webhook named, which alone were read; none when
	// GitHub was asked which PRs the commit has.
	named    []int
	pulls    []rawPull
	runs     []rawCheckRun
	statuses []rawStatus
	from     string
	// required are the checks each PR's base requires, read once every check
	// has finished.
	required map[string]RequiredChecks
}

// finished reports whether there are checks and none is still going.
func (h headChecks) finished() bool {
	return len(h.runs)+len(h.statuses) > 0 &&
		!slices.ContainsFunc(h.runs, func(r rawCheckRun) bool { return r.Status != "completed" }) &&
		!slices.ContainsFunc(h.statuses, func(s rawStatus) bool { return s.State == "pending" })
}

// clone is h with runs and statuses of its own, which are sorted in place
// (checksPayload).
func (h headChecks) clone() headChecks {
	h.runs, h.statuses = slices.Clone(h.runs), slices.Clone(h.statuses)
	return h
}

// finishedCheck is the check run, check suite or commit status a webhook says
// finished.
type finishedCheck struct {
	// end is runEnd, suiteEnd or statusEnd, "" when the webhook doesn't say
	// which check it is of.
	end string
	// name is the check's or the status's, "" for a suite.
	name   string
	run    rawCheckRun
	status rawStatus
	at     time.Time
}

func runEnd(id int64) string { return checkEnd("run", id) }

func suiteEnd(id int64) string { return checkEnd("suite", id) }

func statusEnd(context string) string { return "status/" + context }

func checkEnd(kind string, id int64) string {
	if id == 0 {
		return ""
	}
	return kind + "/" + strconv.FormatInt(id, 10)
}

// toldFinished is what the webhook of a check event says finished.
func toldFinished(event string, p webhookPayload) finishedCheck {
	switch {
	case event == "check_run" && p.CheckRun != nil:
		return finishedCheck{end: runEnd(p.CheckRun.ID), name: p.CheckRun.Name, run: p.CheckRun.rawCheckRun}
	case event == "check_suite" && p.CheckSuite != nil:
		return finishedCheck{end: suiteEnd(p.CheckSuite.ID)}
	case event == "status" && p.Context != "":
		return finishedCheck{end: statusEnd(p.Context), name: p.Context, status: rawStatus{Context: p.Context, State: p.State}}
	}
	return finishedCheck{}
}

// commitChecks is what the entries on one budget know of a commit's checks.
// Whoever holds turn may use the rest, and keeps it while reading, so that the
// webhooks that arrive meanwhile are judged by what that read finds.
type commitChecks struct {
	turn chan struct{}
	read time.Time // when the last read began, zero before the first
	last headChecks
	told map[string]finishedCheck // by end
}

// going reports whether a check other than done is known to be unfinished. One
// of done's name doesn't count, since done may be the newer run that replaces
// it (newestCheckRuns).
func (c *commitChecks) going(done finishedCheck) bool {
	if done.end == "" {
		return false
	}
	ended := func(end string) bool { _, ok := c.told[end]; return ok }
	return slices.ContainsFunc(c.last.runs, func(r rawCheckRun) bool {
		if r.Status == "completed" || r.Name == done.name {
			return false
		}
		if r.until != 0 {
			return !ended(suiteEnd(r.until))
		}
		return !ended(runEnd(r.ID)) && !ended(suiteEnd(r.Suite.ID))
	}) || slices.ContainsFunc(c.last.statuses, func(s rawStatus) bool {
		return s.State == "pending" && s.Context != done.name && !ended(statusEnd(s.Context))
	})
}

// soFar is the last read with what webhooks have said since put in, which says
// how far the checks have got and never how they ended.
func (c *commitChecks) soFar() headChecks {
	out := c.last.clone()
	for _, t := range c.told {
		switch {
		case t.status.Context != "":
			if i := slices.IndexFunc(out.statuses, func(s rawStatus) bool { return s.Context == t.name }); i >= 0 {
				out.statuses[i].State = t.status.State
			} else if !t.at.Before(c.read) {
				out.statuses = append(out.statuses, t.status)
			}
		case t.run.ID != 0 && out.from == RunsFromCheckRuns:
			if i := slices.IndexFunc(out.runs, func(r rawCheckRun) bool { return r.ID == t.run.ID && r.until == 0 }); i >= 0 {
				out.runs[i] = t.run
			} else if !t.at.Before(c.read) {
				out.runs = append(out.runs, t.run)
			}
		}
	}
	return out
}

// checksAt is what commit sha's checks say once a webhook has told that done
// finished. settled is false while another is known to be going: found is then
// how far they have got (soFar), and nothing was read. numbers are the PRs the
// webhook names.
func (n *normalizer) checksAt(ctx context.Context, sha string, numbers []int, done finishedCheck) (found headChecks, settled bool, err error) {
	budget, err := n.c.budget(ctx, n.s.Repo)
	if err != nil {
		return headChecks{}, false, err
	}
	c := n.c.tr.budgets.commits.at(budget + " " + n.c.api + " " + n.s.Repo + " " + sha)
	select {
	case c.turn <- struct{}{}:
		defer func() { <-c.turn }()
	case <-ctx.Done():
		return headChecks{}, false, ctx.Err()
	}
	began := n.c.now()
	if done.end != "" {
		done.at = began
		c.told[done.end] = done
	}
	if c.going(done) && (began.Sub(c.read) < goingPace || !n.c.tr.budgets.spareFrom(budget, began).IsZero()) {
		return c.soFar(), false, nil
	}
	if c.read.After(n.received) && (len(c.last.named) == 0 || slices.Equal(c.last.named, numbers)) {
		// Another entry read it since this webhook came.
		n.m.mu.Lock()
		maps.Copy(n.m.required, c.last.required)
		n.m.mu.Unlock()
		return c.last.clone(), true, nil
	}
	if found, err = n.readChecks(ctx, sha, numbers); err != nil {
		return headChecks{}, false, err
	}
	c.read, c.last = began, found
	maps.DeleteFunc(c.told, func(_ string, t finishedCheck) bool { return began.Sub(t.at) > readLag })
	return found.clone(), true, nil
}

// readChecks reads the open PRs whose head is sha, of those numbers names or,
// with none, of all the commit has, and its checks if there is one.
func (n *normalizer) readChecks(ctx context.Context, sha string, numbers []int) (headChecks, error) {
	out := headChecks{named: numbers}
	if len(numbers) == 0 {
		// A status names no PR, and nor does a check whose suite isn't on the
		// PR's own branch: CodeQL's default setup runs on refs/pull/<n>/head,
		// and a fork's PR on the fork's branch. One of those can be the last
		// check to finish, so the commit is asked for its PRs (#1361).
		var err error
		if numbers, err = n.pullsAt(ctx, sha); err != nil {
			return out, err
		}
	}
	for _, number := range numbers {
		pr, err := n.pull(ctx, number)
		if errors.Is(err, errGone) {
			continue
		}
		if err != nil {
			return out, err
		}
		if pr.State == "open" && pr.Head.SHA == sha {
			out.pulls = append(out.pulls, pr)
		}
	}
	if len(out.pulls) == 0 {
		return out, nil
	}
	var err error
	if out.runs, out.statuses, out.from, err = n.c.checkState(ctx, n.s.Repo, sha, n.refused); err != nil {
		return out, err
	}
	if out.from == RunsFromCheckRuns && out.finished() {
		out.required = map[string]RequiredChecks{}
		for _, pr := range out.pulls {
			if out.required[pr.Base.Ref], err = n.requiredChecks(ctx, pr.Base.Ref); err != nil {
				return out, err
			}
		}
	}
	return out, nil
}
