package bootstrap

import (
	"context"
	"sync"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Work refused a container because the provider's others were in use is
// tried again as soon as the host removes one (#1294), not at its hold's
// Timer. Each container removed is room for one Work, the longest waiting:
// waking more would only have the rest refused again.
//
//   - Work that is woken and can't start, or whose launch fails without a
//     container, leaves the room to the next. Refused for capacity again, it
//     doesn't: the room went elsewhere.
//   - Room that finds no Work held may have come too late for a launch being
//     refused at that moment, whose hold isn't recorded yet. That launch is
//     tried again at once.
//
// None of it is durable: a wake lost with the daemon leaves the Timer.

// freedContainers is the room removed containers have left since the last
// pass of starts, by container provider type.
type freedContainers struct {
	mu   sync.Mutex
	room map[string]int
	// counted are the run segments whose container has been counted since the
	// last container reconcile pass began. A provider's host-wide listing gives
	// what it made beside a container (a network) as an entry of its own, which
	// that pass removes after it: one container, not two.
	counted map[[3]string]bool
	// n numbers the removals and last is the latest of each provider's.
	// unclaimed is the latest when a pass of starts last found less Work held
	// for the provider than it had room for.
	n               uint64
	last, unclaimed map[string]uint64
}

// removed counts a removed container, and reports whether it left room.
func (f *freedContainers) removed(provider string, ref extension.ContainerRef) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if run := ref.Labels[extension.ContainerLabelExecution]; run != "" {
		key := [3]string{provider, run, ref.Labels[extension.ContainerLabelSegment]}
		if f.counted[key] {
			return false
		}
		if f.counted == nil {
			f.counted = map[[3]string]bool{}
		}
		f.counted[key] = true
	}
	f.add(provider, 1)
	return true
}

// add leaves room for places more containers of provider. The caller holds mu.
func (f *freedContainers) add(provider string, places int) {
	if f.room == nil {
		f.room, f.last, f.unclaimed = map[string]int{}, map[string]uint64{}, map[string]uint64{}
	}
	f.room[provider] += places
	f.n++
	f.last[provider] = f.n
}

// recount forgets which segments were counted, as a reconcile pass begins.
func (f *freedContainers) recount() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counted = nil
}

// take returns the room left since it was last called. Until found says it
// was all given to held Work, a launch refused meanwhile counts it as missed.
func (f *freedContainers) take() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	room := f.room
	for provider := range room {
		f.unclaimed[provider] = f.last[provider]
	}
	if room != nil {
		f.room = map[string]int{}
	}
	return room
}

// found records that the room take gave for provider all went to held Work.
func (f *freedContainers) found(provider string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.unclaimed, provider)
}

// removals is how many containers have been removed, for missed.
func (f *freedContainers) removals() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// missed reports whether room left since the since-th removal went
// unclaimed: provider's, or any provider's for "".
func (f *freedContainers) missed(provider string, since uint64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if provider != "" {
		return f.unclaimed[provider] > since
	}
	for _, n := range f.unclaimed {
		if n > since {
			return true
		}
	}
	return false
}

// containerRemoved follows the removal of one of the host's containers.
func (d *daemon) containerRemoved(provider string, ref extension.ContainerRef) {
	if d.containers.freed.removed(provider, ref) {
		d.poke()
	}
}

// offerRoom leaves room for one container of provider to the next pass of
// starts.
func (d *daemon) offerRoom(provider string) {
	f := &d.containers.freed
	f.mu.Lock()
	f.add(provider, 1)
	f.mu.Unlock()
	d.poke()
}

// wakeForFreed wakes a held Work for each container removed since the last
// pass of starts, which this one then claims (startReady).
func (d *daemon) wakeForFreed(ctx context.Context) {
	f := &d.containers.freed
	for provider, places := range f.take() {
		woken, err := d.current.Load().scheduler.WakeCapacity(ctx, provider, places)
		for _, id := range woken {
			if d.containers.waking == nil {
				d.containers.waking = map[domain.ID]string{}
			}
			d.containers.waking[id] = provider
			d.log.Info("a container was freed for held work", "work", string(id), "provider", provider)
		}
		if err != nil {
			if ctx.Err() == nil {
				d.log.Warn("couldn't wake held work for a freed container; it is tried at its own time", "provider", provider, "error", err.Error())
			}
			continue
		}
		if len(woken) == places {
			f.found(provider)
		}
	}
}

// passWake leaves the room work was woken for to the next Work held for it.
// It does nothing for Work that wasn't woken.
func (d *daemon) passWake(work domain.ID) {
	if provider := d.containers.waking[work]; provider != "" {
		delete(d.containers.waking, work)
		d.offerRoom(provider)
	}
}

// settleWake follows the end of an attempt. woken is the provider its Work
// was woken for ("" for none), and since the removals there had been when it
// was claimed.
func (d *daemon) settleWake(c *components, execution domain.ID, woken string, since uint64) {
	missed := d.containers.freed.missed("", since)
	if d.ctx.Err() != nil || woken == "" && !missed {
		return
	}
	state, err := c.scheduler.InspectAttempt(d.ctx, execution)
	if err != nil {
		return
	}
	refusedBy, err := c.scheduler.CapacityProvider(d.ctx, state.WorkID)
	if err != nil {
		return
	}
	if refusedBy != "" && d.containers.freed.missed(refusedBy, since) {
		d.offerRoom(refusedBy)
	}
	if woken != "" && woken != refusedBy && state.ContainerPin() == nil {
		d.offerRoom(woken)
	}
}
