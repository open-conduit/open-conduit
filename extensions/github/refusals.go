package github

import (
	"net/http"
	"sync"
	"time"
)

// refusalRetry is how long a scan takes GitHub's word that this connection
// may not read something before it asks again.
const refusalRetry = 15 * time.Minute

// maxRefusals bounds the refusals one entry remembers.
const maxRefusals = 512

// refusals remembers the reads GitHub refused (403) for want of a permission
// or a plan. A refusal is never answered 304, so a scan that asked each time
// would spend the hourly allowance on hearing it again: twice for each open
// pull request on every pass, for a token that can't read checks. Only scans
// remember; a webhook, a tool or doctor asks afresh, and so do they all with
// a nil refusals.
type refusals struct {
	now func() time.Time

	mu   sync.Mutex
	last map[string]metRefusal
}

type metRefusal struct {
	err   error
	until time.Time
}

func newRefusals(now func() time.Time) *refusals {
	return &refusals{now: now, last: map[string]metRefusal{}}
}

// ask reads, or answers the refusal the same key met lately.
func (r *refusals) ask(key string, read func() error) error {
	if r == nil {
		return read()
	}
	r.mu.Lock()
	last, ok := r.last[key]
	r.mu.Unlock()
	if ok && r.now().Before(last.until) {
		return last.err
	}
	err := read()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !IsStatus(err, http.StatusForbidden) {
		delete(r.last, key)
		return err
	}
	if len(r.last) >= maxRefusals {
		clear(r.last)
	}
	r.last[key] = metRefusal{err: err, until: r.now().Add(refusalRetry)}
	return err
}
