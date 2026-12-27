package cli

import (
	"flag"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
	"github.com/open-conduit/open-conduit/internal/cli/spend"
)

const spendUsage = "expected spend [--days N | --months N] [--top N] [--json], with up to 366 days or 12 months, and a top of up to 100, or spend --person KIND:ID [--json], such as github:octocat"

// spend prints what the agents' turns used and cost, by model and then by day or
// month, and how much of each budget is used, or with --top the Work and the runs
// that cost the most, or with --person only what one person has used of theirs.
func (o *operator) spend(args []string) int {
	f := newFlags("spend")
	days, months, top := f.fs.Int("days", 0, ""), f.fs.Int("months", 0, ""), f.fs.Int("top", 0, "")
	person, asJSON := f.fs.String("person", "", ""), f.fs.Bool("json", false, "")
	pos, err := f.parse(args)
	set := map[string]bool{}
	f.fs.Visit(func(x *flag.Flag) { set[x.Name] = true })
	switch {
	case err != nil, len(pos) != 0, set["days"] && set["months"],
		set["person"] && (!extension.ValidPerson(*person) || set["days"] || set["months"] || set["top"]),
		set["days"] && (*days < 1 || *days > 366), set["months"] && (*months < 1 || *months > 12),
		set["top"] && (*top < 1 || *top > 100):
		return usageError(o.errOut, spendUsage)
	case !set["days"] && !set["months"]:
		*days = 30
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	itself := func(id string) string { return id }
	if set["person"] {
		out, err := c.UsagePerson(cx, *person)
		if err != nil || *asJSON {
			return o.emit(out, err)
		}
		text := strings.TrimPrefix(budgetText(spend.Budgets(out.Budgets, itself)), "\n")
		if text == "" {
			text = "no budget is on " + runview.Printable(*person) + "'s own use\n"
		}
		fmt.Fprint(o.out, text)
		return 0
	}
	from, to := spend.Window(o.now(), *days, *months)
	if !set["top"] {
		out, err := c.Usage(cx, from, to)
		if err != nil || *asJSON {
			return o.emit(out, err)
		}
		fmt.Fprint(o.out, spendText(spend.New(out, *months > 0))+budgetText(spend.Budgets(out.Budgets, itself)))
		return 0
	}
	out, err := c.UsageTop(cx, from, to, *top)
	if err != nil || *asJSON {
		return o.emit(out, err)
	}
	fmt.Fprint(o.out, spendTopText(spend.New(out, *months > 0)))
	return 0
}

// spendCells are the headings of a total's figures, and its figures. The kinds of
// cost that nothing in the report has are left out.
func spendCells(r spend.Report) (head []string, cells func(spend.Total) []string) {
	cost := []struct {
		label string
		of    func(spend.Total) spend.Money
	}{{spend.MeteredLabel, func(t spend.Total) spend.Money { return t.Metered }}, {spend.PlanLabel, func(t spend.Total) spend.Money { return t.Plan }}, {spend.UnknownLabel, func(t spend.Total) spend.Money { return t.Unknown }}}
	head = []string{"TURNS", "INPUT", "CACHED", "OUTPUT"}
	for _, c := range cost {
		if c.of(r.Total).Reported {
			head = append(head, strings.ToUpper(c.label))
		}
	}
	return head, func(t spend.Total) []string {
		out := []string{fmt.Sprint(t.Turns), t.Input.String(), t.Cached.String(), t.Output.String()}
		for _, c := range cost {
			if c.of(r.Total).Reported {
				out = append(out, c.of(t).String())
			}
		}
		return out
	}
}

// spendName is the most of a Work's name the command prints.
const spendName = 48

// spendTopText is the Work and the runs that cost the most, each with its ID last,
// for the commands that read them.
func spendTopText(r spend.Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s to %s, in UTC days\n", r.From, r.To)
	if len(r.Work) == 0 {
		b.WriteString("\nno turn reported tokens or a cost\n")
	} else {
		head, cells := spendCells(r)
		for _, list := range []struct {
			title string
			items []spend.Item
		}{{"WORK", r.Work}, {"RUN", r.Runs}} {
			rows := [][]string{append(append([]string{list.title, "MODEL"}, head...), "ID")}
			for _, i := range list.items {
				i.Name = strings.TrimSpace(runview.Fit(i.Name, spendName))
				rows = append(rows, append(append([]string{i.Label(), runview.Printable(strings.Join(i.Models, ", "))}, cells(i.Total)...), i.ID))
			}
			b.WriteString("\n" + columns(rows, 2, len(head)))
		}
		b.WriteString("\nopen-conduit runs get ID shows a run, and open-conduit runs log ID --transcript what its agent did.\n")
	}
	if notes := r.Notes(); len(notes) > 0 {
		b.WriteString("\n" + strings.Join(notes, "\n") + "\n")
	}
	return b.String()
}

// spendText is the report as the command prints it.
func spendText(r spend.Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s to %s, in UTC days\n", r.From, r.To)
	if len(r.Models) == 0 {
		b.WriteString("\nno turn reported tokens or a cost\n")
	} else {
		head, cells := spendCells(r)
		rows := [][]string{append([]string{"MODEL"}, head...)}
		for _, m := range r.Models {
			rows = append(rows, append([]string{runview.Printable(m.Model)}, cells(m.Total)...))
		}
		if len(r.Models) > 1 {
			rows = append(rows, append([]string{spend.AllModels}, cells(r.Total)...))
		}
		b.WriteString("\n" + columns(rows, 1, len(head)))
		period := "DAY"
		if r.Months {
			period = "MONTH"
		}
		rows = [][]string{append([]string{period, "MODEL"}, head...)}
		for _, p := range r.Periods {
			name := p.Name
			for _, m := range p.Rows {
				rows = append(rows, append([]string{name, runview.Printable(m.Model)}, cells(m.Total)...))
				name = ""
			}
		}
		b.WriteString("\n" + columns(rows, 2, len(head)))
	}
	if notes := r.Notes(); len(notes) > 0 {
		b.WriteString("\n" + strings.Join(notes, "\n") + "\n")
	}
	return b.String()
}

// budgetText is the budgets as the command prints them, beneath the report.
func budgetText(budgets []spend.Budget) string {
	if len(budgets) == 0 {
		return ""
	}
	rows, figures := [][]string{{"BUDGET NOW", "RESETS", "FOR", "USED", "OF LIMIT"}}, 2
	unpriced := spend.Unpriced(budgets)
	if unpriced {
		rows[0], figures = append(rows[0], strings.ToUpper(spend.UnpricedLabel)), 3
	}
	for _, b := range budgets {
		limit, resets := runview.Printable(b.Limit), b.Resets
		for _, r := range b.Rows {
			name := runview.Printable(r.For)
			if utf8.RuneCountInString(name) > budgetNameWidth {
				name = runview.Fit(name, budgetNameWidth)
			}
			row := []string{limit, resets, name, r.Used, r.Share}
			if unpriced {
				row = append(row, r.Unpriced)
			}
			rows = append(rows, row)
			limit, resets = "", ""
		}
	}
	return "\n" + columns(rows, 3, figures) + "\n" + strings.Join(spend.BudgetNotes(budgets), "\n") + "\n"
}

// budgetNameWidth is the most of a Work's title that budgetText prints.
const budgetNameWidth = 48

// columns lines rows up: the first so many columns are words, the next so many
// are figures, which end together, and any after them are words.
func columns(rows [][]string, words, figures int) string {
	var width []int
	for _, row := range rows {
		for i, c := range row {
			if i == len(width) {
				width = append(width, 0)
			}
			width[i] = max(width[i], utf8.RuneCountInString(c))
		}
	}
	var b strings.Builder
	for _, row := range rows {
		var line strings.Builder
		for i, c := range row {
			pad := strings.Repeat(" ", width[i]-utf8.RuneCountInString(c))
			if i > 0 {
				line.WriteString("  ")
			}
			if i < words || i >= words+figures {
				line.WriteString(c + pad)
			} else {
				line.WriteString(pad + c)
			}
		}
		b.WriteString(strings.TrimRight(line.String(), " ") + "\n")
	}
	return b.String()
}
