package web

import (
	"net/http"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// attentionData is Needs you: what is blocked on a person.
type attentionData struct {
	// Decisions are open Work waiting for a person to take an action an
	// extension offers, whatever the extension. An action a person may take
	// at any time does not make one (#518).
	Decisions []workView
	// Asks are Work whose last turn asked something of a person and that
	// offers no action for it: it is answered where the agent asked, or on
	// the Work's page.
	Asks []workView
	// Repairs stopped and need one: a failed turn whose retry is exhausted
	// or blocked, or that armed none, or an operator-cancelled turn.
	Repairs []workView
	Held    []workView
	// Watch is not blocked on anyone but worth a look: long waits that
	// nothing is due to end, and waiting Work whose latest turn failed.
	// Idle Work needs nothing however long it has been so.
	Watch    []workView
	Receipts []receiptView
}

// receiptView is a receipt with the Work it was made on, when known.
type receiptView struct {
	receipt
	Href string
}

// watchAfter is how long a Wait goes unchanged before it is worth a look.
const watchAfter = 36 * time.Hour

func attention(works []workView, now time.Time) attentionData {
	var d attentionData
	for _, w := range works {
		if _, ok := w.Awaited(); ok && w.Open() {
			d.Decisions = append(d.Decisions, w)
		} else if w.Disp.Kind == "asked" {
			d.Asks = append(d.Asks, w)
		}
		if w.Disp.Kind == "repair" {
			d.Repairs = append(d.Repairs, w)
		}
		if h := w.Hold; h != nil {
			switch h.Kind {
			// These go on by themselves, so they need nobody. One held for a
			// secret needs somebody to store it, and a person may let one
			// waiting for a place in early.
			case client.HoldUsageLimit, client.HoldOutage, client.HoldCapacity:
			default:
				d.Held = append(d.Held, w)
			}
		}
		waiting := w.Disp.Group == "waiting"
		last := w.Last()
		// A Wait with a time to come ends by itself, such as an answered
		// thread kept open a week for a reply.
		stuck := waiting && now.Sub(w.Disp.Since) > watchAfter && (w.Wait == nil || !parseTime(w.Wait.DueAt).After(now))
		if stuck || waiting && last != nil && last.State == "failed" {
			d.Watch = append(d.Watch, w)
		}
	}
	return d
}

func (s *Server) attentionPage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	p := &page{Title: "Needs you", Nav: "attention"}
	wd := s.cachedWorld(ctx, true)
	if len(wd.Errs) > 0 {
		p.Err = wd.Errs[0]
	}
	d := attention(wd.Works, s.opts.Now())
	names := map[string]string{}
	for _, x := range wd.Works {
		names[x.ID] = workName(x)
	}
	for _, rc := range s.receipts.list(sessionNonce(r.Context())) {
		v := receiptView{receipt: rc}
		if rc.WorkID != "" {
			v.Href = workHref(rc.WorkID, 0)
			n, ok := names[rc.WorkID]
			if !ok {
				// Closed Work is not in the open set; a receipt names
				// it from its record.
				if cw, err := s.src.Work(ctx, rc.WorkID); err == nil {
					n, ok = workName(newWork(cw, nil, nil, s.opts.Now())), true
					names[rc.WorkID] = n
				}
			}
			if ok {
				v.Work = n
			}
		}
		d.Receipts = append(d.Receipts, v)
	}
	needs := s.rows(ctx, r, wd.Scopes).needs(d)
	needs.Unread = wd.Unread
	if s.opts.BarScript != "" {
		// The page is a tab of the Work list, so it shows the others.
		cl, errs := s.closedFor(ctx, parseRunsQuery(nil), 0)
		if p.Err == "" && len(errs) > 0 {
			p.Err = errs[0]
		}
		d := runsView(wd, cl, nil, s.opts.Now(), s.sources(ctx).label)
		needs.Tabs = needsTab(d.tabs(), s.needsYou(ctx), true)
		needs.Start = s.mayStart(ctx)
	}
	s.showView(w, r, p, view{Needs: needs, Unread: len(wd.Errs) > 0 && len(wd.Works) == 0})
}
