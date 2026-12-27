package tracker

import (
	"context"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

var _ extension.WorkEraser = (*Extension)(nil)

// EraseWork takes what the Work wrote out of the records of its comments.
func (x *Extension) EraseWork(ctx context.Context, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
	if x.h.Store == nil {
		return nil, nil
	}
	var configured []string
	for _, s := range x.list() {
		configured = append(configured, s.settings.Namespace)
	}
	for _, source := range e.Sources(configured...) {
		o := Outbox{Store: x.h.Store, Now: x.now, Namespace: projectionNamespace(Settings{Type: x.k.Type, Namespace: source})}
		if err := o.Erase(ctx, e.Work); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// Erase takes the text out of the records of a Work's items. Each keeps what
// it was published as, so it isn't written again; one that wasn't written
// never will be.
func (o *Outbox) Erase(ctx context.Context, work domain.ID) error {
	return storage.EditJSON(ctx, o.Store, o.now, o.Namespace, "intent/", func(_ string, r *outboxRecord) bool {
		if r.Work != work || r.Erased {
			return false
		}
		r.Erased, r.Body, r.BodyDigest = true, "", ""
		if r.State != StatePosted {
			r.State = StateRefused
		}
		return true
	})
}
