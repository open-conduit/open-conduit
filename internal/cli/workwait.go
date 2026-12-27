package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
)

// The exit codes `work wait` and `work create --wait` end with, so a CI
// step passes or fails with the Work it ran and can branch on why without
// parsing output. They are a contract: a code is never renumbered, and a
// new one only ever takes an unused number. Open Conduit Cloud's CI client
// uses the same table.
const (
	exitCompleted   = 0  // the Work completed, or its latest run did with nothing queued (or handed back, with --accept-handoff)
	exitFailed      = 1  // the Work failed, or its latest run failed or was stopped and nothing is left to start another
	exitCancelled   = 2  // the Work was cancelled
	exitTimedOut    = 3  // --timeout passed first
	exitHandedBack  = 4  // the latest run handed back and the Work has no unread input
	exitInvalid     = 5  // the daemon refused the request or config as invalid
	exitConflict    = 6  // a conflict: a stale revision, a reused idempotency key
	exitUnavailable = 7  // no daemon reachable, or it stayed unavailable
	exitRefused     = 8  // the credential was missing or refused
	exitNotFound    = 9  // no such Work
	exitError       = 10 // any other error
	exitUsage       = 64 // the command line was wrong
)

// WaitInterval is how often `work wait` asks for the Work's state.
var WaitInterval = 2 * time.Second

// waitUnavailableGrace is how long `work wait` rides out a daemon it can't
// reach (a restart, an upgrade) before it ends with exitUnavailable.
const waitUnavailableGrace = 2 * time.Minute

// waitOptions are the flags `work wait` and `work create --wait` share.
type waitOptions struct {
	timeout                               *string
	cancelOnTimeout, acceptHandoff, fails *bool
	limit                                 time.Duration
}

func addWaitFlags(f *flags) *waitOptions {
	w := &waitOptions{timeout: f.fs.String("timeout", "", "")}
	w.cancelOnTimeout = f.fs.Bool("cancel-on-timeout", false, "")
	w.acceptHandoff = f.fs.Bool("accept-handoff", false, "")
	w.fails = f.fs.Bool("fail-fast", false, "")
	return w
}

// check parses --timeout; it returns a usage message, or "".
func (w *waitOptions) check() string {
	if *w.timeout != "" {
		d, err := time.ParseDuration(*w.timeout)
		if err != nil || d <= 0 {
			return "--timeout takes a positive duration, such as 30m"
		}
		w.limit = d
	}
	if *w.cancelOnTimeout && w.limit == 0 {
		return "--cancel-on-timeout needs --timeout"
	}
	return ""
}

// waitResult is what `work wait` prints on stdout when it ends: how the
// wait ended, the Work and its latest run.
type waitResult struct {
	Result    string      `json:"result"`
	Work      client.Work `json:"work"`
	LatestRun *client.Run `json:"latest_run,omitempty"`
	// Cancelled says --cancel-on-timeout cancelled the Work.
	Cancelled bool `json:"cancelled,omitempty"`
}

func (o *operator) now() time.Time {
	if o.env.Now != nil {
		return o.env.Now()
	}
	return time.Now()
}

func (o *operator) sleep(d time.Duration) {
	if o.env.Sleep != nil {
		o.env.Sleep(d)
		return
	}
	time.Sleep(d)
}

// workWait is `work wait ID`.
func (o *operator) workWait(args []string) int {
	f := newFlags("wait")
	w := addWaitFlags(f)
	pos, err := f.parse(args)
	if err != nil || len(pos) != 1 {
		return o.waitUsage("expected work wait ID [--timeout D] [--cancel-on-timeout] [--accept-handoff] [--fail-fast]")
	}
	if msg := w.check(); msg != "" {
		return o.waitUsage(msg)
	}
	start := o.now()
	c, _, err := o.client()
	if err != nil {
		return o.waitFailed(clientError(err))
	}
	return o.waitFor(c, pos[0], w, start)
}

