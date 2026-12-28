package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Outbox publishes non-re-derivable writes (comments) exactly once as
// observed through their mark. Each item has a stable ID and a durable
// record that moves pending → attempted (recorded before the write) →
// posted. A write whose answer was lost stays attempted; after SearchDelay
// the item's mark is searched for and the record completed instead of
// writing again. A write the service definitely refused (Refused) was not
// made: its record is forgotten, so a corrected call can try again, or kept
// as refused for a Derived item. That is final when the service refused the
// content (RefusedContent); otherwise the item is due again after a growing
// delay (Unfinished), since access can be put right. One not made for a reason that passes (Unsent) goes back to pending. A changed
// body under a reused ID is refused.
type Outbox struct {
	Store storage.Store
	// Namespace is the KV namespace of the records.
	Namespace   string
	Now         func() time.Time
	SearchDelay time.Duration
	DryRun      bool
	// AfterPost runs after a write succeeded and before local completion is
	// recorded (tests crash at exactly that boundary).
	AfterPost func(id string)
	// Overtaken reports whether an item with Stopped or Waiting set is no
	// longer true of its Work, which has started again. Nil says it never is.
	Overtaken func(ctx context.Context, it OutboxItem) (bool, error)
}

// OutboxItem is one write.
type OutboxItem struct {
	ID   string
	Work domain.ID
	// Target names where it goes (an issue key, "pr/12", "pr/12/reply/34").
	Target string
	Body   string
	// Durable keeps the body in the record so a later pass finishes a write
	// whose caller is gone (tool calls); other items are re-derived from
	// durable outcomes instead.
	Durable bool
	// Derived marks an item every pass derives again (an outcome's comment),
	// so a refusal is recorded rather than forgotten.
	Derived bool
	// Stopped is the failed attempt an item says its Work stopped at. It is
	// forgotten, unwritten, once the Work has started again (Overtaken).
	Stopped domain.ID
	// Waiting marks an item that says what its Work waits for. It is
	// forgotten, unwritten, once the Work no longer does (Overtaken).
	Waiting bool
}

type outboxRecord struct {
	ID          string    `json:"id"`
	Work        domain.ID `json:"work"`
	Target      string    `json:"target"`
	BodyDigest  string    `json:"body_digest"`
	State       string    `json:"state"`
	Attempts    int       `json:"attempts"`
	CreatedAt   time.Time `json:"created_at"`
	AttemptedAt time.Time `json:"attempted_at,omitempty"`
	PostedID    string    `json:"posted_id,omitempty"`
	URL         string    `json:"url,omitempty"`
	// Body is kept for a Durable item, and for a Derived one refused for
	// lack of access, which a later pass tries again.
	Body    string `json:"body,omitempty"`
	Derived bool   `json:"derived,omitempty"`
	// Stopped is the item's (OutboxItem.Stopped), and Waiting
	// (OutboxItem.Waiting).
	Stopped domain.ID `json:"stopped,omitempty"`
	Waiting bool      `json:"waiting,omitempty"`
	// Erased: the text was taken out with the Work's (Erase), so an item
	// derived from the Work again is neither compared with it nor written.
	Erased bool `json:"erased,omitempty"`
}

// retryAfter is how long an item refused for lack of access waits after its
// nth attempt: a minute, doubling up to a day.
func retryAfter(attempts int) time.Duration {
	d := time.Minute
	for ; attempts > 1 && d < 24*time.Hour; attempts-- {
		d *= 2
	}
	return min(d, 24*time.Hour)
}

// unfinished says whether a pass has the item to finish from its record alone,
// now or once a refused one is due.
func (r outboxRecord) unfinished() bool { return r.State != StatePosted && r.Body != "" }

// due says whether the record alone is enough to try the item now.
func (r outboxRecord) due(now time.Time) bool {
	return r.unfinished() && (r.State != StateRefused || !now.Before(r.AttemptedAt.Add(retryAfter(r.Attempts))))
}

// Outbox record states (Deliver also returns "recovered" when a lost write
// was found through its mark, and "overtaken" when it forgot one that was no
// longer true).
const (
	StatePending   = "pending"
	StateAttempted = "attempted"
	StatePosted    = "posted"
	StateRefused   = "refused"
	StateRecovered = "recovered"
	StateOvertaken = "overtaken"
)

