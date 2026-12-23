package bootstrap

import (
	"context"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// An idle daemon's passes would each read storage to find nothing: on a
// shared PostgreSQL server that is about fifteen transactions a second per
// installation. The loop keeps its pace, but the phases that read storage
// (route, poll, settle, admission, start, controls, subscriptions and ingress) run
// only when there may be something for them. The gate decides that from the
// same account a stop while quiescent relies on (quiescence, duties.go):
//
//   - The last account found the daemon quiescent: nothing in flight, so a
//     daemon could stop now and lose nothing until its first obligation.
//   - Nothing has committed to the state since that account began reading
//     (storage.CommitNotifier). Every change that could give the loop work
//     (an Event accepted, a result landing, a hold released, config applied)
//     is a commit, and while this process holds the state it is the only
//     writer, so its store sees every one.
//   - No obligation in that account (a Timer, which a Wait's timeout is, or
//     an ingress source's next read) has come due.
//   - Nothing in this process asked for a pass (poke): a worker finished, an
//     attempt ended, a generation was activated.
//
// While all of those hold, a pass would find what the account found, so the
// storage phases are skipped. The other phases (packages, endpoints,
// retention, backup) run every pass on clocks this process keeps, and read
// storage only when theirs come due. A store that can't say when it changed
// leaves the gate open, so every pass reads storage as before.

// idleRecheck is how many passes a daemon that wasn't quiescent makes before
// it asks again. Asking costs a read of its own, which a busy daemon would
// otherwise pay on every pass; an idle one finds out within this many.
const idleRecheck = 10

// idleGate is the loop's account of whether its next pass needs storage. It
// is the loop's own: only the loop's goroutine reads or writes it.
type idleGate struct {
	// commits is the store's commit count, or nil when it has none: then
	// the gate is always open.
	commits storage.CommitNotifier
	// quiet is whether the latest account found the daemon quiescent.
	quiet bool
	// seen is the commit count read before that account began.
	seen uint64
	// until is that account's first obligation; zero when it had none.
	until time.Time
	// since counts the passes since the latest account, and accounted is
	// whether there has been one.
	since     int
	accounted bool
}

// open reports whether this pass runs the storage phases. nudged is whether a
// poke woke it.
func (g *idleGate) open(now time.Time, nudged bool) bool {
	if g.commits == nil || !g.quiet || nudged {
		return true
	}
	if count, _ := g.commits.Commits(); count != g.seen {
		return true
	}
	//duty:host_loop
	return !g.until.IsZero() && !now.Before(g.until)
}

// settle takes a new account after a pass that ran the storage phases: at
// once when the last one was quiet (the pass was for a change or a due
// time), every idleRecheck passes otherwise. A failed account leaves the gate
// open.
func (g *idleGate) settle(ctx context.Context, account func(context.Context) (quiet bool, until time.Time, err error)) {
	if g.commits == nil {
		return
	}
	g.since++
	if g.accounted && !g.quiet && g.since < idleRecheck {
		return
	}
	g.since, g.accounted = 0, true
	// Read first: a commit while the account reads counts as a change.
	count, _ := g.commits.Commits()
	quiet, until, err := account(ctx)
	if err != nil {
		g.quiet = false
		return
	}
	g.quiet, g.seen, g.until = quiet, count, until
}

// idleAccount is the gate's account: GET /quiescence's.
func (d *daemon) idleAccount(ctx context.Context) (bool, time.Time, error) {
	q, err := d.quiescence(ctx)
	if err != nil {
		return false, time.Time{}, err
	}
	if !q.Quiescent {
		return false, time.Time{}, nil
	}
	var until time.Time
	if q.Until != nil {
		until = *q.Until
	}
	return true, until, nil
}

// commitCount is the store's commit count, and whether it has one.
func (d *daemon) commitCount() (uint64, bool) {
	if d.idle.commits == nil {
		return 0, false
	}
	n, _ := d.idle.commits.Commits()
	return n, true
}