// workCreateWait is `work create … --wait`: create the Work, then wait for
// it as `work wait` does. --timeout counts from the start, creation
// included.
func (o *operator) workCreateWait(c *client.Client, r client.WorkRequest, key string, w *waitOptions, start time.Time) int {
	var deadline time.Time
	if w.limit > 0 {
		deadline = start.Add(w.limit)
	}
	cx, cancel := o.waitCtx(deadline)
	created, err := c.CreateWork(cx, r, key)
	cancel()
	if err != nil && !deadline.IsZero() && errors.Is(err, context.DeadlineExceeded) {
		// Whether the Work was made is unknown: the same key finds it.
		fmt.Fprintf(o.errOut, "open-conduit: timed out after %s creating the Work\n", w.limit)
		return exitTimedOut
	}
	if err != nil {
		return o.waitFailed(err)
	}
	return o.waitFor(c, created.Work.ID, w, start)
}

func (o *operator) waitUsage(msg string) int {
	fmt.Fprintf(o.errOut, "open-conduit: %s; use --help\n", msg)
	return exitUsage
}

// waitFor polls the Work until how it ended is known, --timeout passes or
// the daemon can't be reached for waitUnavailableGrace.
func (o *operator) waitFor(c *client.Client, id string, w *waitOptions, start time.Time) int {
	var deadline time.Time
	if w.limit > 0 {
		deadline = start.Add(w.limit)
	}
	var down time.Time
	var last waitResult
	said := ""
	for {
		work, run, err := o.latest(c, id, deadline)
		now := o.now()
		switch {
		case err == nil:
			down = time.Time{}
			last = waitResult{Work: work, LatestRun: run}
			if result, code, done := waitVerdict(work, run, *w.acceptHandoff, *w.fails); done {
				last.Result = result
				o.printResult(last)
				return code
			}
			// This wait may be a long one, and only somebody storing the
			// secret ends it.
			if h := work.Hold; h != nil && h.Kind == client.HoldSecret && h.Reason != said {
				said = h.Reason
				fmt.Fprintf(o.errOut, "open-conduit: %s is held. %s\n", id, runview.Printable(said))
			}
		case waitExit(err) != exitUnavailable:
			return o.waitFailed(err)
		default:
			if down.IsZero() {
				down = now
			}
			if now.Sub(down) >= waitUnavailableGrace {
				return o.waitFailed(err)
			}
		}
		if !deadline.IsZero() && !now.Before(deadline) {
			return o.timedOut(c, id, w, last)
		}
		pause := WaitInterval
		if !deadline.IsZero() {
			pause = min(pause, deadline.Sub(now))
		}
		o.sleep(pause)
	}
}

// timedOut ends a wait --timeout cut off: it cancels the Work with
// --cancel-on-timeout, and exits exitTimedOut either way.
func (o *operator) timedOut(c *client.Client, id string, w *waitOptions, last waitResult) int {
	last.Result = "timed_out"
	if *w.cancelOnTimeout {
		key := randomKey()
		_, err := withRevision(c, id, "", workRevision, func(rev string) (any, error) {
			cx, cancel := ctx()
			defer cancel()
			return c.CancelWork(cx, id, rev, "work wait timed out after "+w.limit.String(), key)
		})
		if err != nil {
			fmt.Fprintf(o.errOut, "open-conduit: the wait timed out, and cancelling the Work failed: %s\n", err)
		} else {
			last.Cancelled = true
		}
	}
	if last.Work.ID == "" {
		last.Work.ID = id
	}
	o.printResult(last)
	fmt.Fprintf(o.errOut, "open-conduit: timed out after %s waiting for %s to end\n", w.limit, id)
	return exitTimedOut
}

func (o *operator) printResult(r waitResult) {
	enc := json.NewEncoder(o.out)
	enc.SetIndent("", "  ")
	_ = enc.Encode(r)
}

// waitFailed reports an error that ended a wait and returns its exit code.
func (o *operator) waitFailed(err error) int {
	o.emit(nil, err)
	return waitExit(err)
}

// latest is the Work and its latest run (nil before the first), as they were
// together. Each request ends by the deadline (zero for none) or after 60 s,
// whichever is first, so a hung daemon can't hold the wait past --timeout.
func (o *operator) latest(c *client.Client, id string, deadline time.Time) (client.Work, *client.Run, error) {
	cx, cancel := o.waitCtx(deadline)
	defer cancel()
	work, err := c.Work(cx, id)
	for err == nil {
		// Newest first, so one run is the latest whatever the history's length.
		page, e := c.Runs(cx, url.Values{"work_id": {id}, "sort": {"-created"}, "limit": {"1"}})
		if e != nil || len(page.Items) == 0 {
			return work, nil, e
		}
		if work.State != "ready" {
			return work, &page.Items[0], nil
		}
		// Whether ready Work is idle takes both, and they are two requests. A
		// retry that came due in between would leave neither a retry in the
		// run nor its input in the Work, so the Work has to have stood still.
		var again client.Work
		if again, err = c.Work(cx, id); err == nil && again.Revision == work.Revision && unread(again) == unread(work) {
			return again, &page.Items[0], nil
		}
		work = again
	}
	return work, nil, err
}

