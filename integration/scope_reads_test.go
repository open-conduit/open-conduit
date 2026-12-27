package integration_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/storage"
)

// TestRemovingAScopeReadsOnlyItsOpenWork: whether a scope may be removed, or
// moved under another, is asked of its own unfinished Work, not of the
// thousands there have been. It is refused while there is some, naming it,
// and goes through once there is none. The same check on a store that reads
// every Work fails the bound.
func TestRemovingAScopeReadsOnlyItsOpenWork(t *testing.T) {
	h := newManagementHarnessWith(t, grantsConfig, nil)
	ctx := context.Background()
	const finished, open = 3000, 7
	put := func(fn func(storage.Tx) error) {
		t.Helper()
		if err := h.store.Transact(ctx, storage.Guard{Now: h.clock.Now()}, fn); err != nil {
			t.Fatal(err)
		}
	}
	cancel := func(tx storage.Tx, id domain.ID) error {
		w, err := tx.Work(id)
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		return tx.PutWork(w, w.Revision)
	}
	openID := func(i int) domain.ID { return domain.ID(fmt.Sprintf("open/%d", i)) }
	put(func(tx storage.Tx) error {
		for i := range finished {
			w := domain.Work{ID: domain.ID(fmt.Sprintf("done/%04d", i)), Kind: "test.task", ScopeID: "team-a", State: domain.WorkReady}
			if i%2 == 0 {
				w.ScopeID = "team-b"
			}
			if err := tx.PutWork(w, 0); err != nil {
				return err
			}
			if err := cancel(tx, w.ID); err != nil {
				return err
			}
		}
		// The last made is first by ID, as the refusal lists them.
		for i := open - 1; i >= 0; i-- {
			if err := tx.PutWork(domain.Work{ID: openID(i), Kind: "test.task", ScopeID: "team-b", State: domain.WorkReady}, 0); err != nil {
				return err
			}
		}
		return tx.PutWork(domain.Work{ID: "elsewhere", Kind: "test.task", ScopeID: "team-a", State: domain.WorkReady}, 0)
	})

	read, scan := 0, false
	registry := config.Registry{Executors: map[string]extension.Executor{"fixture": h.executor}, Handlers: map[string]bool{"manual": true}}
	configs, err := management.OpenConfig(ctx, workReads{h.store, &read, &scan}, h.clock.Now, registry, h.configPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(text string) error {
		t.Helper()
		s, err := configs.Validate([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		_, generation := configs.Current()
		read = 0
		_, _, err = configs.Apply(ctx, []byte(text), s.FileHash, generation, nil)
		return err
	}
	at := strings.LastIndex(grantsConfig, `, {"id": "team-b"`)
	without := grantsConfig[:at] + "]}"
	moved := strings.Replace(grantsConfig, `"name": "team-b", `, `"name": "team-b", "parent": "team-a", `, 1)
	if moved == grantsConfig {
		t.Fatal("team-b wasn't moved")
	}
	for name, text := range map[string]string{"removing": without, "moving": moved} {
		for _, scan = range []bool{false, true} {
			var inUse *management.ScopeInUseError
			if err := apply(text); !errors.As(err, &inUse) || inUse.Scope != "team-b" || len(inUse.Work) != open || inUse.Work[0] != openID(0) || inUse.Work[open-1] != openID(open-1) {
				t.Fatalf("%s a scope with open Work: %v", name, err)
			}
			if over := read > open; over != scan {
				t.Errorf("%s a scope read %d Work (every Work read: %v), want at most its %d open", name, read, scan, open)
			}
		}
	}
	scan = false
	put(func(tx storage.Tx) error {
		for i := range open {
			if err := cancel(tx, openID(i)); err != nil {
				return err
			}
		}
		return nil
	})
	if err := apply(without); err != nil || read != 0 {
		t.Fatalf("removing a scope whose Work has finished: %v, having read %d Work", err, read)
	}
}
