package extension_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

func TestSettledNote(t *testing.T) {
	event := func(typ string, s domain.ResourceSettled) domain.Event {
		raw, _ := json.Marshal(s)
		return domain.Event{Type: typ, Data: domain.Payload{Schema: domain.SchemaResourceSettled, Data: raw}}
	}
	for _, c := range []struct {
		s    domain.ResourceSettled
		want []string
	}{
		{domain.ResourceSettled{Resource: "db", Access: "connect", State: domain.ResourceReady}, []string{"`db` is ready", "`resource.acquire` again", "`connect`"}},
		{domain.ResourceSettled{Resource: "db", Access: "connect", Name: "second", State: domain.ResourceFailed, Problem: "no more branches"}, []string{"named `second`", "couldn't be made", "no more branches"}},
		{domain.ResourceSettled{Resource: "db", Access: "connect", State: domain.ResourceUnknown, Problem: "no answer"}, []string{"isn't known yet", "Nothing else is made"}},
	} {
		got := extension.SettledNote(event(domain.TypeResourceSettled, c.s))
		for _, want := range c.want {
			if !strings.Contains(got, want) {
				t.Errorf("%+v is told as %q, without %q", c.s, got, want)
			}
		}
	}
	for _, e := range []domain.Event{event("core.resource.other", domain.ResourceSettled{Resource: "db"}), event(domain.TypeResourceSettled, domain.ResourceSettled{})} {
		if got := extension.SettledNote(e); got != "" {
			t.Errorf("%s is told as %q", e.Type, got)
		}
	}
}
