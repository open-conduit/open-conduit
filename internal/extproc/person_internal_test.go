package extproc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// TestARouteNamesOnlyItsOwnPeople (#1933): an extension says who asked for the
// Work its route opens, one of its own people or whoever the host says did what
// the Event tells. Anyone else would have their budget charged for the Work, so
// that decision is refused.
func TestARouteNamesOnlyItsOwnPeople(t *testing.T) {
	var says string
	p := processOver(t, func(context.Context, string, json.RawMessage) (any, error) {
		return protocol.RouteDecision{Match: true, RequestedBy: says}, nil
	}, "route.match")
	r := &Remote{p: p}
	r.m.Name = "acme"
	in := extension.RouteInput{Event: domain.AcceptedEvent{Event: domain.Event{Actor: "operator:alice"}}}
	for person, taken := range map[string]bool{
		"": true, "acme:ada": true, "operator:alice": true,
		"operator:bob": false, "github:ada": false, "acmes:ada": false, "ada": false, "acme:": false,
	} {
		says = person
		d, err := r.RouteHandler("issues").Match(context.Background(), in)
		if taken && (err != nil || d.RequestedBy != person) || !taken && protocol.ErrorCode(err) != protocol.CodeUndeclared {
			t.Errorf("%q: decided %+v, %v", person, d, err)
		}
	}
}
