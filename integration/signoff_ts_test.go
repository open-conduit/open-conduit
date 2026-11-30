package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// signoffBinary is the packaged TypeScript example signoff
// (protocol/examples/signoff), which `make ts-packages` lays out and
// OPEN_CONDUIT_TS_SIGNOFF names (`make ts-actions-check`). It needs Node,
// so the tests skip without it.
func signoffBinary(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("OPEN_CONDUIT_TS_SIGNOFF")
	if dir == "" {
		t.Skip("run with make ts-actions-check")
	}
	return filepath.Join(dir, "signoff-extension")
}

// signoffDesk starts the package in mode under a real host, configured
// with a signoff entry naming the local operator as the approver of
// extensionScope, and returns it as the host reaches it.
func signoffDesk(t *testing.T, mode ...string) *extproc.Remote {
	t.Helper()
	bin := signoffBinary(t)
	raw, err := exec.Command(bin, append([]string{"package-manifest"}, mode...)...).Output()
	if err != nil {
		t.Fatalf("%s package-manifest: %v", bin, err)
	}
	m, err := protocol.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	e := newExtEnv(t)
	o := e.options(m.Name)
	o.Configure = func() protocol.ConfigureParams {
		return protocol.ConfigureParams{Generation: "generation-1", Entries: []protocol.ConfigEntry{{
			ScopeID: string(extensionScope), Type: "signoff", Name: "signoff", Config: json.RawMessage(`{"approvers":["operator:local"]}`),
		}}}
	}
	return e.load(e.install(m, bin), e.deps(), o)
}

// signoffActions is the package's action, panel and request provider.
type signoffActions interface {
	extension.ActionProvider
	extension.PanelProvider
	extension.RequestProvider
}

// signoffProvider is the package's provider as the host reaches it.
func signoffProvider(t *testing.T, r *extproc.Remote) signoffActions {
	t.Helper()
	a, ok := r.Actions()
	if !ok {
		t.Fatal("signoff declares no actions")
	}
	p, ok := a.(signoffActions)
	if !ok {
		t.Fatal("the host's action provider reports no requests")
	}
	return p
}

// signoffTargets are an open sign-off's Work and its scope, where nothing
// is outstanding to decide.
func signoffTargets() (open, scope extension.ActionTarget) {
	s := domain.Scope{ID: extensionScope, Name: "notes"}
	w := domain.Work{ID: "signoff-w1", Kind: "signoff.request", ScopeID: extensionScope, State: domain.WorkWaiting,
		CorrelationKeys: []domain.CorrelationKey{{Source: "signoff", ExternalID: "r1"}},
		Context:         domain.Payload{Schema: "signoff.request.v1", Data: json.RawMessage(`{"subject":"Ship 2.0","approvers":["operator:local"],"requested_by":"operator:local"}`)}}
	return extension.ActionTarget{Scope: s, Work: &w}, extension.ActionTarget{Scope: s}
}

func signoffActionFixture(p extension.ActionProvider) conformance.ActionFixture {
	open, scope := signoffTargets()
	bad := "maybe"
	return conformance.ActionFixture{Provider: p, Available: open, Unavailable: scope, Action: "decide", Input: "approve", BadInput: &bad,
		Caller: extension.LocalOperator, Stranger: extension.Caller{Kind: "slack_user", ID: "U9"}, EventType: "signoff.decided"}
}

// The TypeScript sign-off desk, served by the SDK in its own process,
// meets the shared action, panel and request contracts as the host
// reaches it, the decision read back through the host's Work events.
func TestTSSignoffContracts(t *testing.T) {
	r := signoffDesk(t)
	p := signoffProvider(t, r)
	open, scope := signoffTargets()
	conformance.RunActions(t, func() conformance.ActionFixture { return signoffActionFixture(p) })
	conformance.RunPanels(t, func() conformance.PanelFixture {
		return conformance.PanelFixture{Provider: p, Shown: open, Hidden: scope}
	})
	conformance.RunRequests(t, func() conformance.RequestFixture {
		return conformance.RequestFixture{Provider: p, Answerable: open, Others: []extension.ActionTarget{scope}}
	})
	// The scope's start action plans the request its route opens as Work.
	plan, err := p.Invoke(context.Background(), extension.ActionCall{Target: scope, Action: "request", Input: "Ship 2.1", Caller: extension.LocalOperator})
	if err != nil || plan.Event.Type != "signoff.requested" || plan.Event.CorrelationKey == nil {
		t.Fatalf("request: %+v %v", plan, err)
	}
	if got := r.Annotate(context.Background(), *open.Work); len(got) != 1 || got[0].Value != "waiting" {
		t.Fatalf("annotations: %+v", got)
	}
	probes := r.Probes()
	if len(probes) != 1 || probes[0].Name != "approver" {
		t.Fatalf("probes: %+v", probes)
	}
	res, err := probes[0].Run(context.Background(), map[string]string{"name": "slack_user:U123"})
	if out, _ := json.Marshal(res.Output); err != nil || string(out) != `{"id":"U123","kind":"slack_user"}` {
		t.Fatalf("probe: %+v %v", res, err)
	}
	// A probe that ran and failed answers its own fixed reason.
	if _, err := probes[0].Run(context.Background(), map[string]string{"name": "U123"}); err == nil || err.Error() != "an approver is kind:id, such as operator:local or slack_user:U123" {
		t.Fatalf("probe of a bad name: %v", err)
	}
}

// The negative controls: a desk that lets anyone decide, shows a button
// for an action it doesn't offer, or names one on a request, fails the
// contract its defect breaks.
func TestTSSignoffWeakenedDesksFail(t *testing.T) {
	signoffBinary(t)
	open, scope := signoffTargets()
	for mode, c := range map[string]struct {
		check func(signoffActions) error
		fails string
	}{
		"lenient": {func(p signoffActions) error { return conformance.CheckActions(signoffActionFixture(p)) }, "unrecognised caller"},
		"stray": {func(p signoffActions) error {
			return conformance.CheckPanels(conformance.PanelFixture{Provider: p, Shown: open, Hidden: scope})
		}, "does not list here"},
		"loose": {func(p signoffActions) error {
			return conformance.CheckRequests(conformance.RequestFixture{Provider: p, Answerable: open})
		}, "not offered"},
	} {
		t.Run(mode, func(t *testing.T) {
			err := c.check(signoffProvider(t, signoffDesk(t, mode)))
			if err == nil || !strings.Contains(err.Error(), c.fails) {
				t.Fatalf("the %s desk: %v, want a failure saying %q", mode, err, c.fails)
			}
		})
	}
}
