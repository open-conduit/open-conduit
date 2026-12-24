package sns

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// Certification is the package's certification.json: the runner asks the
// package for its fixture through `open-conduit extension-run sns
// certify-fixture`.
func Certification() protocol.CertificationFile {
	return protocol.CertificationFile{Command: append(protocol.HostRunCommand(Name), "certify-fixture")}
}

// Fixture identities.
const (
	FixtureScope  = "alarms"
	FixtureEntry  = "cloudwatch"
	FixtureSecret = "sns"
	FixtureValue  = "certify-sns"
)

// FixtureSource is the fixture entry's source and webhook mount.
var FixtureSource = Namespace(FixtureScope, FixtureEntry)

// FixtureConfig is the fixture's entry.
func FixtureConfig() json.RawMessage {
	return json.RawMessage(`{"scope":"` + FixtureScope + `","webhook_secret":"` + FixtureSecret + `"}`)
}

// NewFixture is the conformance runner's fixture: the entry, its secret, the
// ingress case of an alarm firing (a one-shot family, so there is no
// canonical observation) and the route's decisions on what an alarm does.
func NewFixture() (protocol.Fixture, error) {
	at := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	in := &Ingress{Namespace: FixtureSource, Now: time.Now}
	deliver := func(id, message string) (extension.Delivery, domain.Event, error) {
		body, _ := json.Marshal(notification{Topic: sampleTopic, Message: message, SentAt: at.Format(time.RFC3339)})
		d := extension.Delivery{ID: id, ReceivedAt: at, ContentType: ContentType, Body: body}
		r, err := in.Push(context.Background(), extension.Source{Namespace: FixtureSource, ScopeID: FixtureScope}, d)
		if err != nil {
			return d, domain.Event{}, err
		}
		return d, r.Events[0], nil
	}
	changed := at.Format("2006-01-02T15:04:05.000-0700")
	d, fired, err := deliver("certify-fired", fmt.Sprintf(sampleAlarm, stateAlarm, stateOK, changed))
	if err != nil {
		return protocol.Fixture{}, err
	}
	_, cleared, err := deliver("certify-ok", fmt.Sprintf(sampleAlarm, stateOK, stateAlarm, changed))
	if err != nil {
		return protocol.Fixture{}, err
	}
	_, budget, err := deliver("certify-message", "Your budget has passed 80% of its limit.")
	if err != nil {
		return protocol.Fixture{}, err
	}
	var p AlarmPayload
	if err := json.Unmarshal(fired.Data.Data, &p); err != nil {
		return protocol.Fixture{}, err
	}
	first := AlarmWork(FixtureSource, p.ARN)
	live := domain.Work{ID: first, ScopeID: FixtureScope, Kind: KindAlarm, State: domain.WorkWaiting}
	finished := live
	finished.State = domain.WorkCompleted
	second := string(nextGeneration(first))
	route := domain.Route{Name: "alarms", Handler: Name, Binding: "file"}
	messages := route
	messages.Config = domain.Payload{Data: json.RawMessage(`{"triggers":["message"]}`)}
	seq := uint64(0)
	match := func(e domain.Event, r domain.Route, w *domain.Work, want protocol.RouteDecision) protocol.RouteCase {
		seq++
		return protocol.RouteCase{Handler: Name, Want: want, Input: protocol.FromRouteInput(extension.RouteInput{
			Event: domain.AcceptedEvent{Event: e, Sequence: seq}, Scope: domain.Scope{ID: FixtureScope, Name: FixtureScope}, Route: r, Work: w})}
	}
	display := protocol.FromDisplay(AlarmDisplay(p))
	return protocol.Fixture{
		Entries: []protocol.ConfigEntry{{ScopeID: FixtureScope, Type: Name, Name: FixtureEntry, Config: FixtureConfig(), Secrets: []string{FixtureSecret}}},
		Secrets: map[string]string{FixtureSecret: FixtureValue},
		Ingress: &protocol.IngressCase{Source: FixtureSource, Delivery: protocol.FromDelivery(d), OneShotType: TypeAlarmFired},
		Routes: []protocol.RouteCase{
			// An alarm that fires opens Work.
			match(fired, route, nil, protocol.RouteDecision{Match: true, CreateID: string(first), Kind: KindAlarm, Display: display, Reason: "an alarm that fired"}),
			// It clearing is its live Work's input, and opens nothing.
			match(cleared, route, &live, protocol.RouteDecision{Match: true, Reason: "a change to an alarm that has Work"}),
			match(cleared, route, nil, protocol.RouteDecision{Reason: "an alarm without live Work that isn't in ALARM"}),
			match(cleared, route, &finished, protocol.RouteDecision{Reason: "an alarm without live Work that isn't in ALARM"}),
			// Firing again once its Work has finished opens a successor.
			match(fired, route, &finished, protocol.RouteDecision{Match: true, Successor: true, CreateID: second, Kind: KindAlarm, Display: display,
				AttachKeys: []protocol.Key{{Source: FixtureSource, ExternalID: second[len(FixtureSource)+1:]}}, Reason: "an alarm that fired again after its Work finished"}),
			// Any other notification opens Work only on a route that asks.
			match(budget, route, nil, protocol.RouteDecision{Reason: "a notification that isn't an alarm, which this route doesn't take"}),
			match(budget, messages, nil, protocol.RouteDecision{Match: true, CreateID: FixtureSource + "/message/certify-message", Kind: KindMessage,
				Display: &protocol.Display{Title: "A message from the alarms topic"}, Reason: "a notification that isn't an alarm"}),
		},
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
