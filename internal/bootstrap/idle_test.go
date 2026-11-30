package bootstrap

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/storage"
)

// passGate is what the loop asks before each pass (idleGate), so a weakened
// one can stand in as a negative control.
type passGate interface {
	open(now time.Time, nudged bool) bool
	settle(ctx context.Context, account func(context.Context) (bool, time.Time, error))
}

// nudgedOnly is a gate that wakes for this process's own pokes and for due
// times, and not for what another writer commits: a loop that wakes only for
// its own work.
type nudgedOnly struct{ idleGate }

func (g *nudgedOnly) open(now time.Time, nudged bool) bool {
	if !g.quiet || nudged {
		return true
	}
	return !g.until.IsZero() && !now.Before(g.until)
}

// commitsOnly is a gate that wakes for commits and pokes, and not when an
// obligation comes due: a loop that waits only for changes.
type commitsOnly struct{ idleGate }

func (g *commitsOnly) open(now time.Time, nudged bool) bool {
	until := g.until
	g.until = time.Time{}
	defer func() { g.until = until }()
	return g.idleGate.open(now, nudged)
}

// gateMisses says what a gate let an idle daemon miss, or "" when it missed
// nothing. Each case starts from a daemon parked on a Wait whose timeout is an
// hour out, which the gate has found quiescent, and asks about the very next
// pass: the bound a pass every PollInterval kept before the gate.
func gateMisses(t *testing.T, gate func(storage.CommitNotifier) passGate) string {
	t.Helper()
	ctx := context.Background()
	idle := func() (*daemon, conformance.RuntimeFixture, passGate) {
		f := quietFixture(t)
		d := quietDaemon(f)
		quietUntilTimeout(t, f, d)
		g := gate(f.Store.(storage.CommitNotifier))
		g.settle(ctx, d.idleAccount)
		if g.open(f.Clock.Now(), false) {
			t.Fatal("an idle daemon's pass still reads storage")
		}
		// Before the timeout, nothing else wakes it.
		f.Clock.Advance(59 * time.Minute)
		if g.open(f.Clock.Now(), false) {
			t.Fatal("an idle daemon's pass read storage before anything was due")
		}
		return d, f, g
	}

	// An Event accepted by a writer other than the loop (the management
	// API, a package task's reconcile, a webhook delivery) is read on the
	// next pass.
	d, f, g := idle()
	if err := acceptThrough(d, f, "event/elsewhere"); err != nil {
		t.Fatal(err)
	}
	if !g.open(f.Clock.Now(), false) {
		return "an Event accepted by another writer waited for something else to wake the loop"
	}

	// The Wait's timeout coming due, with nothing committed, is fired on the
	// next pass.
	_, f, g = idle()
	if !g.open(f.Clock.Now().Add(time.Minute), false) {
		return "a Timer that came due waited for a commit to wake the loop"
	}

	// A poke (an attempt ending, a worker finishing, a generation
	// activated) gets a pass of its own.
	_, f, g = idle()
	if !g.open(f.Clock.Now(), true) {
		return "a poke didn't get a pass"
	}
	return ""
}

// An idle daemon's passes read nothing from storage, and the next pass still
// reads it once there is something for it: an Event another writer accepted,
// a Timer coming due or a poke. Gates that wake only for this process's own
// work, or only for commits, miss what the other way brings.
func TestIdleLoopReadsStorageOnlyWhenSomethingMayBeThere(t *testing.T) {
	if miss := gateMisses(t, func(c storage.CommitNotifier) passGate { return &idleGate{commits: c} }); miss != "" {
		t.Fatal(miss)
	}
	controls := map[string]func(storage.CommitNotifier) passGate{
		"an Event accepted by another writer": func(c storage.CommitNotifier) passGate { return &nudgedOnly{idleGate{commits: c}} },
		"a Timer that came due":               func(c storage.CommitNotifier) passGate { return &commitsOnly{idleGate{commits: c}} },
	}
	for want, gate := range controls {
		if miss := gateMisses(t, gate); !strings.HasPrefix(miss, want) {
			t.Errorf("negative control for %s: got %q", want, miss)
		}
	}
}
