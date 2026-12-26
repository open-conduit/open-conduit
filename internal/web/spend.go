package web

import (
	"net/http"

	"github.com/open-conduit/open-conduit/internal/cli/spend"
)

// The Spend page says what the agents' turns used and cost: by model, then by
// day or month, as the spend command does.

const (
	spendDays   = 30
	spendMonths = 12
)

// spendColumn is a kind of cost that some turn on the page has.
type spendColumn struct {
	Label string
	Of    func(spend.Total) spend.Money
}

type spendView struct {
	spend.Report
	// Costs are the kinds of cost there are figures for.
	Costs []spendColumn
}

func (s *Server) spendPage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	days, months := spendDays, 0
	if r.URL.Query().Get("per") == "month" {
		days, months = 0, spendMonths
	}
	from, to := spend.Window(s.opts.Now(), days, months)
	p := &page{Title: "Spend", Nav: "spend", Tab: "spend"}
	used, err := s.src.Usage(ctx, from, to)
	if err != nil {
		p.Err = errText(err)
		used.From, used.To = from, to
	}
	v := spendView{Report: spend.New(used, months > 0)}
	for _, c := range []spendColumn{
		{spend.MeteredLabel, func(t spend.Total) spend.Money { return t.Metered }},
		{spend.PlanLabel, func(t spend.Total) spend.Money { return t.Plan }},
		{spend.UnknownLabel, func(t spend.Total) spend.Money { return t.Unknown }},
	} {
		if c.Of(v.Total).Reported {
			v.Costs = append(v.Costs, c)
		}
	}
	s.render(w, r, "spend", p, v)
}
