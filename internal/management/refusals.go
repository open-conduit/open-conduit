package management

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// codeThrottled refuses a client whose failed authentications reached
// AuthFailureLimit (429).
const codeThrottled = "too_many_auth_failures"

// RefusalAuditLimit is how many refused credentials the audit ledger records
// per AuthFailureWindow, across every client: ten clients' worth at
// AuthFailureLimit each. The ledger is never deleted and anyone who reaches
// the listener can have a credential refused, so without it a flood from many
// addresses would write AuthFailureLimit records for each of them. With it,
// the ledger takes at most this many a window and one more that counts the
// rest (AuditActionRefusals).
const RefusalAuditLimit = 100

// AuditActionRefusals is the audit Action of the one record that says how
// many credentials were refused past RefusalAuditLimit. Its Detail has their
// count, and since, when the first of them was.
const AuditActionRefusals = "core.auth.refusals"

// RefusalAudit budgets the audit records of refused credentials:
// AuthFailureLimit per AuthFailureWindow for each network client, execution
// socket and the owner's socket, and RefusalAuditLimit across them all. Once
// a window's RefusalAuditLimit is used, it counts every refusal left out,
// throttled ones included, for Record to write as one record.
type RefusalAudit struct {
	now     func() time.Time
	clients *failureLimiter

	mu sync.Mutex
	// since is when the window began, and recorded how many of its
	// refusals have a record of their own.
	since    time.Time
	recorded int
	// more counts the refusals left out and not yet written, the first of
	// them at first. They outlast their window until Record writes them.
	more  uint64
	first time.Time
}

// NewRefusalAudit is a budget timed by now.
func NewRefusalAudit(now func() time.Time) *RefusalAudit {
	return &RefusalAudit{now: now, clients: newFailureLimiter(now)}
}

// Admit reports whether a credential refused for client gets a record of its
// own, and takes it from the budget.
func (a *RefusalAudit) Admit(client string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.full() {
		return false
	}
	if wait, _ := a.clients.fail(client); wait > 0 {
		return false
	}
	a.recorded++
	return true
}

// throttled counts a refusal the listener's throttle answered, which never
// gets a record of its own.
func (a *RefusalAudit) throttled() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.full()
}

// full reports whether the window's budget is used, and counts this refusal
// as left out when it is. The caller holds mu.
func (a *RefusalAudit) full() bool {
	now := a.now()
	if a.ended(now) {
		a.since, a.recorded = now, 0
	}
	if a.recorded < RefusalAuditLimit {
		return false
	}
	if a.more == 0 {
		a.first = now
	}
	a.more++
	return true
}

func (a *RefusalAudit) ended(now time.Time) bool {
	return !now.Before(a.since.Add(AuthFailureWindow))
}

// Record writes the one record that counts the refusals left out, once their
// window has ended, or now when all is set (the daemon is stopping). It
// writes nothing when none were. The record waits for the window's end so
// that it can count them. A failed write keeps the count for the next call.
func (a *RefusalAudit) Record(ctx context.Context, store storage.Store, all bool) error {
	a.mu.Lock()
	now := a.now()
	// Refusals from a window before this one are due whatever this one has.
	due := a.more > 0 && (all || a.ended(now) || a.first.Before(a.since))
	more, first := a.more, a.first
	if due {
		a.more = 0
	}
	a.mu.Unlock()
	if !due {
		return nil
	}
	err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		_, err := tx.AppendAudit(domain.AuditRecord{Action: AuditActionRefusals, Outcome: "unauthenticated", Detail: map[string]string{
			"count": strconv.FormatUint(more, 10), "since": first.UTC().Format(time.RFC3339),
		}})
		return err
	})
	if err != nil {
		a.mu.Lock()
		a.more, a.first = a.more+more, first
		a.mu.Unlock()
	}
	return err
}
