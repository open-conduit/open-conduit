package cli

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
)

// planUsage prints how much of each account's plan is used, a line for each
// and the bindings on it beneath.
func (o *operator) planUsage(args []string) int {
	f := newFlags("plan-usage")
	asJSON := f.fs.Bool("json", false, "")
	if pos, err := f.parse(args); err != nil || len(pos) != 0 {
		return usageError(o.errOut, "expected plan-usage [--json]")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	out, err := c.PlanUsage(cx)
	if err != nil || *asJSON {
		return o.emit(out, err)
	}
	if len(out.Accounts) == 0 {
		fmt.Fprintln(o.out, "no plan figures: no turn on a plan has given any since its limits last reset")
		return 0
	}
	now := o.now()
	for _, a := range out.Accounts {
		fmt.Fprintln(o.out, planLine(a, now))
		names := make([]string, len(a.Bindings))
		for i, b := range a.Bindings {
			names[i] = b.ScopeID + "/" + b.Name
		}
		fmt.Fprintf(o.out, "  %s: %s\n", runview.Printable(a.Agent), runview.Printable(strings.Join(names, ", ")))
	}
	return 0
}

// planLine is an account's plan on a line: `Claude login   week 62%, resets
// Sat 09:00   read 4 minutes ago`.
func planLine(a client.PlanAccount, now time.Time) string {
	parts := []string{a.Account}
	for _, w := range a.Windows {
		said := w.Name
		if w.Class != "" {
			said += " (" + w.Class + ")"
		}
		if w.UsedPercent != nil {
			said += " " + strconv.FormatFloat(math.Round(*w.UsedPercent), 'f', -1, 64) + "%"
		}
		if at, err := time.Parse(time.RFC3339Nano, w.ResetsAt); err == nil {
			said += ", resets " + resetTime(at, now)
		}
		parts = append(parts, said)
	}
	if at, err := time.Parse(time.RFC3339Nano, a.ReadAt); err == nil {
		parts = append(parts, "read "+ago(now.Sub(at)))
	}
	return runview.Printable(strings.Join(parts, "   "))
}

// resetTime is at as somebody here reads it: the time alone today, with the
// day within a week, else with the date.
func resetTime(at, now time.Time) string {
	at, now = at.In(now.Location()), now.In(now.Location())
	day := func(t time.Time) time.Time { return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC) }
	switch days := day(at).Sub(day(now)) / (24 * time.Hour); {
	case days == 0:
		return at.Format("15:04")
	case days > 0 && days < 7:
		return at.Format("Mon 15:04")
	}
	return at.Format("2 Jan 15:04")
}

// ago is how long since, in the largest unit that fits.
func ago(d time.Duration) string {
	for _, u := range []struct {
		name string
		of   time.Duration
	}{{"day", 24 * time.Hour}, {"hour", time.Hour}, {"minute", time.Minute}} {
		if n := int(d / u.of); n == 1 {
			return "1 " + u.name + " ago"
		} else if n > 1 {
			return strconv.Itoa(n) + " " + u.name + "s ago"
		}
	}
	return "just now"
}
