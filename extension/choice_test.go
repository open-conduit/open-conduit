package extension

import (
	"errors"
	"strings"
	"testing"
)

func TestChoiceListValidate(t *testing.T) {
	full := make([]Choice, MaxChoices)
	for i := range full {
		full[i].Value = "v"
	}
	for what, l := range map[string]ChoiceList{
		"nothing to name": {},
		"no name":         {Items: []Choice{{Value: "C1"}}},
		"as many as fit":  {Items: full, Truncated: true},
	} {
		if err := l.Validate(); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	for what, l := range map[string]ChoiceList{
		"no value":           {Items: []Choice{{Name: "general"}}},
		"a value of 2 lines": {Items: []Choice{{Value: "C1\nC2"}}},
		"a long value":       {Items: []Choice{{Value: strings.Repeat("x", MaxChoiceValue+1)}}},
		"a control in one":   {Items: []Choice{{Value: "C1"}, {Value: "C2", Name: "gen\x1b[31meral"}}},
		"a long name":        {Items: []Choice{{Value: "C1", Name: strings.Repeat("x", MaxChoiceName+1)}}},
		"more than fit":      {Items: append(full, Choice{Value: "v"})},
	} {
		if err := l.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", what, err)
		}
	}
}
