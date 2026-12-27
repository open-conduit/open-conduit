package antigravity

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/storage"
)

// EraseWork removes what the CLI has of ended Work: what its next turn would
// go on from, its conversations and its private directory.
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
		// SQLite keeps what it last wrote in files beside the database.
		errs = append(errs, t.RemoveFiles(conversationsDir+"/{id}.db*"))
	}
	return errors.Join(append(errs, os.RemoveAll(filepath.Join(e.o.StateDir, "work", executionKey(work))))...)
}
