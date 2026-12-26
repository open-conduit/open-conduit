package integration_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/storage"
)

func (e *trEnv) actions(more ...*tracker.Ingress) tracker.Actions {
	return tracker.Actions{Store: e.store, Entries: append([]*tracker.Ingress{e.adapter}, more...)}
}

// The claim action meets the shared action contract: offered on its entry's
// scope (not on Work or another scope), only to an operator, for an issue key
// of the teams or projects the entry reads.
func TestTrackerClaimActionContract(t *testing.T) {
	eachTracker(t, false, func(t *testing.T, e *trEnv) {
		f := e.f
		f.addIssue(f.key1, "Header wobbles", f.open)
		here, bad := extension.ActionTarget{Scope: e.scope()}, "12"
		conformance.RunActions(t, func() conformance.ActionFixture {
			return conformance.ActionFixture{Provider: e.actions(), Available: here, Unavailable: extension.ActionTarget{Scope: here.Scope, Work: &domain.Work{ID: "w"}},
				Action: tracker.ActionClaim, Input: strings.ToLower(f.key1), BadInput: &bad, Caller: extension.LocalOperator,
				Stranger: extension.Caller{Kind: "github", ID: "octocat"}, EventType: f.typ + tracker.SuffixClaimRequested}
		})
		if acts, _ := e.actions().Actions(context.Background(), extension.ActionTarget{Scope: domain.Scope{ID: "other"}}); len(acts) != 0 {
			t.Fatalf("claim offered on another scope: %+v", acts)
		}
		acts, _ := e.actions().Actions(context.Background(), here)
		for input, takes := range map[string]bool{f.key1: true, strings.ToLower(f.key1): true, "12": false, "OPS-1": false, f.key1 + "0x": false} {
			if acts[0].Takes(input) != takes {
				t.Errorf("the claim takes %s: %v", input, !takes)
			}
		}
	})
}

// What can't be claimed is refused as what it is, and leaves no Event.
func TestTrackerClaimActionRefuses(t *testing.T) {
	eachTracker(t, false, func(t *testing.T, e *trEnv) {
		f := e.f
		// An issue whose last Work was in another scope, which keeps its news.
		f.addIssue(f.key2, "Footer too", f.open, "backlog")
		e.read(func(tx storage.Tx) error {
			if err := tx.PutScope(domain.Scope{ID: "old", Name: "old"}, 0); err != nil {
				return err
			}
			return tx.PutWork(domain.Work{ID: "w-old", Kind: tracker.WorkKind(f.typ), ScopeID: "old", State: domain.WorkReady,
				CorrelationKeys: []domain.CorrelationKey{{Source: f.ns, ExternalID: "issue/" + f.key2}}}, 0)
		})
		refused := func(input, code string, says ...string) {
			t.Helper()
			_, err := e.claim(input)
			var oe *extension.OperationError
			if !errors.As(err, &oe) || oe.Code != code {
				t.Fatalf("a claim of %q: %v, want %s", input, err, code)
			}
			for _, s := range says {
				if !strings.Contains(oe.Message, s) {
					t.Errorf("a claim of %q: %q lacks %q", input, oe.Message, s)
				}
			}
		}
		refused("the header", "invalid_input", "such as "+strings.Split(f.key1, "-")[0]+"-12")
		refused(f.key3, "not_found", f.key3)
		refused("HR-1", "not_claimable", "HR-1", f.scope)
		refused(f.key2, "already_claimed", "w-old", "ready")
		e.cancelWork("w-old")
		refused(f.key2, "other_scope", "scope old", "w-old", "reopen it")
		if e.claims() != 0 || e.works() != 0 {
			t.Fatalf("%d claims and %d Works", e.claims(), e.works())
		}
	})
}

// A scope with two entries of a tracker has one claim action, which gives an
// issue to the entry that reads its team or project, and finds the Work that
// has it under either's namespace.
func TestTrackerClaimPicksTheEntryThatReadsTheIssue(t *testing.T) {
	eachTracker(t, false, func(t *testing.T, e *trEnv) {
		f, ctx := e.f, context.Background()
		second := map[string]func(*testing.T, *ghClock) *trackerFake{
			"linear": func(t *testing.T, c *ghClock) *trackerFake { return linearFakeWith(t, c, `["OPS"]`) },
			"jira":   func(t *testing.T, c *ghClock) *trackerFake { return jiraFakeWith(t, c, `{}`, false, `["OPS"]`) },
		}[f.typ](t, e.clock)
		t.Cleanup(second.close)
		second.settings.Namespace = f.typ + "/ops"
		second.addIssue("OPS-7", "Disk full", second.open)
		f.addIssue(f.key1, "Header wobbles", f.open)
		a := e.actions(tracker.NewIngress(second.settings, second.service(e.clock.Now), e.clock.Now, tracker.IngressOptions{Store: e.store}))
		claim := func(key string) (extension.ActionPlan, error) {
			return a.Invoke(ctx, extension.ActionCall{Target: extension.ActionTarget{Scope: e.scope()}, Action: tracker.ActionClaim, Input: key, Caller: extension.LocalOperator})
		}
		for key, ns := range map[string]string{f.key1: f.ns, "OPS-7": f.typ + "/ops"} {
			plan, err := claim(key)
			if err != nil || *plan.Event.CorrelationKey != (domain.CorrelationKey{Source: ns, ExternalID: "issue/" + key}) {
				t.Fatalf("a claim of %s: %+v %v", key, plan.Event.CorrelationKey, err)
			}
		}
		e.read(func(tx storage.Tx) error {
			return tx.PutWork(domain.Work{ID: "w-ops", Kind: tracker.WorkKind(f.typ), ScopeID: domain.ID(f.scope), State: domain.WorkReady,
				CorrelationKeys: []domain.CorrelationKey{{Source: f.typ + "/ops", ExternalID: "issue/OPS-7/generation/reopen-1"}}}, 0)
		})
		var oe *extension.OperationError
		if _, err := claim("OPS-7"); !errors.As(err, &oe) || oe.Code != "already_claimed" || !strings.Contains(oe.Message, "w-ops") {
			t.Fatalf("a claim of OPS-7, which has Work: %v", err)
		}
	})
}
