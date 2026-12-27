package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/storage"
)

// EraseWork removes what codex has of ended Work: what its next turn would go
// on from, its threads' session files and its private directory.
func (e *Executor) EraseWork(ctx context.Context, work domain.ID) error {
	if err := e.Maintain(ctx); err != nil {
		return err
	}
	var threads []modelprovider.Session
	if err := storage.View(ctx, e.o.Store, e.o.Now(), func(tx storage.Tx) (err error) {
		threads, err = modelprovider.Sessions(tx, Name, work)
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, t := range threads {
		errs = append(errs, t.RemoveFiles("sessions/*/*/*/rollout-*-{id}.jsonl", "archived_sessions/rollout-*-{id}.jsonl"))
	}
	if err := os.Remove(e.threadPath(work)); !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	return errors.Join(append(errs, os.RemoveAll(filepath.Join(e.o.StateDir, "work", executionKey(work))))...)
}
