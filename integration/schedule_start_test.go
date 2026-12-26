package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// scopedStore shows an extension only the Events of the scopes the latest
// configure had enabled entries in, as the host's state.events does.
type scopedStore struct {
	storage.Store
	shown map[domain.ID]bool
}

type scopedTx struct {
	storage.Tx
	shown map[domain.ID]bool
}

func (s *scopedStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(scopedTx{tx, s.shown}) })
}

func (t scopedTx) Events(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	var scopes []domain.ID
	for id := range t.shown {
		scopes = append(scopes, id)
	}
	if len(scopes) == 0 {
		return nil, nil
	}
	return t.ScopeEvents(scopes, after, limit)
}

// startedJobs is the schedule package on a daemon's store, with its process
// started, stopped and configured as the host does it.
type startedJobs struct {
	t      *testing.T
	store  *scopedStore
	x      *sc.Extension
	pushes int
	after  uint64
	gen    int
	// last is the generation in force, which a package the next apply starts
	// is configured with first.
	last protocol.ConfigureParams
}

var startNow = utc(2026, 12, 21, 9, 0)

func newStartedJobs(t *testing.T) *startedJobs {
	t.Helper()
	store, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	s := &startedJobs{t: t, store: &scopedStore{Store: store}, last: protocol.ConfigureParams{Generation: "0"}}
	s.transact(func(tx storage.Tx) error {
		for _, id := range []domain.ID{"web", "api"} {
			if err := tx.PutScope(domain.Scope{ID: id, Name: string(id)}, 0); err != nil {
				return err
			}
		}
		return nil
	})
	return s
}

func (s *startedJobs) transact(fn func(storage.Tx) error) {
	s.t.Helper()
	if err := s.store.Store.Transact(context.Background(), storage.Guard{Now: startNow}, fn); err != nil {
		s.t.Fatal(err)
	}
}

// deliver records n pushes to main in scope, which every job here runs on.
func (s *startedJobs) deliver(scope domain.ID, n int) {
	s.t.Helper()
	s.transact(func(tx storage.Tx) error {
		for i := range n {
			id := fmt.Sprintf("push-%d", s.pushes+i)
			if _, _, err := runtime.AcceptInTx(tx, scope, domain.Event{ID: domain.ID(id), Type: "github.delivery", Source: "github/w", DeliveryID: id, OccurredAt: startNow, ReceivedAt: startNow,
				Data: domain.Payload{Schema: "github.delivery.v1", Data: json.RawMessage(`{"event":"push","delivery":"` + id + `","ref":"refs/heads/main"}`)}}); err != nil {
				return err
			}
		}
		return nil
	})
	s.pushes += n
}

// process starts the package's process under the generation in force, or a
// daemon that is starting, which has none yet.
func (s *startedJobs) process(p protocol.ConfigureParams) {
	s.t.Helper()
	s.x = sc.New()
	if err := s.x.Start(context.Background(), inproc.Host{Store: s.store, Now: func() time.Time { return startNow }, EventScope: runtime.EventScopeInTx,
		AcceptDerivedInTx: func(tx storage.Tx, scope, parent domain.ID, e domain.Event) (domain.AcceptedEvent, bool, error) {
			return runtime.AcceptDerivedInTx(tx, startNow, runtime.CausalLimits{}, scope, parent, e)
		}}); err != nil {
		s.t.Fatal(err)
	}
	s.configure(p)
}

func (s *startedJobs) configure(p protocol.ConfigureParams) {
	s.store.shown = map[domain.ID]bool{}
	for _, e := range p.Entries {
		s.store.shown[domain.ID(e.ScopeID)] = true
	}
	s.x.Configure(context.Background(), p)
}

// jobs is an entry with the given jobs in scope.
func jobs(scope, list string) protocol.ConfigEntry {
	return protocol.ConfigEntry{ScopeID: scope, Type: sc.Type, Name: "jobs",
		Config: json.RawMessage(`{"namespace":"schedule/` + scope + `","scope":"` + scope + `","jobs":[` + list + `]}`)}
}

