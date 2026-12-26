package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

var publishSource = extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}

// pagesOf has the adapter list items, "<id>@<version>", per to a page, in one
// complete generation, and returns how many pages that is.
func pagesOf(f *fixtureIngress, scanID string, per int, items []string) (pages int) {
	f.pages = map[string]extension.Snapshot{}
	for start := 0; start == 0 || start < len(items); start += per {
		end := min(start+per, len(items))
		p := extension.Snapshot{ScanID: scanID, Checkpoint: scanID, Complete: end == len(items)}
		for _, item := range items[start:end] {
			id, version, _ := strings.Cut(item, "@")
			p.Observations = append(p.Observations, fixtureObservation(publishSource, id, version))
		}
		if !p.Complete {
			p.NextCursor = fmt.Sprint(end)
		}
		cursor := ""
		if start > 0 {
			cursor = fmt.Sprint(start)
		}
		f.pages[cursor] = p
		pages++
	}
	return pages
}

func itemsAt(version string, n int) (items []string) {
	for i := range n {
		items = append(items, fmt.Sprintf("item-%04d@%s", i, version))
	}
	return items
}

// TestIngressScanTransactionsDontGrowWithTheSource: no write transaction of a
// scan reads or writes more for a source of three times the items, whether all
// of them are new, none is, or all are gone, since every other write waits for
// it (#1383). Each source is larger than one transaction publishes.
func TestIngressScanTransactionsDontGrowWithTheSource(t *testing.T) {
	most := func(size int) map[string][2]int64 {
		clock := &ingressClock{at: ingressTime}
		db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
		f := newFixtureIngress()
		registerIngress(t, r, "source_a", publishSource, f)
		out := map[string][2]int64{}
		for _, scan := range []struct {
			name           string
			items          []string
			accepted, news int
		}{
			{"all new", itemsAt("v1", size), size, size},
			{"unchanged", itemsAt("v1", size), 0, 0},
			{"all gone", nil, size, 0},
		} {
			pagesOf(f, scan.name, 50, scan.items)
			var rows, statements int64
			db.TimeTransactions(func(x storage.TransactionTiming) {
				// The store's own checkpoints report too, from elsewhere.
				if strings.HasPrefix(x.Name, "runtime.Ingress.") {
					rows, statements = max(rows, x.Rows), max(statements, x.Statements)
				}
			})
			var result runtime.ReconcileResult
			for !result.Complete {
				result = reconcilePage(t, r, "source_a")
			}
			db.TimeTransactions(nil)
			if rows == 0 {
				t.Fatal("no transaction of the scan was timed")
			}
			if len(result.Accepted) != scan.accepted {
				t.Fatalf("%s: %d Events accepted of %d items, want %d", scan.name, len(result.Accepted), size, scan.accepted)
			}
			out[scan.name] = [2]int64{rows, statements}
		}
		return out
	}
	small, large := most(110), most(330)
	for name, got := range large {
		if got[0] > small[name][0] || got[1] > small[name][1] {
			t.Errorf("%s: a transaction took %d rows and %d statements for 330 items, and %d and %d for 110", name, got[0], got[1], small[name][0], small[name][1])
		}
	}
}

// mortalStore is a host's store until the host has made so many write
// transactions. Then it is dead, and nothing it does reaches the database.
type mortalStore struct {
	*sqlite.Store
	left int
	// after, when set, runs after each write transaction.
	after func()
}

var errHostDied = errors.New("the host died")

func (s *mortalStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if s.left == 0 {
		return errHostDied
	}
	s.left--
	err := s.Store.Transact(ctx, g, fn)
	if s.after != nil {
		s.after()
	}
	return err
}

func (s *mortalStore) View(ctx context.Context, fn func(storage.Tx) error) error {
	if s.left == 0 {
		return errHostDied
	}
	return s.Store.View(ctx, fn)
}

// TestIngressPublishesAGenerationWholeHoweverOftenItsHostDies: a generation
// too large for one transaction, whose every host dies after one more, is
// still published whole: each change once and in order, what is absent after
// them, and the checkpoint last. No page of it is asked for again. A scan
// that uses the same ID next sees nothing of the staging it left.
func TestIngressPublishesAGenerationWholeHoweverOftenItsHostDies(t *testing.T) {
	const size, gone = 250, 120
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", publishSource, f)
	before := itemsAt("v1", size)
	for i := range gone {
		before = append(before, fmt.Sprintf("a-gone-%04d@v1", i)) // first by ID, and still published last
	}
	for pages := pagesOf(f, "baseline", 1000, before); pages > 0; pages-- {
		reconcilePage(t, r, "source_a")
	}
	history := len(ingressEvents(t, db))

	pages := pagesOf(f, "scan", 50, itemsAt("v2", size))
	f.calls = nil
	published := func() string {
		var out []string
		for _, a := range ingressEvents(t, db)[history:] {
			if a.Event.Type == "core.ingress.absent" {
				out = append(out, "-"+a.Event.CorrelationKey.ExternalID)
			} else {
				out = append(out, strings.Replace(a.Event.DeliveryID, "/", "@", 1))
			}
		}
		return strings.Join(out, " ")
	}
	want := itemsAt("v2", size)
	for i := range gone {
		want = append(want, fmt.Sprintf("-a-gone-%04d", i))
	}
	whole := strings.Join(want, " ")

	partway := 0
	hosts := 0
	for complete := false; !complete; hosts++ {
		if hosts > 100 {
			t.Fatal("the generation is never published")
		}
		// Registering, claiming the scan, and one transaction more.
		host, err := runtime.NewIngress(&mortalStore{Store: db, left: 3}, clock.Now, runtime.IngressOptions{})
		if err != nil {
			t.Fatal(err)
		}
		registerIngress(t, host, "source_a", publishSource, f)
		if _, err = host.Reconcile(context.Background(), "source_a"); err != nil && !errors.Is(err, errHostDied) {
			t.Fatal(err)
		}
		got := published()
		if !strings.HasPrefix(whole, got) {
			t.Fatalf("host %d left published, out of order or twice: %s", hosts, got)
		}
		checkpoint := ingressStatus(t, r, "source_a").Checkpoint
		complete = checkpoint == "scan"
		if complete != (got == whole) {
			t.Fatalf("host %d: checkpoint %q with %d of %d changes published", hosts, checkpoint, len(strings.Fields(got)), len(want))
		}
		if got != "" && !complete {
			partway++
		}
	}
	if partway < 2 {
		t.Fatalf("%d hosts died part-way through publishing; this test needs some to", partway)
	}
	if len(f.calls) != pages {
		t.Fatalf("the provider was asked for %d pages of %d", len(f.calls), pages)
	}

	// The last host died before it dropped the staging.
	pagesOf(f, "scan", 50, itemsAt("v2", 10))
	host := restartIngress(t, db, clock)
	registerIngress(t, host, "source_a", publishSource, f)
	if result := reconcilePage(t, host, "source_a"); !result.Complete || len(result.Accepted) != size-10 {
		t.Fatalf("the next scan with the same ID: complete %v, %d items reported gone, want %d", result.Complete, len(result.Accepted), size-10)
	}
}

