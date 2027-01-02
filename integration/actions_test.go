package integration_test

import (
	"context"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// approveProvider offers "approve" on the ops scope; it grants only the
// local operator answering "yes".
type approveProvider struct{}

func (approveProvider) Actions(_ context.Context, t extension.ActionTarget) ([]extension.Action, error) {
	if t.Scope.ID != "ops" || t.Work != nil {
		return nil, nil
	}
	return []extension.Action{{ID: "approve", Label: "Approve the request", Prompt: "type yes"}}, nil
}

func (approveProvider) Invoke(_ context.Context, c extension.ActionCall) (extension.ActionPlan, error) {
	switch {
	case c.Action != "approve":
		return extension.ActionPlan{}, &extension.OperationError{Code: "unknown_action", Message: "no such action"}
	case c.Caller != extension.LocalOperator:
		return extension.ActionPlan{}, &extension.OperationError{Code: "not_allowed", Message: "only the operator approves"}
	case c.Input != "yes":
		return extension.ActionPlan{}, &extension.OperationError{Code: "not_outstanding", Message: "nothing is waiting for that answer"}
	}
	return extension.ActionPlan{Event: domain.Event{Type: "fixture.approved", CorrelationKey: &domain.CorrelationKey{Source: "fixture", ExternalID: "request/1"}}, Message: "approved"}, nil
}

// Actions are listed and invoked through the management API: the provider
// authorises each call, a refusal comes back as its code and message and
// leaves no Event, and a granted call's Event is accepted under
// core.action, which no posted Event can carry.
func TestManagementActions(t *testing.T) {
	h := newManagementHarness(t)
	h.actions = map[string]extension.ActionProvider{"fixture": approveProvider{}}
	ctx := context.Background()
	c := h.operatorClient()
	count := func() int {
		page, err := c.Events(ctx, url.Values{"limit": {"200"}})
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Items)
	}

	var listed []client.Action
	h.mustCLI(&listed, "actions", "list", "--json", "--scope", "ops")
	if len(listed) != 1 || !reflect.DeepEqual(listed[0], client.Action{Provider: "fixture", ID: "approve", Label: "Approve the request", Prompt: "type yes"}) {
		t.Fatalf("listed: %+v", listed)
	}

	before := count()
	_, errOut, code := h.cli("actions", "run", "fixture", "approve", "--scope", "ops", "--input", "no")
	if code != 1 || !strings.Contains(errOut, "not_outstanding") || !strings.Contains(errOut, "nothing is waiting for that answer") {
		t.Fatalf("refusal: %d %s", code, errOut)
	}
	if _, errOut, code = h.cli("actions", "run", "nobody", "approve", "--scope", "ops", "--input", "yes"); code != 1 || !strings.Contains(errOut, "not_found") {
		t.Fatalf("unknown provider: %d %s", code, errOut)
	}
	if count() != before {
		t.Fatal("a refused action left an Event")
	}

	var res client.ActionResult
	h.mustCLI(&res, "actions", "run", "fixture", "approve", "--scope", "ops", "--input", "yes", "--key", "a1")
	if res.Message != "approved" || res.Event.Type != "fixture.approved" || res.Event.Source != extension.ActionSource || res.Event.DeliveryID != "fixture/approve/a1" || res.Event.CausationID != "" || res.Event.ScopeID != "ops" {
		t.Fatalf("granted: %+v", res)
	}
	var again client.ActionResult
	h.mustCLI(&again, "actions", "run", "fixture", "approve", "--scope", "ops", "--input", "yes", "--key", "a1")
	if again.Event.ID != res.Event.ID || count() != before+1 {
		t.Fatalf("replay accepted a second Event: %+v", again)
	}

	// The same family and key posted as an Event carries the operator's
	// manual source, never the action's.
	var posted client.Event
	h.mustCLI(&posted, "events", "emit", "--scope-id", "ops", "--type", "fixture.approved", "--delivery-id", "forged", "--key-source", "fixture", "--key-external-id", "request/1", "--key", "f1")
	if posted.Source != "core.manual" {
		t.Fatalf("posted event source: %+v", posted)
	}
}

