package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/bootstrap"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// harnessEraser erases through the harness's scheduler, to the end.
type harnessEraser struct{ h *managementHarness }

func (e harnessEraser) EraseWork(ctx context.Context, work domain.ID, by string, shared bool, record func(storage.Tx) error) (runtime.Erasure, error) {
	if out, err := e.h.scheduler.RequestErasure(ctx, work, by, shared, record); err != nil {
		return out, err
	}
	return e.h.scheduler.Erase(ctx, work)
}

// An Event that two pieces of Work hold is erased with either only when asked
// for by name: without --shared the other is named and nothing changes, over
// the API and the command line alike.
func TestErasingASharedEventIsAskedForByName(t *testing.T) {
	h := newManagementHarness(t)
	ctx, c := context.Background(), h.operatorClient()
	said := client.Payload{Schema: "fixture.said.v1", Data: json.RawMessage(`{"text":"zanzibar"}`)}
	work := func(key string) string {
		t.Helper()
		out, err := c.CreateWork(ctx, client.WorkRequest{ScopeID: "ops", Kind: "fixture.work", Context: &said, Binding: "run"}, key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.CancelWork(ctx, out.Work.ID, out.Work.Revision, "moot", "cancel-"+key); err != nil {
			t.Fatal(err)
		}
		return out.Work.ID
	}
	one, two := work("one"), work("two")
	now := h.clock.Now()
	if err := h.store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		if _, _, err := runtime.AcceptInTx(tx, "ops", domain.Event{ID: "fixture/both", Type: "fixture.reported", Source: "fixture", DeliveryID: "both", WorkID: domain.ID(one), OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: said.Schema, Data: said.Data}}); err != nil {
			return err
		}
		return tx.MarkRouted("fixture/both", domain.ID(two), "fixture")
	}); err != nil {
		t.Fatal(err)
	}
	says := func() string {
		t.Helper()
		e, err := c.Event(ctx, "fixture/both")
		if err != nil {
			t.Fatal(err)
		}
		return string(e.Data.Data)
	}
	_, errOut, code := h.cli("work", "erase", one)
	if code != 1 || !strings.Contains(errOut, "events_shared") || !strings.Contains(errOut, two) || !strings.Contains(errOut, "--shared") {
		t.Fatalf("erasing without --shared: %d %s", code, errOut)
	}
	if w, err := c.Work(ctx, one); err != nil || w.Erased != nil || !strings.Contains(says(), "zanzibar") {
		t.Fatalf("a refusal changed something: %+v %v %s", w, err, says())
	}
	var out client.ErasedWork
	h.mustCLI(&out, "work", "erase", one, "--shared")
	if out.WorkID != one || out.State != client.ErasureDone {
		t.Fatalf("erased: %+v", out)
	}
	if strings.Contains(says(), "zanzibar") {
		t.Fatalf("the shared Event still says %s", says())
	}
	if w, err := c.Work(ctx, two); err != nil || w.Erased != nil || w.Context == nil || !strings.Contains(string(w.Context.Data), "zanzibar") {
		t.Fatalf("the other Work's own words went: %+v %v", w, err)
	}
	// Erasing the other one isn't refused: what they shared has no words left.
	h.mustCLI(&out, "work", "erase", two)
}

// Every extension built from this repository is told when Work is erased, those
// that keep no words of it too, so an operator isn't told that one of them may
// still have some. The setup extension is a module of its own, which follows the
// SDK's releases: an erasure's answer names it while it runs and isn't told.
func TestBundledExtensionsAreToldOfAnErasure(t *testing.T) {
	releaseLayout(t)
	told := 0
	for _, m := range bootstrap.BundledManifests() {
		if !m.RunsOnHost() {
			continue
		}
		if told++; !m.Provides.WorkErased {
			t.Errorf("%s doesn't take part in an erasure: implement extension.WorkEraser, or say it keeps no words (extension.NoWords, sdk.NothingToErase)", m.Name)
		}
	}
	if told < 20 {
		t.Fatalf("only %d extensions were looked at", told)
	}
}
