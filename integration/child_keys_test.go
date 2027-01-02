package integration_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// An agent can't take a PR's news, or an issue nobody has claimed yet, by
// giving child Work its key: the call is refused with a reason, makes nothing,
// and the issue is claimed as it would have been.
func TestChildWorkTakesNoPullOrIssueKey(t *testing.T) {
	e := newToolsEnv(t)
	_, w := e.claim("Header wobbles", "", "bug")
	a := e.start(w.ID)
	pr := e.fake.OpenPull("Someone else's change", "", "their-branch", "h1", ghAlice)
	n := e.fake.OpenIssue("Footer wobbles", "", ghAlice, "bug")
	token, err := e.belt.Issue(context.Background(), extension.Authority{ScopeID: w.ScopeID, WorkID: w.ID, ExecutionID: a.Lease.ExecutionID, Lease: a.Lease,
		ExpiresAt: e.clock.Now().Add(time.Hour), Operations: []string{extension.CreateWork}, WorkKinds: fixtureWorkKinds})
	if err != nil {
		t.Fatal(err)
	}
	create := func(keys ...domain.CorrelationKey) (extension.ToolResult, error) {
		return e.belt.Call(context.Background(), token, extension.ToolCall{Operation: extension.CreateWork, Child: &domain.Work{Kind: "fixture.child", CorrelationKeys: keys}})
	}
	for _, item := range []string{gh.PullKey(pr), gh.IssueKey(n, "")} {
		_, err := create(domain.CorrelationKey{Source: ghNS, ExternalID: item})
		var oe *extension.OperationError
		if !errors.As(err, &oe) || oe.Code != extension.CodeKeyNotYours || !strings.Contains(oe.Message, ghNS+"/"+item) || !strings.Contains(oe.Message, "the github extension") {
			t.Fatalf("child given %s: %v", item, err)
		}
		if held, ok := e.workFor(item); ok {
			t.Fatalf("%s is held by %s after the refusal", item, held.ID)
		}
	}
	e.sync()
	if got, ok := e.workFor(gh.IssueKey(n, "")); !ok || got.Kind != gh.WorkKind || got.ParentID != "" {
		t.Fatalf("the issue wasn't claimed by its route: %+v", got)
	}

	if out, err := create(); err != nil || out.Work == nil || out.Work.ParentID != w.ID {
		t.Fatalf("child with no keys: %+v, %v", out.Work, err)
	}
	own := domain.CorrelationKey{Source: "weekly-report", ExternalID: "2026-52"}
	if out, err := create(own); err != nil || len(out.Work.CorrelationKeys) != 1 || out.Work.CorrelationKeys[0] != own {
		t.Fatalf("child with a key of the agent's own: %+v, %v", out.Work, err)
	}
}

// Which namespaces are taken: an extension's that registered nothing with the
// toolbelt, an entry's that the operator named after neither its extension nor
// its type, and another Work's lineage key. A name that only begins like an
// extension's is free.
func TestChildWorkKeyNamespaces(t *testing.T) {
	h := newToolbeltHarness(t, "persistent")
	ctx := context.Background()
	store, now := h.f.Store, h.f.Clock.Now
	ingress, err := runtime.NewIngress(store, now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := ingress.Register(ctx, "tracker/support", extension.Source{Namespace: "support-desk", ScopeID: "routing-scope"}, &doctorIngress{}, time.Minute); err != nil {
		t.Fatal(err)
	}
	// The entry's extension has stopped: its namespace is still its own.
	ingress.Unregister("tracker/support")
	belt, err := runtime.NewToolbelt(store, now, h.f.Driver.(*schedulerDriver).Router, runtime.ToolbeltOptions{Extensions: func() []string { return []string{"routes-only"} }})
	if err != nil {
		t.Fatal(err)
	}
	authority := h.authority()
	authority.Operations, authority.EventTypes = []string{extension.CreateWork}, nil
	token, err := belt.Issue(ctx, authority)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		source string
		owner  string // what the refusal names; "" when the key is given
	}{
		{"routes-only", "the routes-only extension"},
		{"routes-only/account", "the routes-only extension"},
		{"support-desk", "an extension's entry"},
		{domain.LineageSource, "Open Conduit itself"},
		{"routes-only-ish", ""},
		{"support", ""},
	} {
		key := domain.CorrelationKey{Source: c.source, ExternalID: "item/1"}
		_, err := belt.Call(ctx, token, extension.ToolCall{Operation: extension.CreateWork, Child: &domain.Work{Kind: "fixture.child", CorrelationKeys: []domain.CorrelationKey{key}}})
		holds := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
			_, err := tx.WorkByCorrelation(key)
			return err
		})
		if c.owner == "" {
			if err != nil || holds != nil {
				t.Errorf("%s: refused: %v (%v)", c.source, err, holds)
			}
			continue
		}
		var oe *extension.OperationError
		if !errors.As(err, &oe) || oe.Code != extension.CodeKeyNotYours || !strings.Contains(oe.Message, c.owner) || !errors.Is(holds, storage.ErrNotFound) {
			t.Errorf("%s: %v, held: %v", c.source, err, holds)
		}
	}
}