// startProvider offers start, which takes an opening message.
type startProvider struct{ got *string }

func (startProvider) Actions(context.Context, extension.ActionTarget) ([]extension.Action, error) {
	return []extension.Action{{ID: "start", Label: "Start", Opening: "What first?"}}, nil
}

func (p startProvider) Invoke(_ context.Context, c extension.ActionCall) (extension.ActionPlan, error) {
	*p.got = c.Opening
	return extension.ActionPlan{Event: domain.Event{Type: "fixture.started"}}, nil
}

// An opening message is limited in characters, not bytes, so one the web
// view's box lets through is never refused for its language; and an action
// that takes none refuses it.
func TestManagementActionOpening(t *testing.T) {
	h := newManagementHarness(t)
	var got string
	h.actions = map[string]extension.ActionProvider{"fixture": startProvider{&got}, "plain": approveProvider{}}
	ctx, c, ops := context.Background(), h.operatorClient(), client.ActionTarget{ScopeID: "ops"}
	full := strings.Repeat("設", extension.MaxActionOpening)
	if _, err := c.InvokeActionOpening(ctx, ops, "fixture", "start", "", full, "o1"); err != nil || got != full {
		t.Fatalf("a full opening of three-byte characters: %v, provider got %d bytes", err, len(got))
	}
	if _, err := c.InvokeActionOpening(ctx, ops, "fixture", "start", "", full+"a", "o2"); err == nil || !strings.Contains(err.Error(), "over 8192 characters") {
		t.Fatalf("one character over: %v", err)
	}
	if _, err := c.InvokeActionOpening(ctx, ops, "plain", "approve", "yes", "hello", "o3"); err == nil || !strings.Contains(err.Error(), "opening_not_taken") {
		t.Fatalf("an action that takes none: %v", err)
	}
}

// patternProvider offers an action for each pattern, asking for input.
type patternProvider struct {
	approveProvider
	patterns map[string]string
}

func (p patternProvider) Actions(context.Context, extension.ActionTarget) (out []extension.Action, err error) {
	for id, pattern := range p.patterns {
		out = append(out, extension.Action{ID: id, Label: "Take it", Prompt: "which", Pattern: pattern})
	}
	return out, nil
}

// An action's pattern reaches a client, and one no client could use is left
// out without losing the action.
func TestManagementActionPattern(t *testing.T) {
	h := newManagementHarness(t)
	h.actions = map[string]extension.ActionProvider{"fixture": patternProvider{patterns: map[string]string{
		"keyed": "(?i:ENG)-[0-9]+", "broken": "ENG-(", "long": strings.Repeat("a", extension.MaxActionPattern+1)}}}
	actions, err := h.operatorClient().Actions(context.Background(), client.ActionTarget{ScopeID: "ops"})
	got := map[string]string{}
	for _, a := range actions {
		got[a.ID] = a.Pattern
	}
	if want := map[string]string{"keyed": "(?i:ENG)-[0-9]+", "broken": "", "long": ""}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("patterns: %v %v", got, err)
	}
}

// panelProvider is approveProvider with panels on the ops scope: one with
// buttons for a listed and an unlisted action, one over the limits, and a
// second that repeats the first's ID.
type panelProvider struct{ approveProvider }

func (panelProvider) Panels(_ context.Context, t extension.ActionTarget) ([]extension.Panel, error) {
	if t.Scope.ID != "ops" || t.Work != nil {
		return nil, nil
	}
	good := extension.Panel{ID: "request", Title: "Request", Sections: []extension.PanelSection{
		{Text: "Deploy 1.2?", Fields: []extension.PanelField{{Name: "by", Value: "ana"}}, Actions: []string{"approve", "reject"}},
	}}
	bad := extension.Panel{ID: "bad", Title: "Bad", Sections: []extension.PanelSection{{Links: []extension.PanelLink{{Label: "x", URL: "javascript:alert(1)"}}}}}
	return []extension.Panel{good, bad, good}, nil
}

