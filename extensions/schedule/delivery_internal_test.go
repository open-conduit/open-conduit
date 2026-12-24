package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// The extension reads the code host's delivery payload from the event log by
// schema, so a finished check suite's conclusion must survive the decoding,
// or a job's on.conclusions filter never matches.
func TestDeliveryPayloadCarriesTheConclusion(t *testing.T) {
	data := []byte(`{"event":"check_suite","action":"completed","delivery":"d1","ref":"refs/heads/main","after":"abc1234","conclusion":"failure"}`)
	var p deliveryPayload
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	if p.Conclusion != "failure" || p.After != "abc1234" || p.Ref != "refs/heads/main" {
		t.Fatalf("decoded %+v", p)
	}
}

// A webhook job's address is a secret named for the job; revealed, it is one
// the extension serves. A job with no webhook, and a disabled scope's, have
// none.
func TestAddresses(t *testing.T) {
	ctx := context.Background()
	x := New()
	var asked []string
	x.h = inproc.Host{Secrets: func(_ context.Context, scope domain.ID, _ string, names []string) (map[string]string, error) {
		asked = append(asked, string(scope)+":"+strings.Join(names, ","))
		return map[string]string{"hook": "s3cret"}, nil
	}}
	settings := func(ns string) Settings {
		return Settings{Namespace: ns, WebhookSecret: "hook", Jobs: []Job{{Name: "nightly"}, {Name: "deploy", On: &Trigger{Webhook: true}}}}
	}
	x.entries = []Entry{{Scope: "ops", Enabled: true, Settings: settings("schedule/ops"), name: "jobs"}, {Scope: "off", Settings: settings("schedule/off"), name: "jobs"}}
	x.registerLocked()

	as, err := x.DeliveryAddresses(ctx)
	if err != nil || len(as) != 1 || as[0].Source != "schedule/ops/jobs" || as[0].Name != "deploy" || !as[0].Secret || as[0].Path != "" || len(asked) != 0 {
		t.Fatalf("addresses: %+v %v, secrets asked for %v", as, err, asked)
	}
	path, err := x.RevealAddress(ctx, "schedule/ops/jobs", "deploy")
	if err != nil || path != "/schedule/ops/jobs/deploy/"+Token("s3cret", "schedule/ops", "deploy") || x.Webhook(strings.TrimPrefix(path, "/schedule/")) == nil {
		t.Fatalf("revealed %q %v", path, err)
	}
	if len(asked) != 1 || asked[0] != "ops:hook" {
		t.Fatalf("secrets asked for: %v", asked)
	}
	for _, other := range [][2]string{{"schedule/ops/jobs", "nightly"}, {"schedule/ops/jobs", ""}, {"schedule/off/jobs", "deploy"}} {
		if path, err := x.RevealAddress(ctx, other[0], other[1]); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("revealed %v: %q %v", other, path, err)
		}
	}
}
