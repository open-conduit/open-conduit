package schedule

import (
	"encoding/json"
	"errors"
	"maps"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Where the deliveries task is in the event log. One cursor reads the log for
// every job, and each job that takes deliveries has the sequence it starts
// after: the log's latest when the configuration first had it. So a new job
// runs on what arrives from then on, however much was recorded before it.
//
// A job is forgotten once the configuration no longer has it, and is new if
// it comes back. The package sees it go even when nothing else needs the
// package: the host configures it without the entry before stopping it, and
// an apply that needs it again first starts it on the generation before. Only
// a job that `config apply --offline` both took out and put back goes on from
// where it was.
const (
	deliveriesNS = "schedule.deliveries"
	cursorKey    = "cursor"
	startsKey    = "starts"
)

// places is what the namespace holds.
type places struct {
	// cursor is the last sequence read, for every job.
	cursor uint64
	// starts has each job that takes deliveries, by startKey, in enabled
	// scopes and disabled ones: a disabled scope's keep what they had.
	starts map[string]uint64
}

// startKey names a job in its scope. An entry moved to another scope is new
// there: what that scope was sent before the move wasn't for its jobs.
func startKey(scope domain.ID, namespace, job string) string {
	return digest(string(scope), namespace, job)[:40]
}

// takesDeliveries reports whether code-host events trigger the job.
func (j Job) takesDeliveries() bool { return j.On != nil && len(j.On.Events) > 0 }

// placesInTx are the places as of entries, the configuration's: a job it has
// for the first time starts after latest, the log's latest sequence.
func placesInTx(tx storage.Tx, entries []Entry, latest uint64) (stored, now places, err error) {
	read := func(key string, v any) (bool, error) {
		raw, err := tx.Get(deliveriesNS, key)
		if errors.Is(err, storage.ErrNotFound) {
			return false, nil
		}
		return err == nil && json.Unmarshal(raw, v) == nil, err
	}
	begun, err := read(cursorKey, &stored.cursor)
	if err != nil {
		return stored, now, err
	}
	recorded, err := read(startsKey, &stored.starts)
	if err != nil {
		return stored, now, err
	}
	now = places{cursor: latest, starts: map[string]uint64{}}
	for _, e := range entries {
		for _, j := range e.Settings.Jobs {
			if !j.takesDeliveries() {
				continue
			}
			key := startKey(e.Scope, e.Settings.Namespace, j.Name)
			start, known := stored.starts[key]
			if begun && !recorded {
				// A version that kept only the cursor ran these jobs, and
				// they go on from it.
				start, known = stored.cursor, true
			}
			if begun && known {
				now.starts[key], now.cursor = start, stored.cursor
			} else {
				now.starts[key] = latest
			}
		}
	}
	return stored, now, nil
}

// put stores what changed since stored.
func (p places) put(tx storage.Tx, stored places) error {
	if stored.starts == nil || !maps.Equal(p.starts, stored.starts) {
		raw, _ := json.Marshal(p.starts)
		if err := tx.Put(deliveriesNS, startsKey, raw); err != nil {
			return err
		}
	}
	if stored.starts != nil && p.cursor == stored.cursor {
		return nil
	}
	raw, _ := json.Marshal(p.cursor)
	return tx.Put(deliveriesNS, cursorKey, raw)
}
