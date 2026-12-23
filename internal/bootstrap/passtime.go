package bootstrap

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/internal/runtime"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// passWindow is how many of the latest passes the loop check summarises:
// ten minutes at the default one-second poll interval.
const passWindow = 600

// passPhases are the phases of a pass, in the order it runs them.
var passPhases = []string{"route", "poll", "settle", "admission", "start", "controls", "subscriptions", "ingress", "packages", "endpoints", "retention", "backup"}

// passTimes records how long each of the host's passes and its phases take:
// the latest passWindow of each in memory, which the loop check summarises,
// and every one as an OpenTelemetry histogram
// (open_conduit.host.pass.duration, and open_conduit.host.phase.duration by
// phase).
type passTimes struct {
	mu     sync.Mutex
	passes window
	phases map[string]*window
	// slowest is, beside each duration in passes, the phase that took most
	// of that pass, and current the pass running now.
	slowest [passWindow]phaseTime
	current *pass
	// housekeeping is how long the latest retention passes took, off the
	// loop (housekeeping.go).
	housekeeping window
	// total counts every pass recorded, beyond the window, and read those
	// that ran the phases that read storage (idle.go).
	total, read uint64
	pass        metric.Float64Histogram
	phase       metric.Float64Histogram
	since       func(time.Time) time.Duration
	nowFor      func() time.Time
}

// phaseTime is one phase of a pass and how long it took.
type phaseTime struct {
	name string
	took time.Duration
}

// slowPass is how long a pass takes before it holds back starts enough for
// doctor to warn: a slot freed during a pass is filled by the next one.
const slowPass = 5 * time.Second

// offLoop records a retention pass, which runs beside the loop's passes.
func (p *passTimes) offLoop(d time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.housekeeping.add(d)
	p.mu.Unlock()
}

// window is a ring of the latest durations.
type window struct {
	at   int
	full bool
	d    [passWindow]time.Duration
}

func (w *window) add(d time.Duration) {
	w.d[w.at] = d
	w.at++
	if w.at == passWindow {
		w.at, w.full = 0, true
	}
}

func (w *window) sorted() []time.Duration {
	n := w.at
	if w.full {
		n = passWindow
	}
	out := slices.Clone(w.d[:n])
	slices.Sort(out)
	return out
}

// quantile is the q quantile of sorted durations (nearest rank).
func quantile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(q*float64(len(sorted))+0.999999) - 1
	return sorted[max(0, min(i, len(sorted)-1))]
}

// newPassTimes registers the histograms on meter (none when nil).
func newPassTimes(meter metric.Meter) (*passTimes, error) {
	p := &passTimes{phases: map[string]*window{}, since: time.Since, nowFor: time.Now}
	if meter == nil {
		return p, nil
	}
	var err error
	if p.pass, err = meter.Float64Histogram("open_conduit.host.pass.duration", metric.WithDescription("Wall-clock duration of one pass of the host loop"), metric.WithUnit("s")); err != nil {
		return nil, err
	}
	if p.phase, err = meter.Float64Histogram("open_conduit.host.phase.duration", metric.WithDescription("Wall-clock duration of one phase of a host loop pass, by phase"), metric.WithUnit("s")); err != nil {
		return nil, err
	}
	return p, nil
}

// pass times one pass: each phase runs through it, and done records the
// whole.
type pass struct {
	t     *passTimes
	start time.Time
	took  map[string]time.Duration
	// at is the phase running now.
	at string
}

func (p *passTimes) begin() *pass {
	x := &pass{t: p, start: p.nowFor(), took: map[string]time.Duration{}}
	p.mu.Lock()
	p.current = x
	p.mu.Unlock()
	return x
}

// phase runs fn as the named phase of the pass.
func (x *pass) phase(name string, fn func()) {
	start := x.t.nowFor()
	x.t.mu.Lock()
	x.at = name
	x.t.mu.Unlock()
	fn()
	x.took[name] += x.t.since(start)
}

// done records the pass and its phases. read is whether it ran the phases
// that read storage.
func (x *pass) done(ctx context.Context, read bool) {
	whole := x.t.since(x.start)
	p := x.t
	p.mu.Lock()
	p.total++
	if read {
		p.read++
	}
	p.current = nil
	var slowest phaseTime
	for name, d := range x.took {
		if d > slowest.took {
			slowest = phaseTime{name, d}
		}
	}
	p.slowest[p.passes.at] = slowest
	p.passes.add(whole)
	for name, d := range x.took {
		w := p.phases[name]
		if w == nil {
			w = &window{}
			p.phases[name] = w
		}
		w.add(d)
	}
	p.mu.Unlock()
	if p.pass != nil {
		p.pass.Record(ctx, whole.Seconds())
		for name, d := range x.took {
			p.phase.Record(ctx, d.Seconds(), metric.WithAttributes(attribute.String("open_conduit.phase", name)))
		}
	}
}

// loopCheck summarises the latest passes for doctor: the pass's median,
// 95th percentile and longest, and the same for each phase. It warns when a
// pass, the one running now included, took slowPass or longer, and names the
// phase that took most of the longest: no Work starts until a pass ends.
func (d *daemon) loopCheck(context.Context) runtime.Check {
	check := runtime.Check{Name: "loop", Status: runtime.CheckOK, Code: "ok"}
	p := d.passTimes
	if p == nil {
		check.Detail = "no pass yet"
		return check
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	warn := func(format string, args ...any) {
		check.Status, check.Code = runtime.CheckWarn, "slow_pass"
		check.Detail += fmt.Sprintf(format, args...)
	}
	running := func() {
		if x := p.current; x != nil {
			if so := p.since(x.start); so >= slowPass {
				warn("; the pass running now has taken %s so far and is in %s, and no Work starts until it ends", round(so), x.at)
			}
		}
	}
	passes := p.passes.sorted()
	if len(passes) == 0 {
		check.Detail = "no pass yet"
		running()
		return check
	}
	check.Detail = fmt.Sprintf("latest %d of %d passes: %s; %d of the %d read storage", len(passes), p.total, spread(passes), p.read, p.total)
	slow, longest := 0, 0
	for i, d := range p.passes.d[:len(passes)] {
		if d >= slowPass {
			slow++
		}
		if d > p.passes.d[longest] {
			longest = i
		}
	}
	if slow > 0 {
		at := p.slowest[longest]
		warn("; %d took %s or longer, which holds back starts while slots are free: the longest spent %s in %s", slow, slowPass, round(at.took), at.name)
	}
	running()
	for _, name := range passPhases {
		if w := p.phases[name]; w != nil {
			check.Items = append(check.Items, name+": "+spread(w.sorted()))
		}
	}
	if took := p.housekeeping.sorted(); len(took) > 0 {
		check.Items = append(check.Items, "housekeeping, beside the loop: "+spread(took))
	}
	return check
}

func round(d time.Duration) time.Duration {
	switch {
	case d >= time.Second:
		return d.Round(time.Millisecond)
	case d >= time.Millisecond:
		return d.Round(10 * time.Microsecond)
	}
	return d.Round(time.Microsecond)
}

func spread(sorted []time.Duration) string {
	return fmt.Sprintf("median %s, p95 %s, longest %s", round(quantile(sorted, 0.5)), round(quantile(sorted, 0.95)), round(sorted[len(sorted)-1]))
}
