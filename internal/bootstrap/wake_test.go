package bootstrap

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// onePool is a container provider with one place, and the daemon that starts
// Work in it. A launch that finds the place taken is refused for capacity. A
// run ends as soon as it starts, and its container keeps the place until it
// is removed.
type onePool struct {
	t *testing.T
	d *daemon
	f conformance.RuntimeFixture

	mu sync.Mutex
	// in is the Work in the place, "" when it is free. tried is each launch
	// that asked for it, in order.
	in    domain.ID
	tried []domain.ID
	// quota refuses for a reason a freed container doesn't fix.
	quota bool
	// broken Work fails to launch and takes no place.
	broken map[domain.ID]bool
	// off is the Work that runs off the pool (holdSlot).
	off map[domain.ID]bool
	// refusing, when set, runs once while a launch is being refused.
	refusing func()
}

func newOnePool(t *testing.T, change func(*runtime.SchedulerOptions)) *onePool {
	t.Helper()
	p := &onePool{t: t, broken: map[domain.ID]bool{}, off: map[domain.ID]bool{}}
	d, f, executor := startFixture(t, runtimetest.Store(t, "direct"), func(o *runtime.SchedulerOptions) {
		o.Container = p.bind
		if change != nil {
			change(o)
		}
	})
	p.d, p.f = d, f
	executor.OnRun = func(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		if !p.off[r.Work.ID] {
			_, err := r.Context.Container.Launch(ctx, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"x"}})
			if errors.Is(err, extension.ErrNoCapacity) {
				return nil, err
			} else if err != nil {
				return &runtimetest.Handle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed}}}, nil
			}
		}
		return &runtimetest.Handle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}, nil
	}
	return p
}

// onePlace is one attempt's launch in the pool.
type onePlace struct {
	p       *onePool
	work    domain.ID
	pin     func(extension.ContainerPin) error
	refused *extension.NoCapacityError
}

func (p *onePool) bind(_ context.Context, state runtime.AttemptState, resources extension.ResourceBroker, _ map[string]string, pin func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
	b := &onePlace{p: p, work: state.WorkID, pin: pin}
	return runtime.ContainerBinding{Broker: b, Resources: resources, Settle: func(r extension.Result) extension.Result { return r },
		Refusal: func() *extension.NoCapacityError { return b.refused }}, nil
}

func (b *onePlace) Launch(context.Context, extension.SandboxNeeds, extension.SandboxLaunch) (extension.SandboxPlan, error) {
	p := b.p
	p.mu.Lock()
	p.tried = append(p.tried, b.work)
	broken, full, refusing := p.broken[b.work], p.in != "" || p.quota, p.refusing
	if !broken && !full {
		p.in = b.work
	}
	if full {
		p.refusing = nil
	}
	p.mu.Unlock()
	switch {
	case broken:
		return extension.SandboxPlan{}, extension.ErrSandboxUnavailable
	case full:
		if refusing != nil {
			refusing()
		}
		b.refused = &extension.NoCapacityError{Reason: "no place", InUse: !p.quota, Provider: "pool"}
		return extension.SandboxPlan{}, b.refused
	}
	c := extension.ContainerPin{Digest: "sha256:plan", Summary: "pool", Image: "img@sha256:1", Daemon: "pool", ID: string(b.work), Provider: "pool"}
	return extension.SandboxPlan{Argv: []string{"run"}, Digest: c.Digest, Signals: extension.SandboxTerm}, b.pin(c)
}

func (*onePlace) Adopt(context.Context, bool) (extension.ContainerExit, error) {
	return extension.ContainerExit{}, nil
}

func (*onePlace) Reattach(context.Context, string) (extension.SandboxPlan, error) {
	return extension.SandboxPlan{}, extension.ErrNotAdoptable
}

// want runs passes of starts for as long as the loop is asked for one, and
// fails unless the launches that asked for the place were tried, in order,
// and in then holds it.
func (p *onePool) want(when string, in domain.ID, tried ...domain.ID) {
	p.t.Helper()
	p.mu.Lock()
	p.tried = nil
	p.mu.Unlock()
	for n := 0; ; n++ {
		if n == 20 {
			p.t.Fatalf("%s: the passes never settle: tried %v", when, p.tried)
		}
		p.d.startReady(p.d.ctx)
		p.d.wg.Wait()
		select {
		case <-p.d.nudge:
			continue
		default:
		}
		break
	}
	if !slices.Equal(p.tried, tried) || p.in != in {
		p.t.Fatalf("%s: tried %v with %q in the place, want %v with %q", when, p.tried, p.in, tried, in)
	}
}

// waiting fills the place with first and has the others refused it, in order.
func (p *onePool) waiting(others ...string) (ids []domain.ID) {
	p.t.Helper()
	first := arrive(p.t, p.f, "first")
	p.want("the first to arrive", first, first)
	for _, name := range others {
		id := arrive(p.t, p.f, name)
		p.want("the place is taken", first, id)
		ids = append(ids, id)
	}
	return ids
}

