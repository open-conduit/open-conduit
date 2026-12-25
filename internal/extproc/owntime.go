package extproc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// waitsForStore are the calls an extension makes while it serves a webhook
// or a push that may wait for the host's database.
func waitsForStore(method string) bool {
	switch method {
	case "ingress.deliver", "timer.arm", "work.settle_hold":
		return true
	}
	return storeMethods[method]
}

// errOutOfTime is a call that used up its limit of the extension's own time.
var errOutOfTime = errors.New("the extension gave no answer in time")

// ownTime counts an extension's own time, to bound what it may hold up. It
// stands still while the extension waits for the host's database
// (waitsForStore): when that is slow the extension isn't, and what it was
// serving must not be dropped for it (#1428).
//
// A call doesn't say which other it is part of, so there is one clock for the
// extension, and one call waiting for the database stops it for all. A call
// that hangs is still ended, only later.
type ownTime struct {
	// now and after are the clock; nil is real time.
	now   func() time.Time
	after func(time.Duration, func()) (stop func() bool)

	mu      sync.Mutex
	waiting int
	limits  map[*ownLimit]struct{}
}

// ownLimit is one call's limit: what is left of it, and since when its timer
// has been running.
type ownLimit struct {
	left  time.Duration
	since time.Time
	stop  func() bool
	end   func()
}

func (o *ownTime) clock() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// limit returns ctx ended once the extension has spent d of its own time, and
// how to release it. outOfTime tells that end from ctx's own.
func (o *ownTime) limit(ctx context.Context, d time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	l := &ownLimit{left: d, end: func() { cancel(fmt.Errorf("%w: %s of its own", errOutOfTime, d)) }}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.limits == nil {
		o.limits = map[*ownLimit]struct{}{}
	}
	o.limits[l] = struct{}{}
	if o.waiting <= 0 {
		o.run(l)
	}
	return ctx, func() {
		o.mu.Lock()
		delete(o.limits, l)
		if l.stop != nil {
			l.stop()
		}
		o.mu.Unlock()
		cancel(nil)
	}
}

// outOfTime is err, or why ctx ended when that was its limit (limit).
func outOfTime(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); errors.Is(err, context.Canceled) && errors.Is(cause, errOutOfTime) {
		return cause
	}
	return err
}

// run starts l's timer, and pause stops it. o.mu is held.
func (o *ownTime) run(l *ownLimit) {
	l.since = o.clock()
	if o.after != nil {
		l.stop = o.after(l.left, l.end)
		return
	}
	l.stop = time.AfterFunc(l.left, l.end).Stop
}

func (o *ownTime) pause(l *ownLimit) {
	l.stop()
	l.left = max(l.left-o.clock().Sub(l.since), 0)
}

// wait stops the clock until the returned func is called.
func (o *ownTime) wait() (done func()) {
	o.add(1)
	return func() { o.add(-1) }
}

func (o *ownTime) add(n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	was := o.waiting > 0
	o.waiting += n
	if is := o.waiting > 0; is != was {
		for l := range o.limits {
			if is {
				o.pause(l)
			} else {
				o.run(l)
			}
		}
	}
}

type deliveringKey struct{}

// delivering marks the context of an ingress.deliver, during which the clock
// is stopped.
func delivering(ctx context.Context) context.Context {
	return context.WithValue(ctx, deliveringKey{}, true)
}

// asked is for a call the host makes to the extension. One made to serve its
// ingress.deliver is the extension's own time again until the returned func
// is called.
func (o *ownTime) asked(ctx context.Context) (done func()) {
	if on, _ := ctx.Value(deliveringKey{}).(bool); !on {
		return func() {}
	}
	o.add(-1)
	return func() { o.add(1) }
}