func restartIngress(t *testing.T, db storage.Store, clock *ingressClock) *runtime.Ingress {
	t.Helper()
	r, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestIngressRefusesAGenerationItCantPublishWhole: a generation with an item
// the store refuses publishes nothing, though the item comes long after the
// first transaction's share. It is given up in the end, and the next scan,
// which no longer has the item, is published.
func TestIngressRefusesAGenerationItCantPublishWhole(t *testing.T) {
	const size = 250
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", publishSource, f)
	taken := fixtureObservation(publishSource, fmt.Sprintf("item-%04d", size-1), "v1").Event
	taken.DeliveryID = "another"
	if _, _, err := r.Accept(ctx, "scope_a", taken); err != nil {
		t.Fatal(err)
	}
	pagesOf(f, "refused", 1000, itemsAt("v1", size))
	for n := 1; n <= 5; n++ {
		if result, err := r.Reconcile(ctx, "source_a"); !errors.Is(err, storage.ErrConflict) || result.ErrorCode != "invalid_snapshot" || len(result.Accepted) != 0 {
			t.Fatalf("try %d: %d accepted, %q, %v", n, len(result.Accepted), result.ErrorCode, err)
		}
		if events := ingressEvents(t, db); len(events) != 1 {
			t.Fatalf("try %d published %d changes of a generation that was refused", n, len(events)-1)
		}
	}
	pagesOf(f, "next", 1000, itemsAt("v1", size-1))
	if result := reconcilePage(t, r, "source_a"); !result.Complete || len(result.Accepted) != size-1 {
		t.Fatalf("the next scan: complete %v, %d accepted", result.Complete, len(result.Accepted))
	}
}

// TestIngressTakesDeliveriesWhileAGenerationIsPublished: other writes go in
// between a large generation's transactions. A delivery of an item still to
// be published is accepted once, and one of a newer version doesn't change
// what the scan established.
func TestIngressTakesDeliveriesWhileAGenerationIsPublished(t *testing.T) {
	const size = 250
	clock := &ingressClock{at: ingressTime}
	db, _ := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	store := &mortalStore{Store: db, left: -1}
	r := restartIngress(t, store, clock)
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", publishSource, f)
	last := fmt.Sprintf("item-%04d", size-1)
	pagesOf(f, "scan", 1000, itemsAt("v1", size))
	f.pushed = extension.PushResult{Observations: []extension.Observation{fixtureObservation(publishSource, last, "v1"), fixtureObservation(publishSource, last, "v2")}}
	store.after = func() {
		if len(ingressEvents(t, db)) == 0 {
			return
		}
		store.after = nil
		if got, err := r.Push(context.Background(), "source_a", extension.Delivery{ID: "push", ReceivedAt: ingressTime}); err != nil || len(got) != 2 {
			t.Errorf("a delivery between the transactions: %v %v", got, err)
		}
	}
	if result := reconcilePage(t, r, "source_a"); !result.Complete || len(result.Accepted) != size {
		t.Fatalf("complete %v, %d accepted", result.Complete, len(result.Accepted))
	}
	var order []string
	for _, a := range ingressEvents(t, db) {
		order = append(order, a.Event.DeliveryID)
	}
	at := slices.Index(order, last+"/v1")
	if len(order) != size+1 || at < 1 || at > size-2 || order[at+1] != last+"/v2" {
		t.Fatalf("%d Events, the delivery's at %d; want %d with the delivery's before the scan's last", len(order), at, size+1)
	}
	// The scan's version is the one compared with: listed again, no change.
	clock.Set(clock.Now().Add(time.Hour))
	pagesOf(f, "again", 1000, itemsAt("v1", size))
	if result := reconcilePage(t, r, "source_a"); !result.Complete || len(result.Accepted) != 0 {
		t.Fatalf("an unchanged source: %d accepted", len(result.Accepted))
	}
}