// removed has the container called id removed, as a provider's removal tells
// the daemon. It empties the place unless something took it at once.
func (p *onePool) removed(id string, taken domain.ID) {
	p.mu.Lock()
	p.in = taken
	p.mu.Unlock()
	p.d.containerRemoved("pool", extension.ContainerRef{ID: id})
}

func (p *onePool) hold(work domain.ID) (h runtime.Hold, held bool) {
	p.t.Helper()
	runtimetest.Read(p.t, p.f, func(tx storage.Tx) (err error) {
		h, held, err = runtime.HoldInTx(tx, work)
		return err
	})
	return h, held
}

// arriveIn is arrive in a scope of the caller's.
func (p *onePool) arriveIn(scope domain.ID, name string) domain.ID {
	p.t.Helper()
	event := "new/" + name
	if _, _, err := p.d.ingress.Accept(context.Background(), scope, runtimetest.Event(p.f, event, &domain.CorrelationKey{Source: "fixture/account", ExternalID: name})); err != nil {
		p.t.Fatal(err)
	}
	runtimetest.RequireRoute(p.t, p.f.Driver, domain.ID(event))
	return domain.ID("work/" + name)
}

// holdSlot has a new Work of scope run, off the pool, until the test ends it.
func (p *onePool) holdSlot(scope domain.ID, name string) (end func(domain.OutcomeKind)) {
	p.t.Helper()
	ctx := context.Background()
	s := p.d.current.Load().scheduler
	id := p.arriveIn(scope, name)
	p.off[id] = true
	a, err := s.Start(ctx, id)
	if err != nil {
		p.t.Fatal(err)
	}
	return func(kind domain.OutcomeKind) {
		p.t.Helper()
		if err := s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: kind}}); err != nil {
			p.t.Fatal(err)
		}
	}
}

