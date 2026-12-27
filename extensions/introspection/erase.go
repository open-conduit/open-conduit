package introspection

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

var _ extension.WorkEraser = (*Extension)(nil)

// erasedTitle is the title of a report or a fix whose words were erased, and a
// note's text, for the lists that show one.
const erasedTitle = "Erased"

// EraseWork takes what the Work's agents wrote out of its reports, notes and
// fixes, and out of the report or fix the Work itself was for. Each is still
// listed, with its kind, its time and whether it was handled.
func (x *Extension) EraseWork(ctx context.Context, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
	if x.host.Store == nil {
		return nil, nil
	}
	return Erase(ctx, x.host.Store, x.host.Now, e)
}

// Erase is EraseWork on a store. It returns the keys of the Work's reports and
// fixes, whose Events carry the same words.
func Erase(ctx context.Context, store storage.Store, now func() time.Time, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
	work := string(e.Work)
	its := map[domain.CorrelationKey]bool{}
	for _, k := range e.Keys {
		its[k] = true
	}
	on := map[domain.CorrelationKey]bool{}
	if err := storage.EditJSON(ctx, store, now, Namespace, "report/", func(_ string, r *Report) bool {
		resolved := r.Resolution != nil && r.Resolution.Work == work
		if resolved {
			r.Resolution.Summary, r.Resolution.Link = "", ""
		}
		if r.Work != work && !its[r.Key] {
			return resolved
		}
		on[r.Key] = true
		r.Title, r.Body = erasedTitle, ""
		return true
	}); err != nil {
		return nil, err
	}
	if err := storage.EditJSON(ctx, store, now, FixNamespace, "fix/", func(_ string, f *Fix) bool {
		if f.Work != work && !its[f.Key] {
			return false
		}
		on[f.Key] = true
		f.Title, f.Body = erasedTitle, ""
		return true
	}); err != nil {
		return nil, err
	}
	for _, kind := range []string{NoteCorrection, NoteProblem} {
		if err := storage.EditJSON(ctx, store, now, NotesNamespace, kind+"/", func(_ string, n *Note) bool {
			if n.Work != work {
				return false
			}
			n.Body = erasedTitle
			if n.Origin != nil {
				n.Origin.Title, n.Origin.Ref, n.Origin.Link, n.Origin.Requester = "", "", "", ""
			}
			return true
		}); err != nil {
			return nil, err
		}
	}
	return slices.Collect(maps.Keys(on)), storage.EditJSON(ctx, store, now, HandledNamespace, "handled/", func(_ string, h *handledNote) bool {
		if h.Work != work || h.Summary == "" {
			return false
		}
		h.Summary = ""
		return true
	})
}
