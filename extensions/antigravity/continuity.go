package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/storage"
)

// workPrefix keys the Works' threads in the executor's KV namespace.
const workPrefix = "work/"

func workKey(id domain.ID) string { return workPrefix + string(id) }

// thread is a Work's private continuity: the CLI's conversation its turns
// resume, the last turn's handoff note and the context that turn ended
// with. It is in the shared store, so it outlives the state directory.
// Core never reads it.
type thread struct {
	Work domain.ID `json:"work"`
	// Scope is the Work's, which tells Maintain Work that is gone from Work
	// it can't read.
	Scope domain.ID `json:"scope,omitempty"`
	// Thread is empty once the CLI has said it no longer has the conversation.
	Thread  string    `json:"thread"`
	At      time.Time `json:"at"`
	Handoff string    `json:"handoff,omitempty"`
	Context int64     `json:"context,omitempty"`
	// Filed says the conversation's file was in the CLI's home when the last
	// turn ended. Only then does its absence later mean the conversation is
	// gone: the file is the CLI's own, and a version that keeps it elsewhere
	// still resumes.
	Filed bool `json:"filed,omitempty"`
	// Total is the thread's running token total when the last turn ended, so
	// the next is charged only what it adds.
	Total Tokens `json:"total"`
	// Limited says the last turn stopped at a usage limit, partway through:
	// the next one carries on in the same thread, however long that took.
	Limited bool `json:"limited,omitempty"`
	// Away says the last turn stopped because the model provider didn't
	// answer, partway through as well.
	Away bool `json:"away,omitempty"`
	// Settled says the last turn's status left nothing pending, so a new
	// thread needs no note to start from.
	Settled bool `json:"settled,omitempty"`
	// Held is what the thread has been given of the binding's playbook and the
	// project's additions to it. Had and Shrank say whether the segment that
	// ended put its message there, and whether the thread lost some of its
	// history as it ran; they are not kept.
	Held        heldText `json:"held,omitzero"`
	Had, Shrank bool     `json:"-"`
	// Taken are the inputs turns took in and then failed, since the last turn
	// that ended. The thread has them, and core presents them to
	// no later attempt, so a new thread is shown them again.
	Taken []domain.Event `json:"taken,omitempty"`
	// Unanswered are the toolbelt calls the last turn ended without an answer
	// to, which the next is told of.
	Unanswered []toolCall `json:"unanswered,omitempty"`
	// By is the segment that recorded it.
	By writer `json:"by"`
}

// heldText is what a thread has in it that a turn needn't be given again: the
// digests (textDigest) of the playbook and of the project's additions to it that
// it was last given. They are empty once the CLI may have compacted the thread,
// which can cut a message short or drop it.
type heldText struct {
	Playbook  string `json:"playbook,omitempty"`
	Additions string `json:"additions,omitempty"`
}

// writer orders the segments that record a Work's thread: by attempt, then
// by the lease epoch the attempt was held under. It is kept in the record
// and compared in the transaction that replaces it, because a turn its host
// stopped records its thread after its execution, and with it the lease a
// storage.Guard could name, has ended.
type writer struct {
	Attempt uint32 `json:"attempt,omitempty"`
	Epoch   uint64 `json:"epoch,omitempty"`
}

func (w writer) before(o writer) bool {
	return w.Attempt < o.Attempt || w.Attempt == o.Attempt && w.Epoch < o.Epoch
}

// next is how the Work's next turn continues: the thread to resume (empty
// starts a new one), the turn's kind and, for a handoff turn, why. A thread
// whose conversation is gone, by its file or by the CLI's own word, is left
// for a new one from the note, or starts over when there is none. One a usage
// limit or an outage stopped partway through a turn is resumed however large or
// cold it is: the note is from before that turn. One without a note is resumed
// too, unless its last turn left nothing pending.
func (t thread) next(cfg Config, now time.Time, filed func(string) bool) (string, turnKind, string) {
	noted := strings.TrimSpace(t.Handoff) != ""
	leaves := noted || t.Settled
	switch {
	case t.Thread == "" && !noted:
		return "", kindStart, ""
	case t.Thread == "" || t.Filed && !filed(t.Thread):
		if !noted {
			return "", kindStart, ""
		}
		return "", kindHandoff, handoffMissing
	case t.Limited, t.Away:
	case leaves && *cfg.HandoffTokens > 0 && t.Context > *cfg.HandoffTokens:
		return "", kindHandoff, handoffSize
	case leaves && cfg.ColdTurns == ColdHandoff && !t.At.IsZero() && now.Sub(t.At) > time.Duration(*cfg.HandoffMinutes)*time.Minute:
		return "", kindHandoff, handoffCold
	}
	return t.Thread, kindEvents, ""
}

