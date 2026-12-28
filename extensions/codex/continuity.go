package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// thread is a Work's private continuity: the Codex session its turns
// resume, the last turn's handoff note and the context that turn ended
// with. It is in the shared store, so it outlives the state directory.
// Core never reads it.
type thread struct {
	Work domain.ID `json:"work"`
	// Scope is the Work's, which tells Maintain Work that is gone from Work
	// it can't read. A record an earlier version wrote has none until then.
	Scope   domain.ID `json:"scope,omitempty"`
	Thread  string    `json:"thread"`
	At      time.Time `json:"at"`
	Handoff string    `json:"handoff,omitempty"`
	Context int64     `json:"context,omitempty"`
	// Filed says the session's file was in codex's home when the last turn
	// ended. Only then does its absence later mean the session is gone: the
	// file is codex's own, and a codex that keeps it elsewhere still resumes.
	Filed bool `json:"filed,omitempty"`
	// Had says the thread has had a turn's message (run.had). A record an
	// earlier version wrote doesn't say (hadMessage).
	Had bool `json:"had,omitempty"`
	// Total is the thread's running token total when the last turn ended, so
	// the next is charged only what it adds. Nil in a record an earlier
	// version wrote.
	Total *Tokens `json:"total,omitempty"`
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
	// project's additions to it.
	Held heldText `json:"held,omitzero"`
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
// it was last given, and how often codex had compacted the thread by then.
// Compacting can cut a message short or drop it, so the thread is given both
// again after that. A record an earlier version wrote has none.
type heldText struct {
	Playbook    string `json:"playbook,omitempty"`
	Additions   string `json:"additions,omitempty"`
	Compactions int    `json:"compactions,omitempty"`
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

// hadMessage reports whether the record shows that the thread has had a turn's
// message. In one from before Had, a completed turn shows it, and so does one
// a usage limit stopped, since codex saves the message before it asks the
// provider. Taken doesn't: that version wrote it once codex said the turn had
// started, which is before codex saves anything. Nor does Handoff, which may
// be the note of the thread before. A record from before Total can't say, so
// its thread is taken to have had one.
func (t thread) hadMessage() bool {
	return t.Had || t.Limited || t.Total == nil || *t.Total != Tokens{}
}

// next is how the Work's next turn continues: the thread to resume (empty
// starts a new one), the turn's kind and, for a handoff turn, why. A thread
// whose session is gone, or that codex never saved, is left for a new one from
// the note, or starts over when there is none: codex refuses to resume it,
// however often it is tried (#1603). The thread of a codex that keeps its
// sessions elsewhere has no file here either, but it has had a message, and is
// resumed. One a usage limit or an outage stopped partway through a turn is
// resumed however large or cold it is: the note is from before that turn.
// One without a note is resumed too, unless its last turn left nothing pending.
func (t thread) next(cfg Config, now time.Time, filed func(string) bool) (string, turnKind, string) {
	noted := strings.TrimSpace(t.Handoff) != ""
	leaves := noted || t.Settled
	switch {
	case t.Thread == "":
		return "", kindStart, ""
	case (t.Filed || t.Context > 0 || !t.hadMessage()) && !filed(t.Thread):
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

// threadPath is where an earlier version kept a Work's thread.
func (e *Executor) threadPath(work domain.ID) string {
	return filepath.Join(e.o.StateDir, "work", executionKey(work)+".json")
}

// readThread is the Work's thread in tx, or the one an earlier version
// left on disk when the store has none (onDisk). A Work with neither has
// an empty one.
func (e *Executor) readThread(tx storage.Tx, work domain.ID) (t thread, onDisk bool, err error) {
	b, err := tx.Get(Name, workKey(work))
	switch {
	case err == nil:
		err = json.Unmarshal(b, &t)
	case errors.Is(err, storage.ErrNotFound):
		if err = readJSON(e.threadPath(work), &t); errors.Is(err, os.ErrNotExist) {
			err = nil
		} else {
			onDisk = err == nil
		}
	}
	if err != nil {
		return thread{}, false, err
	}
	t.Work = work
	return t, onDisk, nil
}

func putThread(tx storage.Tx, t thread) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return tx.Put(Name, workKey(t.Work), b)
}

// loadThread reads the Work's thread, moving one an earlier version kept
// on disk into the store.
func (e *Executor) loadThread(ctx context.Context, work domain.ID) (thread, error) {
	var t thread
	var onDisk bool
	err := e.o.Store.Transact(ctx, storage.Guard{Now: e.o.Now()}, func(tx storage.Tx) error {
		var err error
		if t, onDisk, err = e.readThread(tx, work); err != nil || !onDisk {
			return err
		}
		return putThread(tx, t)
	})
	if err == nil && onDisk {
		_ = os.Remove(e.threadPath(work))
	}
	return t, err
}

// saveThread records the thread a segment ran on, in home, as the turn left it: its
// context, running total, whether its session file was there and whether it
// has had a message in this turn or an earlier one, the turn's handoff note
// when it gave one (a turn without a status keeps the earlier note), and the
// injected inputs it took in, kept while turns fail. A segment superseded by
// a later attempt or epoch that has recorded its own changes nothing.
func (e *Executor) saveThread(ctx context.Context, home string, ended thread, failed bool) error {
	now := e.o.Now()
	ended.At = now.UTC()
	var onDisk bool
	err := e.o.Store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		var t thread
		var err error
		if t, onDisk, err = e.readThread(tx, ended.Work); err != nil {
			return err
		}
		if err = modelprovider.NoteSessions(tx, Name, ended.Work, modelprovider.Session{ID: t.Thread, Home: home}, modelprovider.Session{ID: ended.Thread, Home: home}); err != nil {
			return err
		}
		if ended.By.before(t.By) {
			return nil
		}
		next := ended
		if next.Scope == "" {
			next.Scope = t.Scope
		}
		next.Had = ended.Had || t.Thread == ended.Thread && t.hadMessage()
		if !ended.Had && t.Thread == ended.Thread {
			next.Held = t.Held
		}
		if next.Handoff == "" {
			next.Handoff = t.Handoff
		}
		if failed {
			next.Taken = extension.MergeInputs(t.Taken, ended.Taken)
		} else {
			next.Taken = nil
		}
		return putThread(tx, next)
	})
	if err != nil {
		return fmt.Errorf("record the Work's codex thread: %w", err)
	}
	if onDisk {
		_ = os.Remove(e.threadPath(ended.Work))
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
			readable := json.Unmarshal(entry.Value, &t) == nil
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
				if readable && t.Scope == "" {
					t.Work, t.Scope = w.ID, w.ScopeID
					if err := putThread(tx, t); err != nil {
						return err
					}
				}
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
