package bootstrap

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// txTimes records how long write transactions wait for the store's writer
// and hold it: the latest passWindow of each in memory, which the
// transactions check summarises, and every one as an OpenTelemetry
// histogram (open_conduit.storage.transaction.wait and .hold).
type txTimes struct {
	mu    sync.Mutex
	waits window
	holds window
	// total counts every transaction recorded, beyond the window, and
	// notBegun those that never got the writer.
	total, notBegun uint64
	// slow is the latest slowKept transactions that held the writer for
	// slowHold or longer, oldest first.
	slow []slowTx
	wait metric.Float64Histogram
	hold metric.Float64Histogram
	// log hears each of them, and now is the clock; nil is none and real
	// time.
	log *slog.Logger
	now func() time.Time
}

// slowTx is one transaction that held the writer for slowHold or longer.
type slowTx struct {
	at time.Time
	storage.TransactionTiming
}

const (
	// slowHold is how long a transaction holds the writer before it is
	// logged and doctor warns: every other write waits behind it.
	slowHold = time.Second
	// slowKept bounds the slow transactions kept for doctor, slowFor is how
	// long one goes on warning, and slowNamed how many names doctor lists.
	slowKept  = 200
	slowFor   = time.Hour
	slowNamed = 5
)

func (t *txTimes) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// newTxTimes registers the histograms on meter (none when nil).
func newTxTimes(meter metric.Meter) (*txTimes, error) {
	t := &txTimes{}
	if meter == nil {
		return t, nil
	}
	var err error
	if t.wait, err = meter.Float64Histogram("open_conduit.storage.transaction.wait", metric.WithDescription("Time a write transaction waited for the store's writer"), metric.WithUnit("s")); err != nil {
		return nil, err
	}
	if t.hold, err = meter.Float64Histogram("open_conduit.storage.transaction.hold", metric.WithDescription("Time a write transaction held the store's writer, until it committed or rolled back"), metric.WithUnit("s")); err != nil {
		return nil, err
	}
	return t, nil
}

// record takes one transaction's timing.
func (t *txTimes) record(x storage.TransactionTiming) {
	t.mu.Lock()
	t.total++
	t.waits.add(x.Wait)
	// A transaction that never began held nothing: a zero would pull the
	// hold's spread down.
	if x.Began {
		t.holds.add(x.Hold)
	} else {
		t.notBegun++
	}
	slow := x.Began && x.Hold >= slowHold
	if slow {
		if len(t.slow) == slowKept {
			t.slow = slices.Delete(t.slow, 0, 1)
		}
		t.slow = append(t.slow, slowTx{t.clock(), x})
	}
	t.mu.Unlock()
	if slow && t.log != nil {
		t.log.Warn("a write transaction held the database for long; every other write waited", "transaction", x.Name, "held", round(x.Hold), "committing", round(x.Commit), "waited", round(x.Wait), "statements", x.Statements, "rows", x.Rows, "committed", x.Committed)
	}
	if t.wait != nil {
		ctx := context.Background()
		outcome := metric.WithAttributes(attribute.String("open_conduit.outcome", txOutcome(x)))
		t.wait.Record(ctx, x.Wait.Seconds(), outcome)
		if x.Began {
			t.hold.Record(ctx, x.Hold.Seconds(), outcome)
		}
	}
}

// txOutcome is how a write transaction ended, a small fixed set.
func txOutcome(x storage.TransactionTiming) string {
	switch {
	case !x.Began:
		return "not_begun"
	case x.Committed:
		return "committed"
	}
	return "rolled_back"
}

// transactionsCheck summarises the latest write transactions for doctor. It
// warns while any in the last slowFor held the writer for slowHold or
// longer, and names those that held it longest.
func (d *daemon) transactionsCheck(context.Context) runtime.Check {
	check := runtime.Check{Name: "transactions", Status: runtime.CheckOK, Code: "ok"}
	t := d.txTimes
	if t == nil {
		check.Detail = "not timed by this store"
		return check
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	waits := t.waits.sorted()
	if len(waits) == 0 {
		check.Detail = "no transaction yet"
		return check
	}
	check.Detail = fmt.Sprintf("latest %d of %d write transactions", len(waits), t.total)
	if t.notBegun > 0 {
		check.Detail += fmt.Sprintf(", %d since start never got the writer", t.notBegun)
	}
	check.Items = []string{"wait: " + spread(waits)}
	if holds := t.holds.sorted(); len(holds) > 0 {
		check.Items = append(check.Items, "hold: "+spread(holds))
	}
	names, count := t.slowest()
	if count == 0 {
		return check
	}
	check.Status, check.Code = runtime.CheckWarn, "slow_transaction"
	check.Detail += fmt.Sprintf("; %d in the last hour held the writer for %s or longer, and every other write waited", count, slowHold)
	for _, n := range names[:min(len(names), slowNamed)] {
		x := n.longest
		check.Items = append(check.Items, fmt.Sprintf("slow: %s, %d of them, longest %s (%s committing, %d statements, %d rows)", x.Name, n.count, round(x.Hold), round(x.Commit), x.Statements, x.Rows))
	}
	return check
}

// slowName is one name among the slow transactions.
type slowName struct {
	count   int
	longest storage.TransactionTiming
}

// slowest groups the slow transactions of the last slowFor by name, longest
// hold first, and counts them. t.mu is held.
func (t *txTimes) slowest() (names []slowName, count int) {
	since := t.clock().Add(-slowFor)
	by := map[string]*slowName{}
	for _, x := range t.slow {
		if x.at.Before(since) {
			continue
		}
		count++
		n := by[x.Name]
		if n == nil {
			n = &slowName{}
			by[x.Name] = n
		}
		n.count++
		if x.Hold > n.longest.Hold {
			n.longest = x.TransactionTiming
		}
	}
	for _, n := range by {
		names = append(names, *n)
	}
	slices.SortFunc(names, func(a, b slowName) int { return int(b.longest.Hold - a.longest.Hold) })
	return names, count
}
