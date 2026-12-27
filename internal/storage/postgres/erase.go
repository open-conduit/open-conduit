package postgres

import (
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Erasing rewrites the rows. What a row said before stays in the table's file,
// the server's WAL and its snapshots until the server's own vacuum, log
// recycling and retention have passed it.

// EraseEvent implements storage.Tx.
func (t *transaction) EraseEvent(id domain.ID, by domain.Erasure) error {
	a, err := t.Event(id)
	if err != nil {
		return err
	}
	if !storage.ValidErasure(by) || !a.Routed {
		return storage.ErrInvalid
	}
	if a.Erased != nil {
		return nil
	}
	a = storage.ErasedEvent(a, by)
	if !a.Retired {
		return t.writeEvent(a, false)
	}
	b, err := encode(a)
	if err != nil {
		return err
	}
	_, err = t.exec("UPDATE event_tombstones SET record=$2 WHERE id=$1", string(id), b)
	return err
}

// endedWork is the Work named, refused unless it has ended and by can mark it.
func (t *transaction) endedWork(id domain.ID, by domain.Erasure) (domain.Work, error) {
	w, err := t.Work(id)
	if err != nil {
		return w, err
	}
	if !storage.ValidErasure(by) || !w.State.Terminal() {
		return w, storage.ErrInvalid
	}
	return w, nil
}

// EraseWork implements storage.Tx.
func (t *transaction) EraseWork(id domain.ID, by domain.Erasure) error {
	w, err := t.endedWork(id, by)
	if err != nil || w.Erased != nil {
		return err
	}
	return t.writeWork(storage.ErasedWork(w, by), true)
}

// EraseExecution implements storage.Tx.
func (t *transaction) EraseExecution(id domain.ID, by domain.Erasure) error {
	x, err := t.Execution(id)
	if err != nil {
		return err
	}
	if _, err = t.endedWork(x.WorkID, by); err != nil || x.Erased != nil {
		return err
	}
	return t.writeExecution(storage.ErasedExecution(x, by), true)
}

// EraseWait implements storage.Tx.
func (t *transaction) EraseWait(id domain.ID, by domain.Erasure) error {
	w, err := t.Wait(id)
	if err != nil {
		return err
	}
	if _, err = t.endedWork(w.WorkID, by); err != nil || w.Erased != nil {
		return err
	}
	b, err := encode(storage.ErasedWait(w, by))
	if err != nil {
		return err
	}
	_, err = t.exec("UPDATE waits SET record=$2 WHERE id=$1", string(id), b)
	return err
}
