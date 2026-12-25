package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// answering is a provider of instances that answers with err, and remembers the
// IDs it was asked about.
type answering struct {
	extension.InstancesOnly
	err  error
	made map[string]bool
	ids  []string
}

func (*answering) Accesses() []extension.ResourceAccess {
	return []extension.ResourceAccess{{Name: "use", Kind: "thing"}}
}

func (p *answering) MakeInstance(_ context.Context, r extension.InstanceRequest) (extension.Instance, error) {
	p.ids = append(p.ids, r.ID)
	if p.err != nil {
		return extension.Instance{}, p.err
	}
	p.made[r.ID] = true
	return extension.Instance{Ref: "thing-1"}, nil
}

func (p *answering) ReachInstance(_ context.Context, r extension.InstanceRequest, _ string) (extension.InstanceReach, error) {
	if p.err == nil && !p.made[r.ID] {
		return extension.InstanceReach{}, extension.ErrResourceNotFound
	}
	return extension.InstanceReach{Handle: map[string]string{"at": "thing-1"}}, p.err
}

func (p *answering) RemoveInstance(_ context.Context, r extension.InstanceRequest) error {
	if p.err == nil {
		delete(p.made, r.ID)
	}
	return p.err
}

// A provider that can't say what happened is asked again under the same ID, at
// growing intervals, and after a while doctor names what needs a person. An
// instance that turns out to be gone is let go of only once its provider has said
// that nothing is left, and only then can the run have another.
func TestInstancesUntilTheirProviderKnows(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	d := &daemon{coord: store, ctx: ctx, now: func() time.Time { return now }, log: slog.New(slog.DiscardHandler), nudge: make(chan struct{}, 1), reported: map[string]string{}, reportedAt: map[string]time.Time{}}
	p := &answering{made: map[string]bool{}, err: errors.New("no answer")}
	d.resources.providers.set(map[string]extension.ResourceProvider{"things": p})
	by := extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"}
	in := func(fn func(storage.Tx) error) {
		t.Helper()
		if err := store.Transact(ctx, storage.Guard{Now: now}, fn); err != nil {
			t.Fatal(err)
		}
	}
	in(func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "s", Name: "s"}, 0); err != nil {
			return err
		}
		return tx.PutWork(domain.Work{ID: "w", ScopeID: "s", Kind: "fixture.item", State: domain.WorkReady}, 0)
	})
	ask := func(id string) (i runtime.Instance, found runtime.InstanceAsked) {
		t.Helper()
		in(func(tx storage.Tx) (err error) {
			i, found, err = runtime.AskInstanceInTx(tx, now, runtime.InstanceAsk{By: by, Kind: "thing",
				Grant: extension.ResourceGrant{Name: "it", Provider: "things", Config: json.RawMessage(`{}`), BelongsTo: extension.BelongsToWork, Limit: 1}}, id)
			return err
		})
		return i, found
	}
	// pass is one of the host's, with what it began.
	pass := func() (all []runtime.Instance) {
		t.Helper()
		d.instances.due.Store(true)
		d.reconcileInstances()
		d.wg.Wait()
		in(func(tx storage.Tx) (err error) {
			all, err = runtime.InstancesInTx(tx)
			return err
		})
		return all
	}
	doctor := func() (check runtime.Check) {
		t.Helper()
		pass()
		check = runtime.Check{Status: runtime.CheckOK}
		d.instances.check(&check)
		return check
	}

	ask("oc-one")
	d.o.DryRun = true
	if pass(); len(p.ids) != 0 {
		t.Errorf("a dry run asked the provider about %q", p.ids)
	}
	if _, err = d.acquireInstance(ctx, extension.Authority{ScopeID: "s", WorkID: "w", ExecutionID: "x", Resources: []extension.ResourceGrant{{Name: "it", Provider: "things", Access: p.Accesses()}}}, acquireInput{Resource: "it"}); err == nil || !strings.Contains(err.Error(), "dry run") {
		t.Errorf("asked in a dry run: %v", err)
	}
	d.o.DryRun = false
	pass()
	if pass(); len(p.ids) != 1 {
		t.Fatalf("it was asked %d times at once, want it left alone for a while", len(p.ids))
	}
	if check := doctor(); check.Status != runtime.CheckOK {
		t.Errorf("after one try doctor says %+v", check)
	}
	for range instanceStuck {
		now = now.Add(time.Hour)
		pass()
	}
	if check := doctor(); check.Status != runtime.CheckWarn || check.Code != "outcome_unknown" || len(check.Items) != 1 || !strings.Contains(check.Items[0], "oc-one") || !strings.Contains(check.Items[0], "of work w") {
		t.Errorf("after %d tries doctor says %+v", len(p.ids), check)
	}
	if got := d.instances.counts(); got[[2]string{"things", "unknown"}] != 1 || len(got) != 1 {
		t.Errorf("the gauge has %v", got)
	}
	if i, found := ask("oc-two"); found != runtime.InstanceJoined || i.ID != "oc-one" {
		t.Errorf("asked for again it was %s %s, want the one that isn't settled", found, i.ID)
	}
	p.err, now = nil, now.Add(time.Hour)
	all := pass()
	if len(all) != 1 || all[0].State != runtime.InstanceReady || all[0].Ref != "thing-1" {
		t.Fatalf("once it answers: %+v", all)
	}
	for _, id := range p.ids {
		if id != "oc-one" {
			t.Errorf("the provider was asked about %q, want oc-one each time", p.ids)
		}
	}

	delete(p.made, "oc-one")
	var refused *extension.OperationError
	if _, err = d.reachInstance(ctx, p, all[0], "use"); !errors.As(err, &refused) || refused.Code != "lost" {
		t.Errorf("reaching one that is gone: %v", err)
	}
	d.wg.Wait()
	if i, found := ask("oc-three"); found != runtime.InstanceNew || i.ID != "oc-three" {
		t.Errorf("after one was lost, another ask found %s %s", found, i.ID)
	}
	pass()

	p.err = errors.New("no answer")
	in(func(tx storage.Tx) error {
		w, err := tx.Work("w")
		if err != nil {
			return err
		}
		w.State = domain.WorkCompleted
		return tx.PutWork(w, w.Revision)
	})
	for range instanceStuck {
		pass()
		now = now.Add(time.Hour)
	}
	if check := doctor(); check.Status != runtime.CheckWarn || check.Code != "cleanup_failed" {
		t.Errorf("a removal that keeps failing: doctor says %+v", check)
	}
	p.err = nil
	now = now.Add(time.Hour)
	if all = pass(); len(all) != 0 || len(p.made) != 0 {
		t.Errorf("its Work ended and its provider answers, and there is still %+v, %v", all, p.made)
	}
}

func TestInstanceCodes(t *testing.T) {
	for want, err := range map[string]error{
		"branch_limit":         &extension.OperationError{Code: "branch_limit", Message: "no more"},
		"provider_unavailable": errNoProvider,
		"timed_out":            context.DeadlineExceeded,
		"internal":             &protocol.Error{Code: "internal"},
		"provider_failed":      errors.New("whatever"),
	} {
		if got := instanceCode(err); got != want {
			t.Errorf("%v has code %s, want %s", err, got, want)
		}
	}
}