// saidProvider shows a conversation on the ops scope, its lines by several
// people.
type saidProvider struct{ approveProvider }

func (saidProvider) Panels(_ context.Context, t extension.ActionTarget) ([]extension.Panel, error) {
	return []extension.Panel{{ID: "said", Title: "Said", Sections: []extension.PanelSection{{Messages: []extension.PanelMessage{
		{From: extension.MessageOperator, By: "operator:ada", Text: "hello"},
		{From: extension.MessageNote, By: "operator:ada", Label: "Changes", Text: "Approved c1"},
		{From: extension.MessageOperator, By: "operator:local", Text: "and me"},
		{From: extension.MessageParticipant, Label: "Assistant", Text: "hi"},
		{From: extension.MessageOperator, Text: "from an extension that doesn't say who"},
	}}}}}, nil
}

// A panel's message names who it is from to everyone but them, who read
// "You": an extension draws one document, and the host knows who is asking.
func TestManagementPanelsNameWhoDidItToEachReader(t *testing.T) {
	h := newManagementHarness(t)
	h.actions = map[string]extension.ActionProvider{"fixture": saidProvider{}}
	as := func(name, role string) *client.Client {
		t.Helper()
		path := filepath.Join(h.state, name+".token")
		h.mustCLI(nil, "auth", "add", name, "--role", role, "--out", path)
		f, err := client.ReadTokenFile(path)
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New(h.endpoint, f.Token)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for who, x := range map[string]struct {
		c    *client.Client
		want []string
	}{
		"ada":       {as("ada", "admin"), []string{"You", "Changes · You", "The operator", "Assistant", "The operator"}},
		"vic":       {as("vic", "view"), []string{"ada", "Changes · ada", "The operator", "Assistant", "The operator"}},
		"the owner": {h.operatorClient(), []string{"ada", "Changes · ada", "You", "Assistant", "The operator"}},
	} {
		panels, err := x.c.Panels(context.Background(), client.ActionTarget{ScopeID: "ops"})
		if err != nil || len(panels) != 1 {
			t.Fatalf("%s: %+v %v", who, panels, err)
		}
		var got []string
		for _, m := range panels[0].Sections[0].Messages {
			got = append(got, m.Who())
		}
		if !reflect.DeepEqual(got, x.want) {
			t.Errorf("%s reads %q, want %q", who, got, x.want)
		}
	}
}

// Panels are served as the provider wrote them, without those that fail
// the document limits or repeat an ID, and each button is resolved to the
// action it names as listed now, or dropped.
func TestManagementPanels(t *testing.T) {
	h := newManagementHarness(t)
	h.actions = map[string]extension.ActionProvider{"fixture": panelProvider{}, "plain": approveProvider{}}
	ctx := context.Background()
	c := h.operatorClient()
	panels, err := c.Panels(ctx, client.ActionTarget{ScopeID: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if len(panels) != 1 || panels[0].Provider != "fixture" || panels[0].ID != "request" || panels[0].Sections[0].Text != "Deploy 1.2?" || panels[0].Sections[0].Fields[0].Value != "ana" {
		t.Fatalf("panels: %+v", panels)
	}
	if a := panels[0].Sections[0].Actions; len(a) != 1 || !reflect.DeepEqual(a[0], client.Action{Provider: "fixture", ID: "approve", Label: "Approve the request", Prompt: "type yes"}) {
		t.Fatalf("buttons: %+v", a)
	}
	if _, err := c.Panels(ctx, client.ActionTarget{ScopeID: "nowhere"}); err == nil {
		t.Fatal("panels of a missing scope")
	}
}
