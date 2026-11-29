package mcpext

import (
	"encoding/json"
	"io"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/mcp"
	"github.com/open-conduit/open-conduit/protocol"
)

// Certification is the package's certification.json: the runner asks the
// package for its fixture through `open-conduit extension-run mcp
// certify-fixture`.
func Certification() protocol.CertificationFile {
	return protocol.CertificationFile{Command: append(protocol.HostRunCommand(Name), "certify-fixture")}
}

// Fixture identities.
const (
	FixtureScope = "ops"
	FixtureEntry = "mail"
)

// FixtureConfig is the fixture's entry: a remote server's email.received
// event. Configure reads it alone; no server is reached.
func FixtureConfig() json.RawMessage {
	return json.RawMessage(`{"url":"https://mcp.invalid/mcp","events":[{"name":"email.received","description":"Fires when a new email arrives in the inbox","input_schema":{"type":"object"},"payload_schema":{"type":"object"}}]}`)
}

// NewFixture is the conformance runner's fixture: the entry, and the
// ingress case of one occurrence the bridge delivers to a wait's key (a
// one-shot family: the server keeps no history to reconcile).
func NewFixture() (protocol.Fixture, error) {
	source := mcp.Namespace(FixtureScope, FixtureEntry)
	body, err := json.Marshal(map[string]any{"kind": mcp.TypeOccurred, "id": "evt_1", "holders": []string{"sub/certify"}, "at": "2026-11-29T10:00:00Z",
		"payload": mcp.EventPayload{Entry: FixtureEntry, Event: "email.received", Operation: "email_received_wait", Subscription: "certify", Mode: mcp.DeliveryWebhook,
			EventID: "evt_1", Timestamp: "2026-11-29T10:00:00Z", Data: json.RawMessage(`{"subject":"Re: lunch"}`)}})
	if err != nil {
		return protocol.Fixture{}, err
	}
	d := extension.Delivery{ID: "certify-1", ReceivedAt: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC), ContentType: mcp.DeliveryContentType, Body: body}
	if _, err := mcp.Push(extension.Source{Namespace: source, ScopeID: FixtureScope}, d); err != nil {
		return protocol.Fixture{}, err
	}
	routes, err := routeCases(source)
	if err != nil {
		return protocol.Fixture{}, err
	}
	return protocol.Fixture{
		Entries: []protocol.ConfigEntry{{ScopeID: FixtureScope, Type: mcp.HTTPType, Name: FixtureEntry, Config: FixtureConfig()}},
		Ingress: &protocol.IngressCase{Source: source, Delivery: protocol.FromDelivery(d), OneShotType: mcp.TypeOccurred},
		Routes:  routes,
	}, nil
}

// routeCases are the mcp-event route's decisions on a standing
// subscription's occurrence, correlated on its thread, and on a wait's.
func routeCases(source string) ([]protocol.RouteCase, error) {
	occurrence := func(holder string) (domain.Event, error) {
		body, _ := json.Marshal(map[string]any{"kind": mcp.TypeOccurred, "id": "evt_2", "holders": []string{holder}, "at": "2026-11-29T10:00:00Z",
			"payload": mcp.EventPayload{Entry: FixtureEntry, Event: "email.received", Operation: "email_received_wait", Subscription: "certify", Mode: mcp.DeliveryWebhook,
				EventID: "evt_2", Timestamp: "2026-11-29T10:00:00Z", Correlation: "INC-7", Data: json.RawMessage(`{"thread":"INC-7"}`)}})
		res, err := mcp.Push(extension.Source{Namespace: source, ScopeID: FixtureScope}, extension.Delivery{ID: "certify-route", ContentType: mcp.DeliveryContentType, Body: body})
		if err != nil {
			return domain.Event{}, err
		}
		return res.Events[0], nil
	}
	ev, err := occurrence("standing/certify/c/inc7")
	if err != nil {
		return nil, err
	}
	waited, err := occurrence("certify/holder")
	if err != nil {
		return nil, err
	}
	scope := domain.Scope{ID: FixtureScope, Name: FixtureScope}
	route := domain.Route{Name: "events", Handler: mcp.RouteHandler, Binding: "triage"}
	display := protocol.FromDisplay(mcp.Display(mcp.EventPayload{Entry: FixtureEntry, Event: "email.received", EventID: "evt_2", Correlation: "INC-7"}))
	work := domain.Work{ID: domain.ID(ev.Source + "/" + ev.CorrelationKey.ExternalID), ScopeID: FixtureScope, Kind: mcp.WorkKind, State: domain.WorkRunning}
	finished := work
	finished.State = domain.WorkCompleted
	other := route
	other.Config = domain.Payload{Data: json.RawMessage(`{"events":["account.deleted"]}`)}
	in := func(e domain.Event, seq uint64, r domain.Route, w *domain.Work) protocol.RouteInput {
		return protocol.FromRouteInput(extension.RouteInput{Event: domain.AcceptedEvent{Event: e, Sequence: seq}, Scope: scope, Route: r, Work: w})
	}
	return []protocol.RouteCase{
		// An occurrence whose key has no Work opens Work for it.
		{Handler: mcp.RouteHandler, Input: in(ev, 1, route, nil), Want: protocol.RouteDecision{Match: true, CreateID: string(work.ID), Kind: mcp.WorkKind,
			Reason: "a new occurrence of email.received", Display: display}},
		// A later occurrence on the same correlation key is its input.
		{Handler: mcp.RouteHandler, Input: in(ev, 2, route, &work), Want: protocol.RouteDecision{Match: true, Reason: "a later occurrence on the same correlation key"}},
		// Once that Work has finished, the next opens its successor.
		{Handler: mcp.RouteHandler, Input: in(ev, 3, route, &finished), Want: protocol.RouteDecision{Match: true, Successor: true, CreateID: string(work.ID) + "/g2", Kind: mcp.WorkKind,
			AttachKeys: []protocol.Key{{Source: ev.Source, ExternalID: ev.CorrelationKey.ExternalID + "/g2"}},
			Reason:     "an occurrence of email.received after its Work finished", Display: display}},
		// A route for other events takes nothing.
		{Handler: mcp.RouteHandler, Input: in(ev, 4, other, nil), Want: protocol.RouteDecision{Reason: "an event this route doesn't take"}},
		// A wait's occurrence is the waiting Work's, never a route's.
		{Handler: mcp.RouteHandler, Input: in(waited, 5, route, nil), Want: protocol.RouteDecision{Reason: "not an occurrence of one of this scope's standing subscriptions"}},
	}, nil
}

// ServeFixture writes the fixture to stdout and waits for the runner to
// close stdin.
func ServeFixture(stdin io.Reader, stdout io.Writer) error {
	f, err := NewFixture()
	if err != nil {
		return err
	}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if _, err := stdout.Write(append(b, '\n')); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, stdin)
	return nil
}