// unread is how much input the Work has that no run has read, or -1 when the
// daemon didn't say.
func unread(w client.Work) int {
	if w.Inputs == nil {
		return -1
	}
	return *w.Inputs
}

// waitCtx is a request's context in a wait: ctx's, cut off when what is
// left until deadline (on o's clock) has passed.
func (o *operator) waitCtx(deadline time.Time) (context.Context, context.CancelFunc) {
	cx, cancel := ctx()
	if deadline.IsZero() {
		return cx, cancel
	}
	dcx, dcancel := context.WithTimeout(cx, deadline.Sub(o.now()))
	return dcx, func() { dcancel(); cancel() }
}

// waitVerdict is how the Work has ended, from its state and its latest run,
// or done false while it is still in progress. Work that is still open has
// ended, for a wait, once nothing is left to start another run of it, and how
// its latest run ended is then how the Work did.
//
// The run's retry says so when it is exhausted, or blocked with none due:
// after a failed attempt, or a run an operator cancelled, the Work stays open
// until an operator retries or cancels it, whatever input it has. Otherwise
// the Work says so when it is idle. With failFast, a failed attempt ends the
// wait at once. One a usage limit or an outage stopped goes on by itself once
// that is over, so it is in progress. So is one that never started for want of a
// secret: its input is unread still.
func waitVerdict(w client.Work, last *client.Run, acceptHandoff, failFast bool) (result string, code int, done bool) {
	switch w.State {
	case "completed":
		return "completed", exitCompleted, true
	case "failed":
		return "failed", exitFailed, true
	case "cancelled":
		return "cancelled", exitCancelled, true
	}
	if last == nil || last.CarriesOn() {
		return "", 0, false
	}
	if failFast && last.State == "failed" {
		return "failed", exitFailed, true
	}
	if rt := last.Retry; rt != nil && (rt.Exhausted || rt.Blocked && rt.EligibleAt == "") {
		return "failed", exitFailed, true
	}
	if !idle(w, *last) {
		return "", 0, false
	}
	switch last.State {
	case "handoff":
		if acceptHandoff {
			return "handed_back", exitCompleted, true
		}
		return "handed_back", exitHandedBack, true
	case "completed":
		// Standing Work, such as a scheduled job's, is never completed itself.
		return "completed", exitCompleted, true
	case "failed", "cancelled":
		// A failure of standing Work, which arms no retry, or a turn that was
		// interrupted.
		return "failed", exitFailed, true
	}
	return "", 0, false
}

// idle says whether the Work, whose latest run is last, has nothing to start
// another run until more input arrives: it is ready with none left to read and
// no retry due. When the daemon doesn't say how much input there is, it may have
// some.
func idle(w client.Work, last client.Run) bool {
	return w.State == "ready" && unread(w) == 0 && (last.Retry == nil || last.Retry.EligibleAt == "")
}

// clientError is an error from setting up the client: no daemon is
// unavailable; anything else (an unreadable token file) is the credential.
func clientError(err error) error {
	if _, ok := daemonDown(err); ok {
		return err
	}
	return &credentialError{err}
}

type credentialError struct{ err error }

func (e *credentialError) Error() string { return e.err.Error() }
func (e *credentialError) Unwrap() error { return e.err }

// waitExit is the exit code for an error that ended a wait or the create
// before it.
func waitExit(err error) int {
	var api *client.Error
	var cred *credentialError
	switch {
	case errors.As(err, &cred):
		return exitRefused
	case errors.As(err, &api):
		switch api.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return exitRefused
		case http.StatusNotFound:
			return exitNotFound
		case http.StatusConflict:
			return exitConflict
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			return exitInvalid
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return exitUnavailable
		}
		return exitError
	}
	if _, ok := daemonDown(err); ok || errors.Is(err, client.ErrUnreachable) || errors.Is(err, context.DeadlineExceeded) {
		return exitUnavailable
	}
	return exitError
}
