package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// unerasingArchive is an event archive that can't erase what it holds.
type unerasingArchive struct{ storage.EventArchive }

// TestErasureRefusals: an Event other Work also holds, and an archive that
// can't erase, are each a refusal that says what is in the way and changes
// nothing, with the Event in the live log and with it archived.
func TestErasureRefusals(t *testing.T) {
	refuseErasures(t, func(t *testing.T) (storage.Store, storage.EventArchive) {
		ctx := context.Background()
		s, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		a, err := sqlite.ArchiveBackend.Open(ctx, filepath.Join(t.TempDir(), "archive"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		return s, a
	})
}

// The same with the state and the archive on a real PostgreSQL server.
func TestPostgresErasureRefusals(t *testing.T) {
	dsn := pgDSN(t)
	refuseErasures(t, func(t *testing.T) (storage.Store, storage.EventArchive) {
		ctx := context.Background()
		s, err := postgres.Open(ctx, pgLocation(dsn, dsn.Host, pgSchema(t, dsn), "erase-refusals"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		a, err := postgres.ArchiveBackend.Open(ctx, pgLocation(dsn, dsn.Host, pgSchema(t, dsn), "erase-refusals-archive"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		return s, a
	})
}

func refuseErasures(t *testing.T, open func(*testing.T) (storage.Store, storage.EventArchive)) {
	for name, archived := range map[string]bool{"live": false, "archived": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store, archive := open(t)
			if !archived {
				archive = nil
			}
			h := newHarness(t, managementConfig, nil, nil, true, store)
			c := h.operatorClient()
			said := client.Payload{Schema: "fixture.said.v1", Data: json.RawMessage(`{"text":"` + erasedWord + `"}`)}
			ended := func(key string) domain.ID {
				t.Helper()
				out, err := c.CreateWork(ctx, client.WorkRequest{ScopeID: "ops", Kind: "fixture.work", Context: &said, Binding: "run"}, key)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = c.CancelWork(ctx, out.Work.ID, out.Work.Revision, "moot", "cancel-"+key); err != nil {
					t.Fatal(err)
				}
				return domain.ID(out.Work.ID)
			}
			one, two := ended("one"), ended("two")
			now := h.clock.Now()
			if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
				if _, _, err := runtime.AcceptInTx(tx, "ops", domain.Event{ID: "fixture/both", Type: "fixture.reported", Source: "fixture", DeliveryID: "both", WorkID: one, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: said.Schema, Data: said.Data}}); err != nil {
					return err
				}
				return tx.MarkRouted("fixture/both", two, "fixture")
			}); err != nil {
				t.Fatal(err)
			}
			scheduler := func(archive storage.EventArchive) *runtime.Scheduler {
				t.Helper()
				s, err := runtime.NewScheduler(store, h.clock.Now, h.router, runtime.SchedulerOptions{Owner: "daemon", Generation: "1", EventArchive: archive, Erasing: runtime.ErasureHost{Archive: "cellar"}})
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := scheduler(archive)
			// both is the shared Event's words, from wherever they are.
			both := func() string {
				t.Helper()
				var a domain.AcceptedEvent
				err := storage.View(ctx, store, h.clock.Now(), func(tx storage.Tx) (err error) { a, err = tx.Event("fixture/both"); return err })
				if err == nil && a.Retired != archived {
					t.Fatalf("the shared Event is archived: %v, want %v", a.Retired, archived)
				}
				if err == nil && archived {
					a, err = archive.Event(ctx, "fixture/both")
				}
				if err != nil {
					t.Fatal(err)
				}
				return string(a.Event.Data.Data)
			}
			if archived {
				later := now.Add(time.Hour)
				if _, err := s.ArchiveEvents(ctx, runtime.ArchivePolicy{FinishedBefore: later, UnmatchedBefore: later}, 200); err != nil {
					t.Fatal(err)
				}
			}
			state := func() string {
				t.Helper()
				var out strings.Builder
				if err := storage.View(ctx, store, h.clock.Now(), func(tx storage.Tx) error {
					out.Reset()
					works, err := tx.ListWorks()
					events, eventsErr := tx.Events(0, 0)
					audits, auditsErr := tx.AuditRecords(0, 0)
					b, jsonErr := json.Marshal([]any{works, events, audits})
					out.Write(b)
					return errors.Join(err, eventsErr, auditsErr, jsonErr)
				}); err != nil {
					t.Fatal(err)
				}
				return out.String() + both()
			}
			refused := func(s *runtime.Scheduler, want func(error) bool) {
				t.Helper()
				before := state()
				audit := func(tx storage.Tx) error {
					_, err := tx.AppendAudit(domain.AuditRecord{Action: "erase", Outcome: domain.AuditOK})
					return err
				}
				if _, err := s.RequestErasure(ctx, one, "operator:alice", false, audit); !want(err) {
					t.Fatalf("refused with %v", err)
				}
				if after := state(); after != before {
					t.Fatalf("a refusal changed\n%s\nto\n%s", before, after)
				}
				if owed, err := s.PendingErasures(ctx); err != nil || len(owed) > 0 {
					t.Fatalf("a refusal left an erasure to do: %v %v", owed, err)
				}
			}
			refused(s, func(err error) bool {
				var shared *runtime.ErasureSharedError
				return errors.As(err, &shared) && slices.Equal(shared.Works, []domain.ID{two}) && shared.Events == 1
			})
			if archived {
				refused(scheduler(unerasingArchive{archive}), func(err error) bool {
					var unable *runtime.ErasureArchiveError
					return errors.As(err, &unable) && unable.Archive == "cellar"
				})
			}
			if !strings.Contains(both(), erasedWord) {
				t.Fatal("the shared Event had no words, so this shows nothing")
			}

			// Asked for by name, it goes, and the other Work's own words stay.
			if _, err := s.RequestErasure(ctx, one, "operator:alice", true, nil); err != nil {
				t.Fatal(err)
			}
			if e, err := s.Erase(ctx, one); err != nil || e.DoneAt.IsZero() {
				t.Fatalf("erasing with the shared Event: %+v %v", e, err)
			}
			if left := both(); strings.Contains(left, erasedWord) {
				t.Fatalf("the shared Event still says %s", left)
			}
			if w, err := c.Work(ctx, string(two)); err != nil || w.Erased != nil || w.Context == nil || !strings.Contains(string(w.Context.Data), erasedWord) {
				t.Fatalf("the other Work's own words went: %+v %v", w, err)
			}
		})
	}
}
