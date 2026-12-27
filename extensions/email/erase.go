package email

import (
	"context"
	"errors"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

var _ extension.WorkEraser = (*Extension)(nil)

// EraseWork takes who wrote, to whom and what out of the log of the Work's
// mail, and out of the messages it sent. That each came or went, when, and its
// Message-ID stay, so an answer still finds its thread and nothing is taken in
// or sent twice; a message still to send never will be.
//
// A thread may be several pieces of Work's, so a message goes with its Event:
// one the host has erased, or one that no Work took, which the keys it returns
// have the host erase too.
func (x *Extension) EraseWork(ctx context.Context, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
	if x.h.Store == nil {
		return nil, nil
	}
	var eventsOn []domain.CorrelationKey
	entries := map[string]*entry{}
	for _, entry := range x.list() {
		entries[entry.namespace] = entry
	}
	configured := make([]string, 0, len(entries))
	for namespace := range entries {
		configured = append(configured, namespace)
	}
	for _, source := range e.Sources(configured...) {
		var threads []string
		for _, k := range e.Keys {
			if id, ok := ParseThreadKey(k.ExternalID); ok && k.Source == source {
				threads = append(threads, id)
				eventsOn = append(eventsOn, k)
			}
		}
		if err := x.eraseMail(ctx, source, entries[source], e.Work, threads); err != nil {
			return nil, err
		}
	}
	return eventsOn, nil
}

// eraseMail is EraseWork in one entry's log; of is nil for an entry the
// config no longer has.
func (x *Extension) eraseMail(ctx context.Context, namespace string, of *entry, work domain.ID, threads []string) error {
	if of != nil {
		// A message being sent writes its record once it has gone.
		of.sending.Lock()
		defer of.sending.Unlock()
	}
	b := newBook(namespace)
	acknowledged := map[string]bool{} // the acknowledgements of erased messages
	for _, id := range threads {
		var mail []string
		all := true
		if err := storage.View(ctx, x.h.Store, x.now(), func(tx storage.Tx) error {
			mail, all = nil, true
			t, _, err := get[thread](tx, b.ns, "thread/"+id)
			if err != nil {
				return err
			}
			for _, name := range t.Messages {
				at, found, err := get[string](tx, b.ns, "at/"+name)
				if err != nil {
					return err
				}
				if !found {
					continue
				}
				gone, err := erased(tx, namespace, name)
				if err != nil {
					return err
				}
				if all = all && gone; gone {
					mail = append(mail, at)
					acknowledged["told/"+name] = true
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if err := storage.EditJSONKeys(ctx, x.h.Store, x.now, b.ns, mail, func(_ string, r *record) bool {
			r.erase()
			return true
		}); err != nil {
			return err
		}
		if !all {
			continue // the thread's subject and people are other Work's too
		}
		if err := x.h.Store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error { return b.eraseThread(tx, id) }); err != nil {
			return err
		}
	}
	return storage.EditJSON(ctx, x.h.Store, x.now, b.ns, "out/", func(_ string, o *outgoing) bool {
		return !o.Erased && (o.Work == work || acknowledged[o.ID]) && o.erase()
	})
}

// erased says whether a message goes: the host has erased its Event, or no Work
// took it.
func erased(tx storage.Tx, namespace, message string) (bool, error) {
	a, err := tx.EventByDelivery(namespace, "message/"+message)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil // the host has yet to take it
	}
	return a.Erased != nil || a.Routed && a.Event.WorkID == "" && a.RoutedWorkID == "", err
}

// eraseThread takes a thread's subject and people out of what is kept to find
// it by them.
func (b book) eraseThread(tx storage.Tx, id string) error {
	t, found, err := get[thread](tx, b.ns, "thread/"+id)
	if err != nil || !found {
		return err
	}
	if t.Subject != "" {
		key := "subject/" + digest(t.Subject)[:32]
		ids, _, err := get[[]string](tx, b.ns, key)
		if err != nil {
			return err
		}
		if ids = slices.DeleteFunc(ids, func(other string) bool { return other == id }); len(ids) == 0 {
			err = tx.Delete(b.ns, key)
		} else {
			err = put(tx, b.ns, key, ids)
		}
		if err != nil {
			return err
		}
	}
	t.Subject, t.People = "", nil
	return put(tx, b.ns, "thread/"+id, t)
}

func (r *record) erase() {
	r.From, r.To, r.Cc, r.Subject, r.Text, r.Files, r.Detail = Person{}, nil, nil, "", "", nil, ""
}

func (o *outgoing) erase() bool {
	o.Erased, o.To, o.Cc, o.Subject, o.Text, o.Raw, o.Detail, o.Digest = true, nil, nil, "", "", nil, "", ""
	if o.State == statePending || o.State == stateAttempted {
		o.State = stateFailed
	}
	return true
}
