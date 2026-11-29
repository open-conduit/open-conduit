package mcpext

import (
	"encoding/json"
	"io"
	"time"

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
	return protocol.Fixture{
		Entries: []protocol.ConfigEntry{{ScopeID: FixtureScope, Type: mcp.HTTPType, Name: FixtureEntry, Config: FixtureConfig()}},
		Ingress: &protocol.IngressCase{Source: source, Delivery: protocol.FromDelivery(d), OneShotType: mcp.TypeOccurred},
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