const redJob = `{"name":"red","on":{"events":["push"]}}`

// apply makes entries the configuration's, and disabled those of scopes that
// are disabled. As the daemon does, it starts the package first if nothing
// used it, and stops it after its configure if nothing uses it now.
func (s *startedJobs) apply(disabled []protocol.ConfigEntry, entries ...protocol.ConfigEntry) {
	s.t.Helper()
	s.gen++
	next := protocol.ConfigureParams{Generation: fmt.Sprint(s.gen), Entries: entries, Disabled: disabled}
	if s.x == nil {
		s.process(s.last)
	}
	s.configure(next)
	s.last = next
	if len(entries)+len(disabled) == 0 {
		s.x = nil
	}
}

// restart stops the daemon and starts it again, running through the loop's
// passes only once the package has its generation.
func (s *startedJobs) restart() {
	s.t.Helper()
	s.process(protocol.ConfigureParams{})
	s.configure(s.last)
}

// passes runs the deliveries task until it sleeps, and says how often it ran.
func (s *startedJobs) passes() int {
	s.t.Helper()
	i := slices.IndexFunc(s.x.Tasks(), func(t inproc.Task) bool { return t.Name == "deliveries" })
	for n := 1; ; n++ {
		p, err := s.x.Tasks()[i].Plan(context.Background())
		if err != nil {
			s.t.Fatal(err)
		}
		if len(p.Families) > 0 {
			return n
		}
	}
}

// triggered are the pushes that ran a job since the last call, as
// "<job>@<scope> <push>".
func (s *startedJobs) triggered() string {
	s.t.Helper()
	var out []string
	s.transact(func(tx storage.Tx) error {
		out = nil
		all, err := tx.Events(s.after, 0)
		for _, a := range all {
			s.after = a.Sequence
			if p, ok := sc.Payload(a.Event); ok {
				out = append(out, p.Job+"@"+string(a.ScopeID)+" "+p.Delivery)
			}
		}
		return err
	})
	return strings.Join(out, ", ")
}

// expect runs the task until it sleeps and checks what it triggered. A new
// job never waits on what was recorded before it, so a few passes are enough.
func (s *startedJobs) expect(when, want string) {
	s.t.Helper()
	n := s.passes()
	if got := s.triggered(); got != want {
		s.t.Fatalf("%s: triggered %.200q, want %q", when, got, want)
	}
	if n > 3 {
		s.t.Fatalf("%s: took %d passes", when, n)
	}
}

const recorded = 1000

