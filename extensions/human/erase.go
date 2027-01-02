package human

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

var _ extension.WorkEraser = (*Extension)(nil)

// EraseWork takes what was asked and answered, and by whom, out of the Work's
// asks. That each was asked, when, and how it ended stays.
func (x *Extension) EraseWork(ctx context.Context, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
	return Erase(ctx, x.host.Store, x.host.Now(), e.Work)
}

// Erase is EraseWork on a store. It returns the keys of the asks' own Events:
// the request's, and its answers'.
func Erase(ctx context.Context, store storage.Store, now time.Time, work domain.ID) (eventsOn []domain.CorrelationKey, err error) {
	err = store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		eventsOn = nil
		asks, err := workAsks(tx, work)
		if err != nil {
			return err
		}
		for _, a := range asks {
			// How it ended is read from its answer's Event, which goes too.
			if err = settle(tx, a.ID, now, &SyncResult{}); err != nil {
				return err
			}
			if a, err = getAsk(tx, a.ID); err != nil {
				return err
			}
			if err = putAsk(tx, a.erased()); err != nil {
				return err
			}
			eventsOn = append(eventsOn, a.Key(), RequestKey(a.ID))
		}
		grants, err := tx.List(Namespace, "grant/"+string(work)+"/")
		if err != nil {
			return err
		}
		for _, row := range grants {
			var g Grant
			if err = json.Unmarshal(row.Value, &g); err != nil {
				return err
			}
			g.Responder = keptResponder(g.Responder)
			b, err := json.Marshal(g)
			if err = errors.Join(err, tx.Put(Namespace, row.Key, b)); err != nil {
				return err
			}
		}
		return nil
	})
	return eventsOn, err
}

// erased is a without anyone's words.
func (a Ask) erased() Ask {
	a.Question, a.Options, a.Context, a.Subject = "", nil, "", ""
	a.Wants, a.Fields, a.Input, a.Confirm = "", nil, "", ""
	if a.Answer != nil {
		answer := a.Answer.erased()
		a.Answer = &answer
	}
	next := a.Next
	a.Next = nil
	for _, n := range next {
		a.Next = append(a.Next, n.erased())
	}
	late := a.Late
	a.Late = nil
	for _, g := range late {
		a.Late = append(a.Late, g.erased())
	}
	return a
}

func (g Given) erased() Given {
	g.Answer, g.Responder = "", keptResponder(g.Responder)
	return g
}

// keptResponder is who answered when that was an operator, and "" for a person
// outside.
func keptResponder(who string) string {
	if strings.HasPrefix(who, domain.OperatorActor) {
		return who
	}
	return ""
}
