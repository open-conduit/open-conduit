package github

import (
	"context"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

var _ extension.WorkEraser = (*Extension)(nil)

// EraseWork takes what the Work posted out of the records of its comments,
// reviews and issues. Each keeps the ID GitHub gave it, so nothing is posted
// again; one that never went out never will.
func (x *Extension) EraseWork(ctx context.Context, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
	x.mu.Lock()
	t := x.tools
	x.mu.Unlock()
	store := x.svc().Store
	if store == nil {
		return nil, nil
	}
	var configured []string
	for _, entry := range x.list() {
		configured = append(configured, entry.projector.o.Settings.Namespace)
	}
	var namespaces []string
	for _, source := range e.Sources(configured...) {
		namespaces = append(namespaces, projectionNamespace(digest(source)))
	}
	if t != nil {
		kept, err := t.grantsKept(ctx, true)
		if err != nil {
			return nil, err
		}
		for _, g := range kept {
			namespaces = append(namespaces, projectionNamespace(g.digest()))
		}
	}
	for _, ns := range namespaces {
		if err := storage.EditJSON(ctx, store, x.now, ns, "intent/", func(_ string, r *intentRecord) bool {
			if r.Work != e.Work || r.Erased {
				return false
			}
			r.erase()
			return true
		}); err != nil {
			return nil, err
		}
		if err := storage.EditJSON(ctx, store, x.now, ns, "issue-intent/", func(_ string, r *issueRecord) bool {
			if r.Work != e.Work || r.Erased {
				return false
			}
			r.erase()
			return true
		}); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// projectionNamespace holds a projector's records: those of the entry whose
// namespace, or of the grant whose identity, of is the digest.
func projectionNamespace(of string) string { return "github.projection." + of[:16] }

func (r *intentRecord) erase() {
	r.Erased, r.Body, r.Review, r.BodyDigest = true, "", nil, ""
	if r.State != intentPosted {
		r.State = intentRefused // and with no body, no pass tries it again
	}
}

func (r *issueRecord) erase() {
	r.Erased, r.Title, r.Body, r.Labels = true, "", "", nil
	if r.State != intentPosted {
		r.State = intentRefused
	}
}
