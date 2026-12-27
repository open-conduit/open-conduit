package spend

import (
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

func claudeDay(on, model, price string, turns int, usd float64) client.UsageDay {
	d := day(on, model, "metered", turns, used(usd, 1000))
	d.Executor = "claude-code"
	if price != "" {
		d.Attribution["price"] = price
	}
	return d
}

// TestGuessedCostsAreLeftOut (#1949): a cost Claude Code guessed before its turns
// were priced is no part of any figure, and the report names the days it was on.
func TestGuessedCostsAreLeftOut(t *testing.T) {
	const haiku = "anthropic/claude-haiku-5.5"
	other := day("2026-12-04", "z-ai/glm-5.4", "metered", 1, used(2, 10))
	r := New(client.UsageReport{Days: []client.UsageDay{
		claudeDay("2026-12-01", haiku, "", 1, 30),
		claudeDay("2026-12-02", "claude-opus-4-8,qwen3-coder", "", 2, 40),
		claudeDay("2026-12-04", haiku, "", 1, 50),
		claudeDay("2026-12-04", haiku, "provider", 1, 0.03),
		claudeDay("2026-12-04", "claude-opus-4-8", "", 1, 4),
		claudeDay("2026-12-04", "arn:aws:bedrock:us-east-1:1:application-inference-profile/x", "", 1, 5),
		claudeDay("2026-12-05", haiku, "", 1, -1),
		other,
	},
		Work: []client.UsageWork{
			{WorkID: "guess", Uses: []client.UsageUse{{Executor: "claude-code", Attribution: map[string]string{"model": haiku, "billing": "metered"}, Turns: 1, Amounts: used(50, 10)}}},
			{WorkID: "real", Uses: []client.UsageUse{{Executor: "codex", Attribution: other.Attribution, Turns: 1, Amounts: other.Amounts}}}},
	}, false)
	if got, want := fmt.Sprintf("%s, %d guessed, %d on a key with no price", r.Total.Metered, r.Total.Guessed, r.Total.Unpriced), "$11.03, 4 guessed, 1 on a key with no price"; got != want {
		t.Errorf("the total is %s, want %s", got, want)
	}
	if r.Work[0].ID != "real" || r.Work[1].Metered.Reported {
		t.Errorf("a guess puts a Work first: %+v", r.Work)
	}
	notes := strings.Join(r.Notes(), "\n")
	if want := "Claude Code guessed the cost of 4 turns"; !strings.Contains(notes, want) || !strings.Contains(notes, "Days affected: 2026-12-01 to 2026-12-02, 2026-12-04. ") {
		t.Errorf("the notes don't say what is left out:\n%s", notes)
	}
	for _, p := range r.Periods {
		if p.Name == "2026-12-01" && p.Rows[0].Metered.String() != "–" {
			t.Errorf("a day shows a guess: %+v", p.Rows)
		}
	}
	if notes := New(client.UsageReport{Days: []client.UsageDay{claudeDay("2026-12-04", haiku, "provider", 1, 1)}}, false).Notes(); len(notes) != 0 {
		t.Errorf("a priced turn has notes: %v", notes)
	}
}

// TestCostAtMostIsSaid (#1949): a cost that is the most a turn can have come to is
// in the figures, and the report says how many there are.
func TestCostAtMostIsSaid(t *testing.T) {
	const haiku = "anthropic/claude-haiku-5.5"
	r := New(client.UsageReport{Days: []client.UsageDay{claudeDay("2026-12-04", haiku, "provider-max", 2, 1), claudeDay("2026-12-05", haiku, "provider", 1, 2)}}, false)
	if notes := r.Notes(); r.Total.Metered.String() != "$3.00" || r.Total.AtMost != 2 || len(notes) != 1 || !strings.HasPrefix(notes[0], "The cost of 2 turns is the most it can have been") {
		t.Errorf("%s, %d at most, with notes %q", r.Total.Metered, r.Total.AtMost, notes)
	}
}

func TestDayRanges(t *testing.T) {
	var odd []string
	for d := 1; d <= 29; d += 2 {
		odd = append(odd, fmt.Sprintf("2026-12-%02d", d))
	}
	if got := dayRanges(odd); !strings.HasSuffix(got, "2026-12-23 and 3 more") {
		t.Errorf("many days: %s", got)
	}
	if got := dayRanges([]string{"2027-01-01", "2026-12-31", "2026-12-31", "2027-01-03"}); got != "2026-12-31 to 2027-01-01, 2027-01-03" {
		t.Errorf("days: %s", got)
	}
}
