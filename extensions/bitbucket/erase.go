package bitbucket

import (
	"context"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

var _ extension.WorkEraser = (*Extension)(nil)

// EraseWork takes what the Work wrote out of the records of its comments.
func (x *Extension) EraseWork(ctx context.Context, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
	if x.h.Store == nil {
		return nil, nil
	}
	var configured []string
	for _, s := range x.list() {
		configured = append(configured, s.src.Settings.Namespace)
	}
	for _, source := range e.Sources(configured...) {
		if err := NewOutbox(x.h.Store, Settings{Namespace: source}, x.now).Erase(ctx, e.Work); err != nil {
			return nil, err
		}
	}
	return nil, nil
}