func (o *Outbox) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o *Outbox) delay() time.Duration {
	if o.SearchDelay > 0 {
		return o.SearchDelay
	}
	return 30 * time.Second
}

func (o *Outbox) transact(ctx context.Context, fn func(storage.Tx) error) error {
	return o.Store.Transact(ctx, storage.Guard{Now: o.now()}, fn)
}

func (o *Outbox) get(tx storage.Tx, key string, v any) (bool, error) {
	data, err := tx.Get(o.Namespace, key)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(data, v)
}

// records are the items' records, every write of which goes through here.
func (o *Outbox) records() storage.Unfinished[outboxRecord] {
	return storage.Unfinished[outboxRecord]{Namespace: o.Namespace, Prefix: "intent/", Is: outboxRecord.unfinished}
}

func outboxKey(id string) string { return "intent/" + digest(id)[:40] }

// Deliver writes an item at most once. post performs the write carrying the
// mark; find searches for a write carrying the mark (used after an
// ambiguous attempt). It returns the record state: with an error, attempted
// means the write may have been made, pending that it was not and still can
// be, and refused or "" (the record is gone) that the service turned it down.
func (o *Outbox) Deliver(ctx context.Context, it OutboxItem, post func(ctx context.Context, mark string) (Posted, error), find func(ctx context.Context, mark string) (Posted, bool, error)) (string, error) {
	if it.ID == "" || it.Target == "" || strings.TrimSpace(it.Body) == "" {
		return "", storage.ErrInvalid
	}
	key, bodyDigest := outboxKey(it.ID), digest(it.Body)
	var rec outboxRecord
	err := o.transact(ctx, func(tx storage.Tx) error {
		rec = outboxRecord{}
		found, err := o.get(tx, key, &rec)
		if err != nil {
			return err
		}
		if !found {
			rec = outboxRecord{ID: it.ID, Work: it.Work, Target: it.Target, BodyDigest: bodyDigest, State: StatePending, CreatedAt: o.now().UTC(), Stopped: it.Stopped, Waiting: it.Waiting}
			if it.Durable {
				rec.Body = it.Body
			}
			return o.records().Put(tx, key, rec)
		}
		if rec.Erased {
			return nil
		}
		if rec.BodyDigest != bodyDigest || rec.Target != it.Target {
			return ErrIntentConflict
		}
		return nil
	})
	if err != nil || rec.State == StatePosted || rec.State == StateRefused && !rec.due(o.now()) {
		return rec.State, err
	}
	mark := MarkerID(it.ID)
	if rec.State == StateAttempted {
		if o.now().Sub(rec.AttemptedAt) < o.delay() {
			return rec.State, nil
		}
		p, ok, err := find(ctx, mark)
		if err != nil {
			return rec.State, err
		}
		if ok {
			return o.complete(ctx, key, p, true)
		}
	}
	if o.DryRun {
		return rec.State, nil
	}
	if (it.Stopped != "" || it.Waiting) && o.Overtaken != nil {
		if gone, err := o.Overtaken(ctx, it); err != nil {
			return rec.State, err
		} else if gone {
			return StateOvertaken, o.transact(ctx, func(tx storage.Tx) error { return o.records().Delete(tx, key) })
		}
	}
	var cur outboxRecord
	claimed := false
	err = o.transact(ctx, func(tx storage.Tx) error {
		cur, claimed = outboxRecord{}, false
		found, err := o.get(tx, key, &cur)
		if err != nil {
			return err
		}
		if !found {
			return storage.ErrConflict // refused by the service meanwhile, and forgotten
		}
		if cur.State != rec.State || cur.Attempts != rec.Attempts {
			return nil
		}
		claimed = true
		cur.State, cur.Attempts, cur.AttemptedAt = StateAttempted, cur.Attempts+1, o.now().UTC()
		return o.records().Put(tx, key, cur)
	})
	if err != nil {
		return rec.State, err
	}
	if !claimed {
		// Another caller (a pass, or the tool call itself) is delivering
		// this item, or has: that is its state, not a failure.
		return cur.State, nil
	}
	p, err := post(ctx, mark)
	switch {
	case err == nil:
	case Refused(err):
		retry := ""
		if !RefusedContent(err) {
			retry = it.Body
		}
		if e := o.settle(ctx, key, !it.Derived, func(r *outboxRecord) {
			r.State, r.Body, r.Derived = StateRefused, retry, retry != ""
		}); e != nil {
			return StateAttempted, e
		}
		if it.Derived {
			return StateRefused, err
		}
		return "", err
	case Unsent(err):
		if e := o.settle(ctx, key, false, func(r *outboxRecord) { r.State = StatePending }); e != nil {
			return StateAttempted, e
		}
		return StatePending, err
	default:
		// Ambiguous: the mark search decides after SearchDelay.
		return StateAttempted, err
	}
	if o.AfterPost != nil {
		o.AfterPost(it.ID)
	}
	return o.complete(ctx, key, p, false)
}

