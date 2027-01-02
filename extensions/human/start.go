package human

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// StartGate is the extension's start gate (extension.StartGate). Work whose
// kind, or the binding its first attempt runs on, one of the scope's
// `human` gates names needs a person's approval before it first starts: the
// first time it would start, an approval request is recorded on the Work
// and the Work is held. Nothing waits on the request: settling it
// (SettleStarts, from the asks task) lets the Work start once when it is
// approved, and cancels it when it is refused or nobody answers in time.
// When several entries hold the start, each one's request is asked in turn
// (see nextStart). Work the scope's gates don't name starts, and so does all
// Work in a scope without a `human` entry.
func (t *Tools) StartGate(ctx context.Context, c extension.StartCall) (*extension.StartHold, error) {
	entries := t.o.Entries(c.Work.ScopeID)
	held := entries.startHolds(c.Work.Kind, c.Binding)
	if len(held) == 0 {
		return nil, nil
	}
	now := t.o.Now()
	pointer := "start/" + string(c.Work.ID)
	gate := startGateName(c.Work.Kind)
	var rec Ask
	pass := false
	err := t.o.Store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		rec, pass = Ask{}, false
		if id, err := tx.Get(Namespace, pointer); err == nil {
			// Asked before: hold the Work on that request until it is
			// settled. One already approved and settled lets it start.
			prior, err := getAsk(tx, string(id))
			if err == nil {
				rec = prior
				pass = !prior.SettledAt.IsZero() && prior.State == StateAnswered && prior.Answer != nil && prior.Answer.Answer == OptionApprove
				return nil
			}
			if !errors.Is(err, storage.ErrNotFound) {
				return err
			}
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		seq, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		asks := make([]Ask, 0, len(held))
		for _, h := range held {
			a := Ask{ID: startAskID(c.Work.ID, h.entry.Name, now), Scope: c.Work.ScopeID, Work: c.Work.ID, Provider: entries.provider(), Entry: h.entry.Name, Gate: gate, Start: true,
				Question: "Allow " + gate + " to start?", Options: []string{OptionApprove, OptionRefuse}, Context: startContext(c),
				Deadline: now.Add(h.rule.timeout), Responders: h.rule.Responders, Surfaces: h.entry.Config.Surfaces, AskedAt: now, Sequence: seq, State: StateOpen,
				Binding: c.Binding, Announce: true, Confirm: h.rule.Confirm, Wants: startWants(h.rule.Label, c), Fields: startFields(c)}
			if e := h.rule.Escalate; e != nil {
				a.EscalateAt, a.EscalateTo, a.Deadline = a.Deadline, e.Responders, a.Deadline.Add(e.timeout)
			}
			asks = append(asks, a)
		}
		rec = asks[0]
		rec.Next = asks[1:]
		return putStart(tx, rec)
	})
	if err != nil || pass {
		return nil, err
	}
	if n := len(rec.Next); n > 0 {
		// The hold's reason stays as first given, and only the first
		// request's deadline is known yet.
		return &extension.StartHold{Reason: fmt.Sprintf("Waiting for a person's approval before %s starts: up to %d approvals, asked for one after another", gate, n+1)}, nil
	}
	return &extension.StartHold{Reason: "Waiting for a person's approval before " + gate + " starts (answer by " + rec.Deadline.UTC().Format(time.RFC3339) + ")"}, nil
}

// putStart records a start's approval request as the one its Work is held on.
func putStart(tx storage.Tx, a Ask) error {
	if err := putAsk(tx, a); err != nil {
		return err
	}
	if err := markLatest(tx, a.Work, a.ID); err != nil {
		return err
	}
	return tx.Put(Namespace, "start/"+string(a.Work), []byte(a.ID))
}

// nextStart is the request to ask once a is approved, if another entry still
// holds the start. A person's approval counts for every entry that lets them
// approve, so nobody is asked about one start twice. Its timeouts count from
// now, when it is asked.
func nextStart(a Ask, now time.Time, seq uint64) (Ask, bool) {
	if a.State != StateAnswered || a.Answer == nil || a.Answer.Answer != OptionApprove {
		return Ask{}, false
	}
	left := slices.DeleteFunc(slices.Clone(a.Next), func(n Ask) bool {
		return Config{Responders: n.Responders}.allowsResponder(a.Answer.Responder)
	})
	if len(left) == 0 {
		return Ask{}, false
	}
	next := left[0]
	waited := now.Sub(next.AskedAt)
	next.ID, next.AskedAt, next.Sequence, next.Deadline = startAskID(a.Work, next.Entry, now), now, seq, next.Deadline.Add(waited)
	if !next.EscalateAt.IsZero() {
		next.EscalateAt = next.EscalateAt.Add(waited)
	}
	next.Next = left[1:]
	return next, true
}

// startGateName names what a start approval is for: "the github.issue Work".
func startGateName(kind string) string {
	if kind == "" {
		return "this Work"
	}
	return "the " + kind + " Work"
}

