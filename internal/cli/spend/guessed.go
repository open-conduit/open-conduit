package spend

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Costs Claude Code guessed (#1949). Until its executor priced turns itself, a
// turn's cost was claude's own figure, and for a model claude doesn't know that is
// worked out at another model's prices, which can be many times too high.
// Turns recorded then can't be put right: their records have the tokens and the
// model, and not the provider, what it charged that day, or the size of each
// request, which its prices can depend on. So their cost is left out, and a report
// says which days they are on.
//
// A turn priced since says whose prices it is at (extension.AttributionPrice). One
// that doesn't, on a model with a name that isn't Anthropic's, is a guess, or may
// be: a claude released after a model can know it by OpenRouter's name for it, and
// nothing in the record says that it did.

// guessedBy is the executor whose costs were guesses.
const guessedBy = "claude-code"

// anthropics are what the names Anthropic gives its models, and claude's aliases
// for them, have in them.
var anthropics = []string{"claude", "fable", "opus", "sonnet", "haiku"}

func guessed(executor string, attribution map[string]string) bool {
	if executor != guessedBy || attribution[extension.AttributionPrice] != "" {
		return false
	}
	models := attribution[extension.AttributionModel]
	return models != "" && slices.ContainsFunc(strings.Split(models, ","), func(m string) bool {
		if strings.HasPrefix(m, "arn:") {
			// Amazon Bedrock's name for a model, which has slashes.
			return false
		}
		return strings.Contains(m, "/") || !slices.ContainsFunc(anthropics, func(name string) bool { return strings.Contains(strings.ToLower(m), name) })
	})
}

// guessedNote says what is left out of the figures, and on which days.
func (r Report) guessedNote() string {
	n := r.Total.Guessed
	if n == 0 {
		return ""
	}
	turns, their := "turns", "their"
	if n == 1 {
		turns, their = "turn", "its"
	}
	return fmt.Sprintf("Claude Code guessed the cost of %d %s, on a model it has no price for, so %s cost is left out here: it can be many times too high. %s. "+
		"It can't be worked out now, because nothing recorded which provider ran the model or what it charged then. "+
		"A budget in dollars that has counted a guess keeps it until the budget resets.", n, turns, their, "Days affected: "+dayRanges(r.guessedDays))
}

// maxDayRanges is the most runs of days dayRanges names.
const maxDayRanges = 12

// dayRanges is days (YYYY-MM-DD) in words, each run of them as its first and last.
func dayRanges(days []string) string {
	days = slices.Compact(slices.Sorted(slices.Values(days)))
	var out []string
	left := 0
	for i := 0; i < len(days); {
		j := i
		for j+1 < len(days) && follows(days[j], days[j+1]) {
			j++
		}
		switch {
		case len(out) == maxDayRanges:
			left += j - i + 1
		case j == i:
			out = append(out, days[i])
		default:
			out = append(out, days[i]+" to "+days[j])
		}
		i = j + 1
	}
	s := strings.Join(out, ", ")
	if left > 0 {
		s += fmt.Sprintf(" and %d more", left)
	}
	return s
}

func follows(day, next string) bool {
	d, err := time.Parse(time.DateOnly, day)
	return err == nil && d.AddDate(0, 0, 1).Format(time.DateOnly) == next
}