// TestScheduleJobStartsFromNow: a job that takes code-host events runs on
// what is delivered once the configuration has it, whatever the log held
// before (#1699).
func TestScheduleJobStartsFromNow(t *testing.T) {
	t.Run("the daemon's first job", func(t *testing.T) {
		t.Parallel()
		s := newStartedJobs(t)
		s.deliver("web", recorded)
		s.apply(nil, jobs("web", redJob))
		s.expect("added", "")
		s.deliver("web", 1)
		s.expect("the next delivery", "red@web push-1000")
	})
	t.Run("a job taken out and put back", func(t *testing.T) {
		t.Parallel()
		s := newStartedJobs(t)
		s.apply(nil, jobs("web", redJob))
		s.apply(nil)
		s.deliver("web", recorded)
		s.apply(nil, jobs("web", redJob))
		s.expect("put back", "")
		s.deliver("web", 1)
		s.expect("the next delivery", "red@web push-1000")
	})
	t.Run("a job taken out and put back beside another", func(t *testing.T) {
		t.Parallel()
		s := newStartedJobs(t)
		const other = `{"name":"other","on":{"events":["push"]}}`
		s.apply(nil, jobs("web", redJob+","+other))
		s.apply(nil, jobs("web", other))
		s.deliver("web", 1)
		s.apply(nil, jobs("web", redJob+","+other))
		s.expect("put back", "other@web push-0")
		s.deliver("web", 1)
		s.expect("the next delivery", "red@web push-1, other@web push-1")
	})
	t.Run("a timed job that starts taking events", func(t *testing.T) {
		t.Parallel()
		s := newStartedJobs(t)
		s.apply(nil, jobs("web", `{"name":"red","at":["05:17"]}`))
		s.deliver("web", recorded)
		s.apply(nil, jobs("web", `{"name":"red","at":["05:17"],"on":{"events":["push"]}}`))
		s.expect("on added", "")
		s.deliver("web", 1)
		s.expect("the next delivery", "red@web push-1000")
	})
	t.Run("a job in a scope that had none", func(t *testing.T) {
		t.Parallel()
		s := newStartedJobs(t)
		s.apply(nil, jobs("web", redJob))
		s.deliver("api", recorded)
		// The web job's pass, which the host makes at least hourly, sees
		// none of the other scope's Events.
		s.expect("a quiet scope", "")
		s.apply(nil, jobs("web", redJob), jobs("api", redJob))
		s.expect("added in the busy scope", "")
		s.deliver("web", 1)
		s.deliver("api", 1)
		s.expect("the next deliveries", "red@web push-1000, red@api push-1001")
	})
	t.Run("an entry moved to another scope", func(t *testing.T) {
		t.Parallel()
		s := newStartedJobs(t)
		moved := func(scope string) protocol.ConfigEntry {
			return protocol.ConfigEntry{ScopeID: scope, Type: sc.Type, Name: "jobs", Config: json.RawMessage(`{"namespace":"schedule/w","scope":"` + scope + `","jobs":[` + redJob + `]}`)}
		}
		s.apply(nil, moved("web"))
		s.deliver("api", 1)
		s.apply(nil, moved("api"))
		s.expect("moved", "")
		s.deliver("api", 1)
		s.expect("the next delivery", "red@api push-1")
	})
}

// TestScheduleJobKeepsItsPlace: a delivery that arrived while the
// configuration had the job runs it, whatever happened before a pass read it.
func TestScheduleJobKeepsItsPlace(t *testing.T) {
	for _, c := range []struct {
		name string
		then func(*startedJobs)
	}{
		{"nothing", func(*startedJobs) {}},
		{"a restart", func(s *startedJobs) { s.restart() }},
		{"a restart whose first configure of the generation failed", func(s *startedJobs) {
			s.process(protocol.ConfigureParams{})
			s.passes()
			s.configure(s.last)
		}},
		{"the package's process restarted", func(s *startedJobs) { s.process(s.last) }},
		{"its schedule was edited", func(s *startedJobs) {
			s.apply(nil, jobs("web", `{"name":"red","cron":"0 9 * * *","on":{"events":["push","check_suite.completed"],"branches":["main"]}}`))
		}},
		{"a job was added beside it", func(s *startedJobs) {
			s.apply(nil, jobs("web", `{"name":"new","on":{"events":["push"]}},`+redJob))
		}},
		{"a job was added in another scope", func(s *startedJobs) {
			s.apply(nil, jobs("web", redJob), jobs("api", redJob))
		}},
		{"its scope was disabled for a while", func(s *startedJobs) {
			s.apply([]protocol.ConfigEntry{jobs("web", redJob)})
			s.passes()
			s.apply(nil, jobs("web", redJob))
		}},
		{"an upgrade from a version that kept only the cursor", func(s *startedJobs) {
			s.transact(func(tx storage.Tx) error { return tx.Delete("schedule.deliveries", "starts") })
			s.restart()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newStartedJobs(t)
			s.deliver("web", 5)
			s.apply(nil, jobs("web", redJob))
			s.deliver("web", 1)
			c.then(s)
			s.expect("the delivery it had yet to read", "red@web push-5")
			s.restart()
			s.expect("read once", "")
		})
	}
}