// settle records that an attempt made no write: the record is edited, or
// forgotten. The caller's end must not leave it looking ambiguous.
func (o *Outbox) settle(ctx context.Context, key string, forget bool, edit func(*outboxRecord)) error {
	return o.transact(context.WithoutCancel(ctx), func(tx storage.Tx) error {
		if forget {
			return o.records().Delete(tx, key)
		}
		var cur outboxRecord
		if found, err := o.get(tx, key, &cur); err != nil || !found || cur.State != StateAttempted {
			return err // settled by another caller
		}
		edit(&cur)
		return o.records().Put(tx, key, cur)
	})
}

func (o *Outbox) complete(ctx context.Context, key string, p Posted, recovered bool) (string, error) {
	err := o.transact(ctx, func(tx storage.Tx) error {
		var cur outboxRecord
		if _, err := o.get(tx, key, &cur); err != nil {
			return err
		}
		cur.State, cur.PostedID, cur.URL = StatePosted, p.ID, p.URL
		return o.records().Put(tx, key, cur)
	})
	if err != nil {
		return StateAttempted, err
	}
	if recovered {
		return StateRecovered, nil
	}
	return StatePosted, nil
}

// Posted returns what an item published once its record is posted.
func (o *Outbox) Posted(ctx context.Context, id string) (Posted, bool, error) {
	var rec outboxRecord
	var ok bool
	err := o.transact(ctx, func(tx storage.Tx) error {
		rec = outboxRecord{}
		found, err := o.get(tx, outboxKey(id), &rec)
		ok = found && rec.State == StatePosted
		return err
	})
	return Posted{ID: rec.PostedID, URL: rec.URL}, ok, err
}

var markPattern = regexp.MustCompile(`^i[0-9a-f]{32}$`)

// PostedBy is the Work whose item published id carrying mark, "" when none
// did. Anyone can copy a mark into a comment of their own, so the mark only
// finds the item's record, whose key it begins; the record holds the ID of
// the one comment the item published.
func (o *Outbox) PostedBy(ctx context.Context, mark, id string) (domain.ID, error) {
	if id == "" || !markPattern.MatchString(mark) {
		return "", nil
	}
	var work domain.ID
	err := o.transact(ctx, func(tx storage.Tx) error {
		work = ""
		rows, err := tx.List(o.Namespace, "intent/"+mark[1:])
		for _, row := range rows {
			var rec outboxRecord
			if json.Unmarshal(row.Value, &rec) == nil && rec.State == StatePosted && rec.PostedID == id {
				work = rec.Work
			}
		}
		return err
	})
	return work, err
}

// State returns an item's record state ("" when there is none).
func (o *Outbox) State(ctx context.Context, id string) (string, error) {
	var rec outboxRecord
	err := o.transact(ctx, func(tx storage.Tx) error {
		rec = outboxRecord{}
		_, e := o.get(tx, outboxKey(id), &rec)
		return e
	})
	return rec.State, err
}

// Unfinished lists the items a pass can finish from their record now: the
// durable ones not yet posted, and refused ones due another try.
func (o *Outbox) Unfinished(ctx context.Context) ([]OutboxItem, error) {
	if err := o.records().Build(ctx, o.Store, o.now); err != nil {
		return nil, err
	}
	var out []OutboxItem
	err := o.transact(ctx, func(tx storage.Tx) error {
		out = nil
		rows, err := o.records().List(tx)
		for _, row := range rows {
			if rec := row.Record; rec.due(o.now()) {
				out = append(out, OutboxItem{ID: rec.ID, Work: rec.Work, Target: rec.Target, Body: rec.Body, Durable: !rec.Derived, Derived: rec.Derived, Stopped: rec.Stopped, Waiting: rec.Waiting})
			}
		}
		return err
	})
	return out, err
}
