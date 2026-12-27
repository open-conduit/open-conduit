package web

import (
	"context"
	"net/http"
	"net/url"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/spend"
)

// The Spend page says how much of each budget is used, then what the agents'
// turns used and cost: by model, then the Work and the runs that cost the most,
// then by day or month, as the spend command does. With a person it says only
// what they have used of their own limits.

const (
	spendDays   = 30
	spendMonths = 12
	// spendTop is how many of the dearest Work, and of the runs, it lists.
	spendTop = 10
)

// spendColumn is a kind of cost that some turn on the page has.
type spendColumn struct {
	Label string
	Of    func(spend.Total) spend.Money
}

type spendView struct {
	spend.Report
	// Person is the one person the page is of, as kind:id, "" for everybody.
	Person string
	// Costs are the kinds of cost there are figures for.
	Costs []spendColumn
	// Budgets are the limits on use, whichever period the page is of.
	Budgets     []spend.Budget
	BudgetNotes []string
	// Unpriced heads the turns the budgets counted nothing for, "" when there
	// are none.
	Unpriced string
	// Tops are the dearest Work, then the dearest runs.
	Tops []spendTopList
}

type spendTopList struct {
	Title, Head string
	Items       []spendTopItem
}

// spendTopItem is a Work or a run, with the page that has its transcript.
type spendTopItem struct {
	spend.Item
	Href string
}

func spendTops(r spend.Report) []spendTopList {
	if len(r.Work) == 0 {
		return nil
	}
	linked := func(items []spend.Item) (out []spendTopItem) {
		for _, i := range items {
			out = append(out, spendTopItem{Item: i, Href: workHref(i.WorkID, i.Run)})
		}
		return out
	}
	return []spendTopList{{"Work that cost the most", "Work", linked(r.Work)}, {"Runs that cost the most", "Run", linked(r.Runs)}}
}

// budgetsIn puts budgets into words on the page, each scope by its name.
func (s *Server) budgetsIn(ctx context.Context, v *spendView, budgets []client.UsageBudget) {
	if len(budgets) == 0 {
		return
	}
	// Without the scopes, each is called by its ID.
	scopes, _ := listAll(ctx, url.Values{"limit": {"200"}}, s.src.Scopes)
	v.Budgets = spend.Budgets(budgets, scopeNamer(scopes))
	v.BudgetNotes = spend.BudgetNotes(v.Budgets)
	if spend.Unpriced(v.Budgets) {
		v.Unpriced = spend.UnpricedLabel
	}
}

func (s *Server) spendPage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	if person := r.URL.Query().Get("person"); person != "" {
		p := &page{Title: "Spend by " + person, Nav: "spend", Tab: "spend"}
		used, err := s.src.UsagePerson(ctx, person)
		if err != nil {
			p.Err = errText(err)
		}
		v := spendView{Person: person}
		s.budgetsIn(ctx, &v, used.Budgets)
		s.render(w, r, "spend", p, v)
		return
	}
	days, months := spendDays, 0
	if r.URL.Query().Get("per") == "month" {
		days, months = 0, spendMonths
	}
	from, to := spend.Window(s.opts.Now(), days, months)
	p := &page{Title: "Spend", Nav: "spend", Tab: "spend"}
	used, err := s.src.UsageTop(ctx, from, to, spendTop)
	if err != nil {
		p.Err = errText(err)
		used.From, used.To = from, to
	}
	v := spendView{Report: spend.New(used, months > 0)}
	s.budgetsIn(ctx, &v, used.Budgets)
	v.Tops = spendTops(v.Report)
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
