package claudecode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

var _ extension.WorkEraser = (*Extension)(nil)

// taskedPrefix keys the tasks each Work had, whose own records go once it
// ends: the Events of their ends are on their keys, which no Work owns.
const taskedPrefix = "tasked/"

func taskedKey(work domain.ID, task string) string {
	return taskedPrefix + hashKey(string(work)) + "/" + task
}

// EraseWork removes what Claude Code has of the Work: what its next turn would
// go on from, its sessions' transcripts, its background tasks' logs and its
// private directory. It returns the keys of its tasks' Events.
func (x *Extension) EraseWork(ctx context.Context, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
	eventsOn, err := x.exec.EraseWork(ctx, e.Work)
	if err != nil {
		return nil, err
	}
	x.mu.Lock()
	log, ok := x.log.(interface {
		Rewrite(func([]byte) []byte) error
	})
	x.mu.Unlock()
	if !ok {
		return eventsOn, nil
	}
	ids := []string{string(e.Work)}
	for _, id := range e.Executions {
		ids = append(ids, string(id))
	}
	return eventsOn, log.Rewrite(func(line []byte) []byte { return sdk.EraseLine(line, ids) })
}

// errTaskRuns is why an erasure is left going: a task of the Work's has been
// told to stop and hasn't yet.
var errTaskRuns = errors.New("claude code: a background task of the work is still running")

// EraseWork is Extension.EraseWork without the log. The Work has ended, so
// what the housekeeping does for one that has comes first.
func (e *Executor) EraseWork(ctx context.Context, work domain.ID) (eventsOn []domain.CorrelationKey, err error) {
	if _, err = e.Maintain(ctx); err != nil {
		return nil, err
	}
	if _, err = e.SweepTasks(ctx); err != nil {
		return nil, err
	}
	var sessions []modelprovider.Session
	if err = storage.View(ctx, e.o.Store, e.o.Now(), func(tx storage.Tx) error {
		eventsOn = nil
		left, err := e.workTasksInTx(tx, work)
		if err != nil {
			return err
		}
		if len(left) > 0 {
			return errTaskRuns // or its end is only now announced, and the next pass releases it
		}
		had, err := tx.List(e.o.Namespace, taskedKey(work, ""))
		if err != nil {
			return err
		}
		for _, row := range had {
			eventsOn = append(eventsOn, taskRecord{ID: strings.TrimPrefix(row.Key, taskedKey(work, ""))}.key())
		}
		sessions, err = modelprovider.Sessions(tx, e.o.Namespace, work)
		return err
	}); err != nil {
		return nil, err
	}
	var errs []error
	for _, s := range sessions {
		// A transcript and the directory beside it, then what claude files
		// under a session's ID in directories of their own (its todos, the
		// files it changed, its debug log).
		errs = append(errs, s.RemoveFiles("projects/*/{id}*", "*/{id}*"))
	}
	return eventsOn, errors.Join(append(errs,
		os.RemoveAll(filepath.Join(e.o.StateDir, "work", hashKey(string(work)))),
		os.RemoveAll(filepath.Join(e.o.StateDir, "runs", hashKey("attach/"+string(work)))))...)
}
