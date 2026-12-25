package slack

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Which thread a Work acts in (issue #1283). A Work may hold several: a
// conversation the one it answers, and any Work each thread it posted, so a
// job with one standing Work gathers another with every report. What a turn
// says belongs in the thread it was asked in, so the thread is found from
// what caused the turn, never from the order the Work came to hold them.

// heldThread is a thread a Work holds a key for, in an entry's namespace.
type heldThread struct{ namespace, channel, thread string }

// heldThreads are the threads w holds in namespaces, each once, in the
// order it came to hold them.
func heldThreads(w domain.Work, namespaces ...string) []heldThread {
	var out []heldThread
	for _, k := range w.CorrelationKeys {
		channel, thread, ok := ParseOwnedKey(k.ExternalID)
		if !ok || !slices.Contains(namespaces, k.Source) {
			continue
		}
		if h := (heldThread{k.Source, channel, thread}); !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// openedSince are the threads w has posted since sequence after that the
// router has yet to attach: a post's thread is w's once it is made, and the
// turn that made it may reply there straight away.
func openedSince(tx storage.Tx, w domain.Work, after uint64, namespaces ...string) ([]heldThread, error) {
	events, err := tx.WorkEvents(w.ID, after, 0)
	if err != nil {
		return nil, err
	}
	var out []heldThread
	for _, a := range events {
		e := a.Event
		var p ThreadOpened
		if a.Routed || e.Type != TypeThreadOpened || e.WorkID != w.ID || !slices.Contains(namespaces, e.Source) || json.Unmarshal(e.Data.Data, &p) != nil {
			continue
		}
		out = append(out, heldThread{e.Source, p.Channel, p.TS})
	}
	return out, nil
}

// home is the thread w acts in when no message led to what it does: a
// conversation's own, which it held first, and for any other Work the
// latest it posted. held is not empty.
func home(w domain.Work, held []heldThread) heldThread {
	latest := held[0]
	if w.Kind == WorkKind {
		return latest
	}
	for _, h := range held[1:] {
		if tsAfter(h.thread, latest.thread) {
			latest = h
		}
	}
	return latest
}

// actsIn is the thread of held that what w does belongs in: the one whose
// message led to the first of triggers that a message led to, else w's
// home. held is not empty.
func actsIn(tx storage.Tx, w domain.Work, held []heldThread, triggers ...domain.ID) (heldThread, error) {
	if len(held) == 1 {
		return held[0], nil
	}
	for _, id := range triggers {
		h, ok, err := ledFrom(tx, held, id)
		if err != nil || ok {
			return h, err
		}
	}
	return home(w, held), nil
}

// maxCauses bounds how far back ledFrom looks.
const maxCauses = 64

// ledFrom is the thread of held whose message led to Event id: the message
// itself, or the nearest one behind it. A wake, a wait's timeout and a
// child's result each name what caused them, so a turn that picks up what
// a message asked for finds the message.
func ledFrom(tx storage.Tx, held []heldThread, id domain.ID) (heldThread, bool, error) {
	for range maxCauses {
		if id == "" {
			break
		}
		a, err := tx.Event(id)
		if errors.Is(err, storage.ErrNotFound) {
			break // another scope's: nothing behind it is this entry's to read
		}
		if err != nil {
			return heldThread{}, false, err
		}
		e := a.Event
		if k := e.CorrelationKey; k != nil && k.Source == e.Source && strings.HasPrefix(e.Type, "slack.message.") {
			if channel, thread, ok := ParseThreadKey(k.ExternalID); ok {
				if h := (heldThread{k.Source, channel, thread}); slices.Contains(held, h) {
					return h, true, nil
				}
			}
		}
		id = e.CausationID
	}
	return heldThread{}, false, nil
}

// turnTriggers are the Events that led to attempt x's latest turn, nearest
// first: the one that last woke it, then the one it began with. A turn woken
// by something no message led to (a person's approval, say) carries on what
// the attempt began with.
func turnTriggers(tx storage.Tx, x domain.Execution) ([]domain.ID, error) {
	if x.ID == "" {
		return nil, nil
	}
	waits, err := tx.ListWaits(x.WorkID)
	if err != nil {
		return nil, err
	}
	var last domain.Wait
	for _, w := range waits {
		if w.ExecutionID == x.ID && w.State == domain.WaitWoken && !w.UpdatedAt.Before(last.UpdatedAt) {
			last = w
		}
	}
	return []domain.ID{last.WakeEventID, x.TriggerID}, nil
}

// Thread is the thread a Work acts in, in this projector's namespace, when
// no message led to what it does (home).
func (p *Projector) Thread(w domain.Work) (channel, thread string, ok bool) {
	held := heldThreads(w, p.Settings().Namespace)
	if len(held) == 0 {
		return "", "", false
	}
	h := home(w, held)
	return h.channel, h.thread, true
}

// threadFor is the thread of w that what attempts did belongs in, the first
// of them that a message in one led to deciding (actsIn). An attempt may be
// another Work's, such as a child's w asked for.
func (p *Projector) threadFor(tx storage.Tx, w domain.Work, attempts ...domain.Execution) (channel, thread string, ok bool, err error) {
	held := heldThreads(w, p.Settings().Namespace)
	if len(held) == 0 {
		return "", "", false, nil
	}
	var triggers []domain.ID
	if len(held) > 1 {
		for _, x := range attempts {
			ids, err := turnTriggers(tx, x)
			if err != nil {
				return "", "", false, err
			}
			triggers = append(triggers, ids...)
		}
	}
	h, err := actsIn(tx, w, held, triggers...)
	return h.channel, h.thread, err == nil, err
}
