package cli

import (
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

func TestPlanLine(t *testing.T) {
	zone := time.FixedZone("here", 2*3600)
	now := time.Date(2026, 12, 25, 12, 4, 0, 0, zone) // a Friday
	p := func(v float64) *float64 { return &v }
	at := func(day, hour, minute int) string {
		return time.Date(2026, 12, day, hour, minute, 0, 0, zone).UTC().Format(time.RFC3339Nano)
	}
	for _, c := range []struct {
		name string
		a    client.PlanAccount
		want string
	}{
		{"a login's plan", client.PlanAccount{Account: "Claude login", ReadAt: at(25, 12, 0), Windows: []client.PlanWindow{
			{ID: "seven_day", Name: "week", UsedPercent: p(62), ResetsAt: at(26, 9, 0)}, {ID: "five_hour", Name: "5 hours", UsedPercent: p(18), ResetsAt: at(25, 14, 20)}}},
			"Claude login   week 62%, resets Sat 09:00   5 hours 18%, resets 14:20   read 4 minutes ago"},
		{"a model's week, and a limit with no name", client.PlanAccount{Account: "team", ReadAt: at(25, 10, 50), Windows: []client.PlanWindow{
			{ID: "seven_day_opus", Name: "week", Class: "opus", UsedPercent: p(103.4)}, {ID: "x", Name: "another limit on this plan", ResetsAt: at(31, 23, 0)}}},
			"team   week (opus) 103%   another limit on this plan, resets Thu 23:00   read 1 hour ago"},
		{"a reset a week or more off", client.PlanAccount{Account: "team", ReadAt: at(23, 11, 0), Windows: []client.PlanWindow{{ID: "m", Name: "30 days", UsedPercent: p(0.2), ResetsAt: time.Date(2027, 1, 1, 9, 0, 0, 0, zone).Format(time.RFC3339)}}},
			"team   30 days 0%, resets 1 Jan 09:00   read 2 days ago"},
		{"read by a clock ahead of this one", client.PlanAccount{Account: "te\x1b[31mam", ReadAt: at(25, 12, 5)}, "team   read just now"},
	} {
		if got := planLine(c.a, now); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}