// readThread is the Work's thread in tx; a Work with none has an empty one.
func readThread(tx storage.Tx, work domain.ID) (t thread, err error) {
	b, err := tx.Get(Name, workKey(work))
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return thread{Work: work}, nil
	case err != nil:
		return thread{}, err
	}
	if err = json.Unmarshal(b, &t); err != nil {
		return thread{}, err
	}
	t.Work = work
	return t, nil
}

func putThread(tx storage.Tx, t thread) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return tx.Put(Name, workKey(t.Work), b)
}

// loadThread reads the Work's thread.
func (e *Executor) loadThread(ctx context.Context, work domain.ID) (thread, error) {
	var t thread
	err := e.o.Store.Transact(ctx, storage.Guard{Now: e.o.Now()}, func(tx storage.Tx) error {
		var err error
		t, err = readThread(tx, work)
		return err
	})
	return t, err
}

// saveThread records the thread a segment ran on as the turn left it: its
// context, running total and whether its file was there, the turn's handoff note
// when it gave one (a turn without a status keeps the earlier note), and the
// injected inputs it took in, kept while turns fail. A segment superseded by
// a later attempt or epoch that has recorded its own changes nothing.
func (e *Executor) saveThread(ctx context.Context, home string, ended thread, failed bool) error {
	now := e.o.Now()
	ended.At = now.UTC()
	err := e.o.Store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		t, err := readThread(tx, ended.Work)
		if err != nil {
			return err
		}
		if err = modelprovider.NoteSessions(tx, Name, ended.Work, modelprovider.Session{ID: t.Thread, Home: home}, modelprovider.Session{ID: ended.Thread, Home: home}); err != nil {
			return err
		}
		if ended.By.before(t.By) {
			return nil
		}
		next := ended
		if next.Handoff == "" {
			next.Handoff = t.Handoff
		}
		if !ended.Had && !ended.Shrank && next.Thread == t.Thread {
			next.Held = t.Held
		}
		// A turn the model never answered says nothing of the context.
		if next.Context == 0 && next.Thread == t.Thread {
			next.Context = t.Context
		}
		if failed {
			next.Taken = extension.MergeInputs(t.Taken, ended.Taken)
		} else {
			next.Taken = nil
		}
		return putThread(tx, next)
	})
	if err != nil {
		return fmt.Errorf("record the Work's Antigravity conversation: %w", err)
	}
	return nil
}

// Maintain releases the threads of Work that is finished or gone, since it
// runs no further turns. Work it can't read because its scope is hidden from
// it (disabled, or no longer bound to this executor) may run again, so its
// thread stays. It is safe to repeat.
func (e *Executor) Maintain(ctx context.Context) error {
	return e.o.Store.Transact(ctx, storage.Guard{Now: e.o.Now()}, func(tx storage.Tx) error {
		entries, err := tx.List(Name, workPrefix)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			var t thread
			_ = json.Unmarshal(entry.Value, &t) // Without its scope, it stays.
			w, err := tx.Work(domain.ID(strings.TrimPrefix(entry.Key, workPrefix)))
			switch {
			case errors.Is(err, storage.ErrNotFound):
				if gone, err := scopeReadable(tx, t.Scope); err != nil {
					return err
				} else if !gone {
					continue
				}
			case err != nil:
				return err
			case !w.State.Terminal():
				continue
			}
			if err := tx.Delete(Name, entry.Key); err != nil {
				return err
			}
		}
		return nil
	})
}

// scopeReadable says the package can read the scope, so Work of it that
// isn't found is gone. The host answers not found for Work in a scope hidden
// from the package too.
func scopeReadable(tx storage.Tx, scope domain.ID) (bool, error) {
	if scope == "" {
		return false, nil
	}
	_, err := tx.Scope(scope)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}
