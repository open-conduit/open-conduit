package integration_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	githubext "github.com/open-conduit/open-conduit/extensions/github/pkg"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/examples/notes"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// keyedStore is a countingStore that also counts the reads of each key's
// events.
type keyedStore struct {
	countingStore
	keys map[domain.CorrelationKey]int
}

func (s keyedStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(keyedTx{countingTx{tx, s.read}, s.keys}) })
}

type keyedTx struct {
	countingTx
	keys map[domain.CorrelationKey]int
}

func (t keyedTx) CorrelationEvents(key domain.CorrelationKey, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	out, err := t.Tx.CorrelationEvents(key, after, limit)
	*t.read += len(out)
	t.keys[key]++
	return out, err
}

// acceptUnrelated fills scope's log with n routed events of other keys.
func acceptUnrelated(t *testing.T, store storage.Store, g storage.Guard, scope domain.ID, n int) {
	t.Helper()
	if err := store.Transact(context.Background(), g, func(tx storage.Tx) error {
		for i := range n {
			id := "unrelated-" + strconv.Itoa(i)
			if _, _, err := runtime.AcceptInTx(tx, scope, domain.Event{ID: domain.ID(id), Type: "other.thing", Source: "other", DeliveryID: id, OccurredAt: g.Now, ReceivedAt: g.Now,
				CorrelationKey: &domain.CorrelationKey{Source: "other", ExternalID: strconv.Itoa(i)}}); err != nil {
				return err
			}
			if err := tx.MarkRouted(domain.ID(id), "", "test"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An extension that asks sdk.Store for one key's events has the host read
// those and none of the 5,000 others in the log, and gets only the ones in its
// own scopes. A host that predates the key in state.events ignores it and
// sends the whole log: the answer is the same, and the count is not (#1688).
func TestSDKStoreCorrelationEventsFollowTheKey(t *testing.T) {
	e := newExtEnv(t)
	ctx, g := context.Background(), storage.Guard{Now: e.clock.Now()}
	shared, foreign := domain.CorrelationKey{Source: "other", ExternalID: "thread"}, domain.CorrelationKey{Source: "other", ExternalID: "theirs"}
	accept := func(scope domain.ID, id string, key domain.CorrelationKey) {
		t.Helper()
		if err := e.store.Transact(ctx, g, func(tx storage.Tx) error {
			_, _, err := runtime.AcceptInTx(tx, scope, domain.Event{ID: domain.ID(id), Type: "other.thing", Source: "other", DeliveryID: id, CorrelationKey: &key, OccurredAt: g.Now, ReceivedAt: g.Now})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	accept(extensionScope, "first", shared)
	accept("other-scope", "foreign", shared)
	accept("other-scope", "theirs", foreign)
	acceptUnrelated(t, e.store, g, extensionScope, 5000)
	accept(extensionScope, "last", shared)

	read := 0
	deps := e.deps()
	deps.Store = keyedStore{countingStore{e.store, &read}, map[domain.CorrelationKey]int{}}
	svc, err := extproc.NewService(notes.Manifest(notes.Options{Release: 2}), deps)
	if err != nil {
		t.Fatal(err)
	}
	older := func(ctx context.Context, method string, raw json.RawMessage) (any, error) {
		var p map[string]json.RawMessage
		if json.Unmarshal(raw, &p) == nil && method == "state.events" {
			delete(p, "correlation")
			delete(p, "paged")
			raw, _ = json.Marshal(p)
		}
		return svc.Handle(ctx, method, raw)
	}
	for name, h := range map[string]struct {
		handle jsonrpc.Handler
		older  bool
	}{"this host": {svc.Handle, false}, "an older host": {older, true}} {
		t.Run(name, func(t *testing.T) {
			host := pipeHandler(t, h.handle)
			for _, c := range []struct {
				key   domain.CorrelationKey
				after uint64
				limit int
				want  []string
			}{
				{shared, 0, 0, []string{"first", "last"}},
				{shared, 1, 0, []string{"last"}},
				{shared, 0, 1, []string{"first"}},
				{foreign, 0, 0, nil},
				{domain.CorrelationKey{}, 0, 0, nil},
			} {
				read = 0
				var ids []string
				if err := sdk.NewStore(host).Transact(ctx, g, func(tx storage.Tx) error {
					list, err := tx.CorrelationEvents(c.key, c.after, c.limit)
					for _, a := range list {
						ids = append(ids, string(a.Event.ID))
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(ids, c.want) {
					t.Errorf("events of %v after %d, limit %d: %v, want %v", c.key, c.after, c.limit, ids, c.want)
				}
				// The key's three events, one of them another scope's.
				if !h.older && read > 3 {
					t.Errorf("events of %v after %d, limit %d: the host read %d events", c.key, c.after, c.limit, read)
				}
				if h.older && c.limit == 0 && read < 5000 {
					t.Errorf("negative control: a host that ignores the key read %d events, so the bound catches nothing", read)
				}
			}
			// Nor does the host itself send another scope's.
			var sent []protocol.AcceptedEvent
			if err := host.Call(ctx, "state.events", protocol.StateParams{Correlation: &protocol.Key{Source: foreign.Source, ExternalID: foreign.ExternalID}}, &sent); err != nil {
				t.Fatal(err)
			}
			for _, a := range sent {
				if a.ScopeID != string(extensionScope) {
					t.Errorf("the host sent %s of scope %s", a.Event.ID, a.ScopeID)
				}
			}
			if !h.older && len(sent) != 0 {
				t.Errorf("the host sent %d events of a key only another scope has", len(sent))
			}
		})
	}
}

// The GitHub extension's tools, reading through the protocol as its process
// does, over a log of 5,000 events of other keys: setting up a hold, telling a
// hold the last result of a PR's checks and a wait on a PR that left the merge
// queue each read only the events of the item they ask about (#1688).
func TestGitHubWaitsReadOneItemOfALargeLog(t *testing.T) {
	for name, c := range map[string]struct {
		// set returns the item whose events the wait reads, and what sets it up.
		set func(e *toolsEnv) (item string, wait func())
	}{
		"setting up a hold": {func(e *toolsEnv) (string, func()) {
			first := e.fake.OpenIssue("Groundwork", "", ghAlice, "backlog")
			n, held := e.heldClaim("Wave 2", "<!-- waitFor: issue:"+itoa(first)+":closed -->")
			return gh.IssueKey(n, ""), func() {
				if why := e.runHold(held.ID); why != "" || e.work(held.ID).State != domain.WorkWaiting {
					e.t.Fatalf("the hold didn't register: %q, %v", why, e.work(held.ID).State)
				}
			}
		}},
		"the last result of a PR's checks": {func(e *toolsEnv) (string, func()) {
			pr := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice)
			e.fake.SetCheck("h0", "test", "in_progress", "")
			e.sync()
			_, held := e.heldClaim("Wave 2", "<!-- waitFor: pr:"+itoa(pr)+":checks -->")
			// They finish, and run again before the hold registers.
			e.pass(time.Minute)
			e.fake.SetCheck("h0", "test", "completed", "success")
			e.sync()
			e.fake.RerunCheck("h0", "test")
			e.sync()
			return gh.PullKey(pr), func() {
				if why := e.registers(held.ID); !strings.Contains(why, "finished: passed") {
					e.t.Fatalf("release: %q", why)
				}
			}
		}},
		"a PR that left the merge queue": {func(e *toolsEnv) (string, func()) {
			pr := queueEnv(e.t, e)
			a := e.start(e.request("merge-bot").ID)
			if _, err := e.merge(a, pr, "f1"); err != nil {
				e.t.Fatal(err)
			}
			e.leaves(pr, "merge_conflict")
			return gh.PullKey(pr), func() {
				refusedSaying(e.t, e.tryWait(a, "pr:"+itoa(pr)+":merged"), "already_met", "left the merge queue without merging (merge conflict)")
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			acceptUnrelated(t, e.store, storage.Guard{Now: e.clock.Now()}, ghScope, 5000)
			read, keys := 0, map[domain.CorrelationKey]int{}
			svc, err := extproc.NewService(githubext.Manifest(), extproc.Deps{Store: keyedStore{countingStore{e.store, &read}, keys}, Now: e.clock.Now, Scopes: func() []domain.ID { return []domain.ID{ghScope} }})
			if err != nil {
				t.Fatal(err)
			}
			e.toolStore = storage.Retry(sdk.NewStore(pipeHandler(t, svc.Handle)), storage.DefaultRetry)
			e.compose()

			item, wait := c.set(e)
			read = 0
			clear(keys)
			wait()
			if keys[domain.CorrelationKey{Source: ghNS, ExternalID: item}] == 0 {
				t.Errorf("the events of %s weren't asked for by their key: %v", item, keys)
			}
			if read > 100 {
				t.Errorf("the host read %d events for it, of a log of %d", read, len(e.events()))
			}
		})
	}
}
