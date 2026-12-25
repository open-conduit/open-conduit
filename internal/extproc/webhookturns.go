package extproc

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/protocol"
)

const (
	// maxWebhooks is how many webhook requests one extension is given at
	// once. Each holds a request slot of the extension's while the delivery
	// it pushes holds one of the host's (ingress.deliver) and needs another
	// of each: ingress.push, and what that asks the host. With every slot
	// held by a webhook, none of those could be served, so a burst had its
	// own deliveries refused as overloaded (#1361). A quarter leaves room
	// for them, and for the extension's other calls.
	maxWebhooks = protocol.MaxInflight / 4
	// maxHeldWebhooks bounds the bodies of the requests waiting their turn,
	// each counted as at least minHeldWebhook. Anyone can send one: only the
	// extension can tell whether it is signed.
	maxHeldWebhooks = 64 << 20
	minHeldWebhook  = 4 << 10
	// webhookPatience bounds a webhook request, its wait included. Its
	// sender may have hung up long before (GitHub does after 10 s) and may
	// never send it again, so it is served all the same.
	webhookPatience = 2 * time.Minute
)

var errWebhooksFull = errors.New("too many webhook requests are waiting")

// webhookTurns gives an extension's webhook requests their turns, in the
// order they came. The zero value is ready.
type webhookTurns struct {
	mu      sync.Mutex
	serving int
	held    int64
	waiting []*webhookTurn
}

type webhookTurn struct {
	ready chan struct{}
	size  int64
}

// take waits for a turn and returns how to end it. It fails once ctx ends or
// stop is closed, or at once when too much is waiting already.
func (q *webhookTurns) take(ctx context.Context, stop <-chan struct{}, size int64) (end func(), err error) {
	q.mu.Lock()
	if q.serving < maxWebhooks {
		q.serving++
		q.mu.Unlock()
		return q.end, nil
	}
	t := &webhookTurn{ready: make(chan struct{}), size: max(size, minHeldWebhook)}
	if q.held+t.size > maxHeldWebhooks {
		q.mu.Unlock()
		return nil, errWebhooksFull
	}
	q.waiting, q.held = append(q.waiting, t), q.held+t.size
	q.mu.Unlock()
	select {
	case <-t.ready:
		return q.end, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-stop:
		err = ErrStopped
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	i := slices.Index(q.waiting, t)
	if i < 0 {
		return q.end, nil // its turn came as it gave up
	}
	q.waiting, q.held = slices.Delete(q.waiting, i, i+1), q.held-t.size
	return nil, err
}

// end passes the turn to the request that has waited longest.
func (q *webhookTurns) end() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waiting) == 0 {
		q.serving--
		return
	}
	t := q.waiting[0]
	q.waiting, q.held = slices.Delete(q.waiting, 0, 1), q.held-t.size
	close(t.ready)
}
