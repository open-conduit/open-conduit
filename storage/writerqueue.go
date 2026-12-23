package storage

import (
	"context"
	"slices"
	"sync"
	"time"
)

// writerPatience is how long background work waits behind the rest before it
// gets a turn regardless, so a host that never stops writing still tidies up.
const writerPatience = 15 * time.Second

// WriterQueue is for a backend that serialises its writers to keep: it admits
// one writer at a time, in the order they ask, except that background work
// (WithBackground) goes after everything else, until it has waited
// writerPatience. The zero value is ready.
type WriterQueue struct {
	mu   sync.Mutex
	busy bool
	// waiting is the writers queued, in the order they asked.
	waiting []*WriterTurn
	// now is the clock; nil is real time.
	now func() time.Time
}

// WriterTurn is one writer's place in the queue.
type WriterTurn struct {
	q         *WriterQueue
	ready     chan struct{}
	back      bool
	asked     time.Time
	had, over bool
}

func (q *WriterQueue) clock() time.Time {
	if q.now != nil {
		return q.now()
	}
	return time.Now()
}

// Ask joins the queue. The caller waits for Ready and calls End whether or
// not its turn came.
func (q *WriterQueue) Ask(ctx context.Context) *WriterTurn {
	t := &WriterTurn{q: q, ready: make(chan struct{}), back: Background(ctx), asked: q.clock()}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.busy {
		q.waiting = append(q.waiting, t)
		return t
	}
	q.give(t)
	return t
}

// Ready is closed once it is this writer's turn.
func (t *WriterTurn) Ready() <-chan struct{} { return t.ready }

// End gives up the turn, or the place in the queue. Ending it twice is
// nothing.
func (t *WriterTurn) End() {
	q := t.q
	q.mu.Lock()
	defer q.mu.Unlock()
	if t.over {
		return
	}
	t.over = true
	if !t.had {
		q.waiting = slices.DeleteFunc(q.waiting, func(x *WriterTurn) bool { return x == t })
		return
	}
	q.busy = false
	if next := q.next(); next >= 0 {
		t = q.waiting[next]
		q.waiting = slices.Delete(q.waiting, next, next+1)
		q.give(t)
	}
}

// Waiting is how many writers are queued.
func (q *WriterQueue) Waiting() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.waiting)
}

// next is the place of the writer to go next, or -1: the first that isn't
// background work, unless the first background one has waited writerPatience.
func (q *WriterQueue) next() int {
	front, back := -1, -1
	for i, t := range q.waiting {
		if t.back && back < 0 {
			back = i
		}
		if !t.back && front < 0 {
			front = i
		}
	}
	if front < 0 || back >= 0 && q.clock().Sub(q.waiting[back].asked) >= writerPatience {
		return back
	}
	return front
}

// give makes it t's turn. q.mu is held.
func (q *WriterQueue) give(t *WriterTurn) {
	q.busy, t.had = true, true
	close(t.ready)
}