// narrowPool is a pool whose daemon has slots to spare, except in the scope
// "narrow", which has one.
func narrowPool(t *testing.T, change func(*runtime.SchedulerOptions)) *onePool {
	t.Helper()
	p := newOnePool(t, func(o *runtime.SchedulerOptions) {
		o.GlobalLimit, o.ScopeLimits = 0, map[domain.ID]int{"narrow": 1}
		if change != nil {
			change(o)
		}
	})
	if err := p.f.Store.Transact(context.Background(), storage.Guard{Now: p.f.Clock.Now()}, func(tx storage.Tx) error {
		s, err := tx.Scope("routing-scope")
		if err != nil {
			return err
		}
		s.ID, s.Name, s.Revision = "narrow", "narrow", 0
		return tx.PutScope(s, 0)
	}); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestAFreedContainerWakesTheLongestWaiting (#1294): Work held for a
// container is tried as soon as one is removed, long before its time: one Work
// for each, the longest waiting first, and ahead of Work that has only just
// arrived. The control: until one is removed, none is.
func TestAFreedContainerWakesTheLongestWaiting(t *testing.T) {
	p := newOnePool(t, nil)
	// Their IDs sort the other way round from their arrival.
	ids := p.waiting("z", "y", "x")
	p.want("control: nothing freed", "work/first")

	newcomer := arrive(t, p.f, "a-newcomer")
	p.removed("first", "")
	p.want("freed as another arrives", ids[0], ids[0], newcomer)
	p.removed("z", "")
	p.want("freed again", ids[1], ids[1])
	for _, id := range []domain.ID{ids[2], newcomer} {
		if h, held := p.hold(id); !held || h.Provider != "pool" {
			t.Fatalf("%s: held %v, %+v; want it held for the pool", id, held, h)
		}
	}
}

// TestAWakeIsPassedOn: Work woken for a container that can't start leaves it
// to the next. The control: refused for capacity again, it leaves it to
// nobody, because the place went elsewhere.
func TestAWakeIsPassedOn(t *testing.T) {
	t.Run("its launch fails", func(t *testing.T) {
		p := newOnePool(t, nil)
		ids := p.waiting("head", "next")
		p.broken[ids[0]] = true
		p.removed("first", "")
		p.want("freed", ids[1], ids...)
	})
	t.Run("it is cancelled as it is woken", func(t *testing.T) {
		p := newOnePool(t, nil)
		ids := p.waiting("head", "next")
		p.removed("first", "")
		p.d.wakeForFreed(p.d.ctx)
		if err := p.f.Driver.Cancel(ids[0]); err != nil {
			t.Fatal(err)
		}
		p.want("freed", ids[1], ids[1])
	})
	t.Run("its scope is at its limit", func(t *testing.T) {
		p := narrowPool(t, nil)
		p.waiting()
		head := p.arriveIn("narrow", "head")
		p.want("the place is taken", "work/first", head)
		next := arrive(t, p.f, "next")
		p.want("the place is taken", "work/first", next)
		end := p.holdSlot("narrow", "slot")
		p.removed("first", "")
		p.want("freed", next, next)
		end(domain.OutcomeCompleted)
		p.want("its scope has room, and the place is taken", next, head)
	})
	// The attempt that was refused counts as Work's first, so finish_first
	// doesn't have woken Work wait, keeping the room: it is claimed, and the
	// limit that holds back the scope's started Work refuses it too. The
	// control: new Work there does wait.
	t.Run("its scope finishes first", func(t *testing.T) {
		p := narrowPool(t, func(o *runtime.SchedulerOptions) { o.FinishFirst = map[domain.ID]bool{"narrow": true} })
		p.waiting()
		head := p.arriveIn("narrow", "head")
		p.want("the place is taken", "work/first", head)
		next := arrive(t, p.f, "next")
		p.want("the place is taken", "work/first", next)
		p.holdSlot("narrow", "started")(domain.OutcomeHandoff)
		p.holdSlot("narrow", "slot")
		reply := runtimetest.Event(p.f, "reply/started", &domain.CorrelationKey{Source: "fixture/account", ExternalID: "started"})
		if _, _, err := p.d.ingress.Accept(context.Background(), "narrow", reply); err != nil {
			t.Fatal(err)
		}
		runtimetest.RequireRoute(t, p.f.Driver, "reply/started")
		fresh := p.arriveIn("narrow", "fresh")
		p.removed("first", "")
		p.want("freed", next, next)
		// Behind the Work called started, and head.
		if want := map[domain.ID]int{fresh: 2}; !maps.Equal(p.d.behind, want) {
			t.Fatalf("behind started Work: %v, want %v", p.d.behind, want)
		}
	})
	t.Run("control: refused again", func(t *testing.T) {
		p := newOnePool(t, nil)
		ids := p.waiting("head", "next")
		p.removed("first", "elsewhere")
		p.want("freed and taken", "elsewhere", ids[0])
	})
}

// TestAWakeWaitsForASlot: with every slot taken no Work could use a freed
// container, so the Work woken for it keeps the wake and the next keeps its
// hold. Once there is a slot it starts, or passes the wake on.
func TestAWakeWaitsForASlot(t *testing.T) {
	p := newOnePool(t, nil)
	ids := p.waiting("head", "next")
	end := p.holdSlot("routing-scope", "slot")
	p.removed("first", "")
	p.want("no slot", "")
	if _, held := p.hold(ids[0]); held {
		t.Fatal("the longest waiting wasn't woken")
	}
	if _, held := p.hold(ids[1]); !held {
		t.Fatal("a second Work was woken for a container none can use")
	}
	p.broken[ids[0]] = true
	end(domain.OutcomeCompleted)
	p.want("a slot", ids[1], ids...)
}

// TestAContainerFreedDuringARefusal: a container removed while a launch is
// being refused finds no Work held for it yet, so that launch is tried again
// at once. The control: one removed before the launch isn't its.
func TestAContainerFreedDuringARefusal(t *testing.T) {
	p := newOnePool(t, nil)
	p.waiting()
	p.removed("before", "work/first")
	p.want("nobody waits", "work/first")
	control := arrive(t, p.f, "control")
	p.want("control: freed before the launch", "work/first", control)
	if err := p.f.Driver.Cancel(control); err != nil {
		t.Fatal(err)
	}

	late := arrive(t, p.f, "late")
	p.refusing = func() {
		p.removed("first", "")
		// The loop's next pass comes before the hold is recorded.
		p.d.wakeForFreed(p.d.ctx)
	}
	p.want("freed during the refusal", late, late, late)
}

// TestAQuotaIsNotWoken: Work refused for a reason a freed container doesn't
// fix waits for its time.
func TestAQuotaIsNotWoken(t *testing.T) {
	p := newOnePool(t, nil)
	p.quota = true
	work := arrive(t, p.f, "spent")
	p.want("over its quota", "", work)
	p.removed("another", "")
	p.want("freed", "")
	if h, held := p.hold(work); !held || h.Provider != "" {
		t.Fatalf("held %v: %+v, want a hold that names no provider", held, h)
	}
}

// TestOneContainerIsOneWake: what a provider made beside a container is
// removed as an entry of its own and is no more room; the next segment's
// container is.
func TestOneContainerIsOneWake(t *testing.T) {
	var f freedContainers
	ref := func(execution, segment, id string) extension.ContainerRef {
		return extension.ContainerRef{ID: id, Labels: map[string]string{extension.ContainerLabelExecution: execution, extension.ContainerLabelSegment: segment}}
	}
	for _, r := range []struct {
		ref  extension.ContainerRef
		want bool
	}{
		{ref("x", "1", "c1"), true}, {ref("y", "1", "c2"), true}, {ref("x", "1", "net-x"), false}, {ref("y", "1", "net-y"), false},
		{ref("x", "2", "c3"), true},
		{extension.ContainerRef{ID: "attach"}, true},
	} {
		if got := f.removed("pool", r.ref); got != r.want {
			t.Errorf("%s: room %v, want %v", r.ref.ID, got, r.want)
		}
	}
	if room := f.take(); room["pool"] != 4 || len(f.take()) != 0 {
		t.Fatalf("room %v, want 4 places, once", room)
	}
}
