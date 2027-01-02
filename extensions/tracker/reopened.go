package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// Reopening an issue starts a new generation of it, with Work of its own. An
// entry's transitions can have the projector reopen one too: its agent reports
// a state mapped to a closed status, then one mapped to an open status. That is
// a projection of the Work the issue already has, so it starts no generation.
// The service's history doesn't tell the two apart (the connection may sign in
// as a person who also reopens issues), so the projector records its own.

// settleReopening is how long a service's history is given to show a
// reopening the projector made.
const settleReopening = time.Minute

// reopening is a move the projector made, or is about to make, of a closed
// issue, until the issue's history says what came of it. It is recorded before
// the move, so a webhook that beats the answer finds it.
type reopening struct {
	// After is the issue's last reopening before the move, by the service's
	// clock, zero for none.
	After time.Time `json:"after"`
	// Status is where the move puts the issue, as the history names it. From is
	// the projector's move before it, kept until this one is answered.
	Status string    `json:"status"`
	From   *move     `json:"from,omitempty"`
	Made   time.Time `json:"made"`
}

// in finds the move in the issue's history: the first reopening since. It is
// the projector's when it went where the move put it, and otherwise someone
// got there first.
func (r reopening) in(reopens []Reopen) (at time.Time, found, own bool) {
	for _, x := range reopens {
		if x.At.After(r.After) && (!found || x.At.Before(at)) {
			at, found, own = x.At, true, sameStatus(x.Status, r.Status)
		}
	}
	return at.UTC(), found, own
}

// settle works out what came of the move st.Reopening records, from the issue
// and its history as they are at now.
func (st *projectionState) settle(issue Issue, reopens []Reopen, now time.Time) {
	r := st.Reopening
	at, found, own := r.in(reopens)
	switch {
	case own:
		st.Reopened = append(slices.Clone(st.Reopened), at)
	case found:
	case issue.Open:
		// The history shows it late, or never: Linear can group changes made
		// close together into one entry.
		if now.Sub(r.Made) < settleReopening {
			return
		}
		st.Reopened = append(slices.Clone(st.Reopened), r.Made)
	case r.From != nil && sameStatus(issue.Status, r.From.Status):
		// It wasn't made: the issue is where the move before it put it.
		st.Moved = r.From
	}
	st.Reopening = nil
}

// lifecycle is an issue's history, with the reopenings that start a generation
// apart from the projector's own.
type lifecycle struct {
	reopens, own []time.Time
	// all is every reopening, the projector's own among them, and projected
	// whether the projector has a record of the issue.
	all          []Reopen
	projected    bool
	previousKeys []string
}

func newLifecycle(h History, records []projectionState) lifecycle {
	out := lifecycle{all: h.Reopens, projected: len(records) > 0, previousKeys: h.PreviousKeys}
	for _, st := range records {
		out.own = append(out.own, st.Reopened...)
		if st.Reopening != nil {
			if at, _, own := st.Reopening.in(h.Reopens); own {
				out.own = append(out.own, at)
			}
		}
	}
	for _, r := range h.Reopens {
		if !slices.ContainsFunc(out.own, r.At.Equal) {
			out.reopens = append(out.reopens, r.At)
		}
	}
	return out
}

// lastOwn is the projector's last reopening before a time, zero for none.
func (l lifecycle) lastOwn(before time.Time) (last time.Time) {
	for _, t := range l.own {
		if t.Before(before) && t.After(last) {
			last = t.UTC()
		}
	}
	return last
}

// closedFor is the projector's move that put a closed issue where it is, nil
// when someone else closed it. reopens is the issue's history.
func (st projectionState) closedFor(issue Issue, reopens []Reopen) *move {
	if issue.Open {
		return nil
	}
	if st.Moved != nil && sameStatus(st.Moved.Status, issue.Status) {
		return st.Moved
	}
	// A move of the closed issue that is on record but not made yet.
	if r := st.Reopening; r != nil && r.From != nil && sameStatus(r.From.Status, issue.Status) {
		if _, found, _ := r.in(reopens); !found {
			return r.From
		}
	}
	return nil
}

func projectionNamespace(s Settings) string {
	return s.Type + ".projection." + digest(s.Namespace)[:16]
}

func projectionKey(issue string) string { return "issue/" + issue }

// projections are the projector's records of an issue, under each of the keys
// it has had.
func (g *Ingress) projections(ctx context.Context, keys []string) ([]projectionState, error) {
	var out []projectionState
	err := storage.View(ctx, g.o.Store, g.now(), func(tx storage.Tx) error {
		out = nil
		for _, key := range keys {
			data, err := tx.Get(projectionNamespace(g.s), projectionKey(strings.ToUpper(key)))
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			var st projectionState
			if err := json.Unmarshal(data, &st); err != nil {
				return err
			}
			out = append(out, st)
		}
		return nil
	})
	return out, err
}
