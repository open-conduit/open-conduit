package reference

import (
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// EraseEvent implements storage.Tx.
func (t *transaction) EraseEvent(id domain.ID, by domain.Erasure) error {
	a, err := t.Event(id)
	if err != nil {
		return err
	}
	if !storage.ValidErasure(by) || !a.Routed {
		return storage.ErrInvalid
	}
	if a = storage.ErasedEvent(a, by); a.Retired {
		t.data.Retired[id] = a
	} else {
		t.data.Events[id] = a
	}
	return nil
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
	if err != nil {
		return err
	}
	t.data.Works[id] = storage.ErasedWork(w, by)
	return nil
}

// EraseExecution implements storage.Tx.
func (t *transaction) EraseExecution(id domain.ID, by domain.Erasure) error {
	x, err := t.Execution(id)
	if err != nil {
		return err
	}
	if _, err = t.endedWork(x.WorkID, by); err != nil {
		return err
	}
	t.data.Executions[id] = storage.ErasedExecution(x, by)
	return nil
}

// EraseWait implements storage.Tx.
func (t *transaction) EraseWait(id domain.ID, by domain.Erasure) error {
	w, err := t.Wait(id)
	if err != nil {
		return err
	}
	if _, err = t.endedWork(w.WorkID, by); err != nil {
		return err
	}
	t.data.Waits[id] = storage.ErasedWait(w, by)
	return nil
}
