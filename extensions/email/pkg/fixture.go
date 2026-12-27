package emailext

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/email"
	"github.com/open-conduit/open-conduit/protocol"
)

// Certification is the package's certification.json.
func Certification() protocol.CertificationFile {
	return protocol.CertificationFile{Command: append(protocol.HostRunCommand(Name), "certify-fixture")}
}

// Fixture identities: an entry on a hosted platform, which needs no mail server
// to take a message in.
const (
	FixtureScope = "desk"
	FixtureEntry = "support"
	fixtureTo    = "support@acme.example"
	fixtureFrom  = "ana@customer.example"
)

// FixtureConfig is the fixture's entry.
func FixtureConfig() json.RawMessage {
	return json.RawMessage(`{"namespace":"email/support","scope":"` + FixtureScope + `","addresses":["` + fixtureTo + `"],"admit":{"authors":["customer.example"]}}`)
}

// NewFixture is the conformance runner's fixture: the entry, the ingress case
// of a message a platform hands over (which never changes, so there is no
// canonical observation), the route's decision on each of its samples, and a
// tool call for Work the scope doesn't hold.
func NewFixture() (protocol.Fixture, error) {
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	raw := "From: " + fixtureFrom + "\r\nTo: " + fixtureTo + "\r\nSubject: Certify\r\nDate: " + at.Format(time.RFC1123Z) + "\r\nMessage-ID: <certify@customer.example>\r\n\r\nHello.\r\n"
	d, err := email.HandoverDelivery(email.Handover{ID: "certify", RcptTo: fixtureTo, MailFrom: fixtureFrom, ReceivedAt: at, Message: []byte(raw),
		Verdicts: email.Verdicts{DKIM: []email.Verdict{{Result: "pass", Domain: "customer.example"}}}}, at)
	if err != nil {
		return protocol.Fixture{}, err
	}
	meta, err := json.Marshal(map[string]any{"extensions": []map[string]any{{"type": Name, "config": FixtureConfig()}}})
	if err != nil {
		return protocol.Fixture{}, err
	}
	scope := domain.Scope{ID: FixtureScope, Name: FixtureScope, Config: domain.Payload{Schema: "core.config.scope.v1", Data: meta}}
	route := domain.Route{Name: "mail", Handler: Name, Binding: "agent"}
	var routes []protocol.RouteCase
	for i, s := range (email.Route{}).Samples(context.Background(), extension.SampleInput{Scope: scope, Route: route, Now: at}) {
		s.Event.ID, s.Event.DeliveryID, s.Event.OccurredAt, s.Event.ReceivedAt = domain.ID("certify-"+s.ID), "certify-"+s.ID, at, at
		in := extension.RouteInput{Event: domain.AcceptedEvent{Event: s.Event, Sequence: uint64(i + 1)}, Scope: scope, Route: route}
		want, err := email.Route{}.Match(context.Background(), in)
		if err != nil {
			return protocol.Fixture{}, err
		}
		routes = append(routes, protocol.RouteCase{Handler: Name, Input: protocol.FromRouteInput(in), Want: protocol.FromRouteDecision(want)})
	}
	return protocol.Fixture{
		Entries: []protocol.ConfigEntry{{ScopeID: FixtureScope, Type: Name, Name: FixtureEntry, Config: FixtureConfig(),
			Connection: &protocol.ConnectionEntry{ID: "mail", Type: Name, Config: json.RawMessage(`{"platform":{"url":"https://mail.example.test/v1"}}`), Secrets: []string{email.SecretSigning}}}},
		Secrets: map[string]string{email.SecretSigning: "certify-email"},
		Ingress: &protocol.IngressCase{Source: Name + "/" + FixtureScope + "/" + FixtureEntry, Delivery: protocol.FromDelivery(d), OneShotType: email.TypeMessageHuman},
		Routes:  routes,
		Operations: []protocol.OperationCase{{Operation: email.OpContext, Input: protocol.Payload{Schema: "email.tool.v1", Data: json.RawMessage(`{}`)}, Error: protocol.CodeUnauthorized},
			{Operation: email.OpList, Input: protocol.Payload{Schema: "email.tool.v1", Data: json.RawMessage(`{}`)}, Error: protocol.CodeUnauthorized}},
	}, nil
}

// ServeFixture writes the fixture to stdout and waits for the runner to close
// stdin.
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
