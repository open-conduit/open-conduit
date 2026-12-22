package domain

import (
	"encoding/json"
	"testing"
)

func TestFailureReason(t *testing.T) {
	host := FailedOutcome(FailureSecret, "secret resolution failed")
	own := func(kind OutcomeKind, data string) *Outcome {
		return &Outcome{Kind: kind, Data: Payload{Schema: "acme.result.v1", Data: json.RawMessage(data)}}
	}
	for name, c := range map[string]struct {
		o    *Outcome
		want string
	}{
		"the host's":     {&host, "secret_unavailable"},
		"an executor's":  {own(OutcomeFailed, `{"reason":"auth","detail":"HTTP 401"}`), "auth"},
		"none":           {nil, ""},
		"no data":        {&Outcome{Kind: OutcomeFailed}, ""},
		"no reason":      {own(OutcomeFailed, `{}`), ""},
		"not a code":     {own(OutcomeFailed, `{"reason":"The key sk-1 was refused"}`), ""},
		"not an object":  {own(OutcomeFailed, `"auth"`), ""},
		"didn't fail":    {own(OutcomeCompleted, `{"reason":"replied"}`), ""},
		"another's type": {own(OutcomeFailed, `{"reason":7}`), ""},
	} {
		if got := FailureReason(c.o); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
