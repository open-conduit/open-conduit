package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extensions/webhook"
	"github.com/open-conduit/open-conduit/storage"
)

func nestedJSON(depth int) string { return strings.Repeat("[", depth) + strings.Repeat("]", depth) }

// An Event the store can never take is refused with 422 by POST /v1/events,
// not 503, which tells the sender to try again (#1162).
func TestSubmitEventRefusesWhatCannotBeStored(t *testing.T) {
	state, bin := shellState(t, shellConfig(t, map[string]any{"command": "true"}))
	h := newShellHost(t, state, bin, conformance.NewClock(), "daemon", false)
	for name, req := range map[string]client.EventRequest{
		"deep payload": {Data: &client.Payload{Schema: "ops.deep.v1", Data: json.RawMessage(nestedJSON(storage.MaxPayloadDepth + 1))}},
		"long key":     {CorrelationKey: &client.Key{Source: "ops", ExternalID: strings.Repeat("k", storage.MaxTextBytes+1)}},
	} {
		t.Run(name, func(t *testing.T) {
			req.ScopeID, req.Type, req.DeliveryID = "ops", "operator.requested", "unstorable"
			_, err := h.operator().SubmitEvent(context.Background(), req, "submit-"+strings.ReplaceAll(name, " ", "-"))
			var refused *client.Error
			if !errors.As(err, &refused) || refused.Status != http.StatusUnprocessableEntity {
				t.Fatalf("got %v, want 422", err)
			}
		})
	}
}

// A webhook delivery the store can never take is refused with 422 through
// the real ingress, and leaves no Event.
func TestWebhookRefusesWhatCannotBeStored(t *testing.T) {
	cfg := json.RawMessage(`{"scope":"` + webhook.FixtureScope + `","webhook_secret":"hook","hooks":[{"name":"tickets"}]}`)
	settings, err := webhook.ParseSettings(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	var e *incidentEnv
	adapter := &webhook.Ingress{Namespace: webhook.FixtureSource, Settings: settings, Now: func() time.Time { return e.clock.Now() }}
	e = newIncidentEnv(t, webhook.FixtureScope, webhook.FixtureEntry, webhook.Name, cfg, webhook.Route{}, webhook.FixtureSource, webhook.FixtureSource, adapter)
	h := webhook.WebhookHandler(webhook.FixtureSource, settings, func(context.Context, string) (string, error) { return "s", nil }, e.receipt, e.clock.Now)
	post := func(depth int) int {
		req := httptest.NewRequest(http.MethodPost, "/tickets/"+webhook.Token("s", webhook.FixtureSource, "tickets", 0), strings.NewReader(nestedJSON(depth)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if code := post(storage.MaxPayloadDepth + 1); code != http.StatusUnprocessableEntity {
		t.Fatalf("a body too deep: %d, want 422", code)
	}
	if n := len(e.events(webhook.TypeDelivery)); n != 0 {
		t.Fatalf("a refused delivery left %d Events", n)
	}
	if code := post(storage.MaxPayloadDepth / 2); code != http.StatusAccepted {
		t.Fatalf("a body within the bound: %d, want 202", code)
	}
}
