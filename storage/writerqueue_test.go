package storage

import (
	"context"
	"testing"
	"time"
)

func turnCame(t *WriterTurn) bool {
	select {
	case <-t.Ready():
		return true
	default:
		return false
	}
}

// TestBackgroundGoesLastUntilItHasWaited: writers go in the order they ask,
// background ones after the rest, but one that has waited writerPatience goes next.
func TestBackgroundGoesLastUntilItHasWaited(t *testing.T) {
	ctx, back := context.Background(), WithBackground(context.Background())
	now := time.Unix(1, 0)
	q := &WriterQueue{now: func() time.Time { return now }}
	holder := q.Ask(ctx)
	if !turnCame(holder) {
		t.Fatal("the first writer waits")
	}
	sweep, archive, first, second := q.Ask(back), q.Ask(back), q.Ask(ctx), q.Ask(ctx)
	holder.End()
	holder.End()
	if !turnCame(first) || turnCame(second) || turnCame(sweep) {
		t.Fatal("the first foreground writer should go next, alone")
	}
	now = now.Add(writerPatience)
	first.End()
	if !turnCame(sweep) || turnCame(second) {
		t.Fatal("background work that has waited its writerPatience should go next")
	}
	archive.End() // It gives up its place.
	sweep.End()
	if !turnCame(second) || turnCame(archive) {
		t.Fatal("the second foreground writer should go next")
	}
	second.End()
	if n := q.Waiting(); n != 0 {
		t.Fatalf("%d left waiting", n)
	}
	if last := q.Ask(back); !turnCame(last) {
		t.Fatal("background work waits with nobody ahead of it")
	}
}
