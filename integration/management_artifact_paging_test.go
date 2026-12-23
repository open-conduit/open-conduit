package integration_test

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// A page of artifacts carries on where the last ended when an earlier run
// gained or lost artifacts between them.
func TestManagementArtifactPagingSurvivesAnotherRunsChange(t *testing.T) {
	for name, change := range map[string][]string{"gained": {"a0", "a1", "a2"}, "lost": nil} {
		t.Run(name, func(t *testing.T) {
			h := newManagementHarness(t)
			ctx := context.Background()
			write := func(fn func(storage.Tx) error) {
				t.Helper()
				if err := h.store.Transact(ctx, storage.Guard{Now: h.clock.Now()}, fn); err != nil {
					t.Fatal(err)
				}
			}
			refs := func(ids []string) []domain.ArtifactRef {
				var out []domain.ArtifactRef
				for _, id := range ids {
					out = append(out, domain.ArtifactRef{ID: id, Size: 1, MediaType: "text/plain", SHA256: fmt.Sprintf("%064d", 0)})
				}
				return out
			}
			publish := func(work string, ids ...string) {
				t.Helper()
				write(func(tx storage.Tx) error {
					x, err := tx.Execution(domain.ID(work + "/attempt"))
					if err != nil {
						return err
					}
					x.Artifacts = refs(ids)
					return tx.PutExecution(x, x.Revision)
				})
			}
			for _, work := range []string{"a", "b"} {
				write(func(tx storage.Tx) error {
					if err := tx.PutWork(domain.Work{ID: domain.ID(work), Kind: "fixture.work", ScopeID: "ops", State: domain.WorkReady}, 0); err != nil {
						return err
					}
					trigger, _, err := runtime.AcceptInTx(tx, "ops", historyEvent(h.clock, work+"/trigger", work))
					if err != nil {
						return err
					}
					xid := domain.ID(work + "/attempt")
					if err = tx.PutExecution(domain.Execution{ID: xid, WorkID: domain.ID(work), ExecutorBinding: "run", Attempt: 1, State: domain.ExecutionPending, TriggerID: trigger.Event.ID}, 0); err != nil {
						return err
					}
					_, err = tx.Claim(xid, "owner", time.Hour)
					return err
				})
			}
			publish("a", "a0", "a1")
			publish("b", "b0", "b1", "b2")

			c := h.operatorClient()
			first, err := c.Artifacts(ctx, url.Values{"limit": {"3"}})
			if err != nil {
				t.Fatal(err)
			}
			publish("a", change...)
			second, err := c.Artifacts(ctx, url.Values{"limit": {"3"}, "cursor": {first.NextCursor}})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, a := range append(first.Items, second.Items...) {
				got = append(got, a.ID)
			}
			if want := []string{"a0", "a1", "b0", "b1", "b2"}; !slices.Equal(got, want) {
				t.Fatalf("listed %v, want %v", got, want)
			}
		})
	}
}