func startAskID(work domain.ID, entry string, now time.Time) string {
	h := sha256.Sum256([]byte("start\x00" + string(work) + "\x00" + entry + "\x00" + now.UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(h[:16])
}

// startContext shows the responder what would start: the Work, what it is
// in its source's words, its binding and what triggered it.
func startContext(c extension.StartCall) string {
	lines := []string{"Work: " + string(c.Work.ID)}
	if d := c.Work.Display; d != nil {
		if d.Title != "" {
			lines = append(lines, "Title: "+strings.TrimSpace(d.Ref+" "+d.Title))
		}
		if d.Requester != "" {
			lines = append(lines, "Asked by: "+d.Requester)
		}
		for _, l := range d.Links {
			lines = append(lines, "Link: "+l.URL)
		}
	}
	lines = append(lines, "Binding: "+c.Binding)
	if c.Event.Type != "" {
		lines = append(lines, "Triggered by: "+c.Event.Type)
	}
	text := strings.Join(lines, "\n")
	if len(text) > maxContext {
		text = strings.ToValidUTF8(text[:maxContext], "")
	}
	return text
}

// SettleFunc settles the hold the extension's start gate placed on work
// (inproc.Host.SettleHold).
type SettleFunc func(ctx context.Context, work domain.ID, admit bool, reason, key string) (domain.ID, error)

// SettleStarts settles every start approval request that has been decided
// and not yet settled: an approval lets its Work start once, and a refusal
// or no answer by the deadline cancels it. An approval of a start that
// another entry holds too asks for that entry's instead, and the Work stays
// held. A request whose Work has ended meanwhile is marked settled without
// asking the host. It is idempotent: each settlement's key is its request,
// and a failed one is retried on the next pass. It returns how many it
// settled.
func SettleStarts(ctx context.Context, store storage.Store, now time.Time, settle SettleFunc) (int, error) {
	var pending []Ask
	if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		pending = nil
		rows, err := tx.List(Namespace, "ask/")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var a Ask
			if json.Unmarshal(row.Value, &a) != nil || !a.Start || !a.SettledAt.IsZero() {
				continue
			}
			if a.State == StateAnswered || a.State == StateExpired {
				pending = append(pending, a)
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	settled := 0
	var errs []error
	for _, a := range pending {
		ended, asked := false, false
		if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
			asked = false
			w, err := tx.Work(a.Work)
			ended = errors.Is(err, storage.ErrNotFound) || err == nil && w.State.Terminal()
			if ended {
				return nil
			}
			if err != nil {
				return err
			}
			seq, err := tx.LatestSequence()
			if err != nil {
				return err
			}
			next, ok := nextStart(a, now, seq)
			if !ok {
				return nil
			}
			asked = true
			cur, err := getAsk(tx, a.ID)
			if err != nil || !cur.SettledAt.IsZero() {
				return err
			}
			cur.SettledAt = now
			if err = putAsk(tx, cur); err != nil {
				return err
			}
			return putStart(tx, next)
		}); err != nil {
			errs = append(errs, err)
			continue
		}
		if asked {
			settled++
			continue
		}
		if !ended {
			admit, reason := startDecision(a)
			if _, err := settle(ctx, a.Work, admit, reason, a.ID); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
			cur, err := getAsk(tx, a.ID)
			if err != nil {
				return err
			}
			cur.SettledAt = now
			return putAsk(tx, cur)
		}); err != nil {
			errs = append(errs, err)
			continue
		}
		settled++
	}
	return settled, errors.Join(errs...)
}

// startDecision is what a decided start request settles to, and why.
func startDecision(a Ask) (admit bool, reason string) {
	if a.State == StateAnswered && a.Answer != nil {
		if a.Answer.Answer == OptionApprove {
			return true, a.Answer.Responder + " approved the start"
		}
		return false, a.Answer.Responder + " refused the start"
	}
	return false, "nobody approved the start by " + a.Deadline.UTC().Format(time.RFC3339)
}

// startWants is what a Work held to start wants to do: the gate's label,
// else to start work on its title, else to start.
func startWants(label string, c extension.StartCall) string {
	if l := strings.TrimSpace(label); l != "" && len(placeholders(l)) == 0 {
		return lowerFirst(oneLine(l))
	}
	if d := c.Work.Display; d != nil {
		if t := strings.TrimSpace(d.Ref + " " + d.Title); t != "" {
			return clipText("start work on "+oneLine(t), 300)
		}
	}
	return "start"
}

// startFields are what a person needs to decide a start: who asked for
// the Work, where it is, and the binding it would run on.
func startFields(c extension.StartCall) []extension.WordingField {
	var out []extension.WordingField
	if d := c.Work.Display; d != nil {
		if d.Requester != "" {
			out = append(out, extension.WordingField{Name: "Asked by", Value: clipText(oneLine(d.Requester), maxFieldValue)})
		}
		for _, l := range d.Links {
			if len(out) >= maxFields-1 {
				break
			}
			out = append(out, extension.WordingField{Name: "Link", Value: clipText(oneLine(l.URL), maxFieldValue)})
		}
	}
	if c.Binding != "" {
		out = append(out, extension.WordingField{Name: "Runs on", Value: clipText(oneLine(c.Binding), maxFieldValue)})
	}
	return out
}
