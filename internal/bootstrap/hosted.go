package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// hostedRuns are the attempts this daemon has launched, adopted or set out to
// stop and hasn't seen end, each with what it is confined in. They are kept in
// memory for a daemon that learns it was superseded (stopHosted): by then the
// store's record of an attempt is the successor's, and the server may be out
// of reach again.
type hostedRuns struct {
	mu   sync.Mutex
	runs map[domain.ID]runtime.AttemptState
}

// add notes an attempt as its claim, or the store, has it.
func (h *hostedRuns) add(state runtime.AttemptState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if held, ok := h.runs[state.ExecutionID]; ok && held.Epoch > state.Epoch {
		return
	}
	if h.runs == nil {
		h.runs = map[domain.ID]runtime.AttemptState{}
	}
	state.Segments = slices.Clone(state.Segments)
	h.runs[state.ExecutionID] = state
}

// confined notes what the attempt's launch has just been pinned to, which it
// is before anything of it runs.
func (h *hostedRuns) confined(id domain.ID, pin func(*runtime.Segment)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if state := h.runs[id]; len(state.Segments) > 0 {
		pin(&state.Segments[len(state.Segments)-1])
	}
}

// ended forgets an attempt whose run at epoch is over.
func (h *hostedRuns) ended(id domain.ID, epoch uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.runs[id].Epoch == epoch {
		delete(h.runs, id)
	}
}

// Reconcile forgets the attempts that holding says have no process left
// (Scheduler.Holding): those whose stop was confirmed, however it was, while
// this daemon held the state. What a successor confirmed is an error there, so
// its runs stay for stopHosted.
func (h *hostedRuns) Reconcile(holding func([]domain.ID) (map[domain.ID]bool, error)) error {
	all := h.all()
	if len(all) == 0 {
		return nil
	}
	ids := make([]domain.ID, len(all))
	for i, state := range all {
		ids[i] = state.ExecutionID
	}
	held, err := holding(ids)
	if err != nil {
		return err
	}
	for _, state := range all {
		if !held[state.ExecutionID] {
			h.ended(state.ExecutionID, state.Epoch)
		}
	}
	return nil
}

func (h *hostedRuns) all() []runtime.AttemptState {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]runtime.AttemptState, 0, len(h.runs))
	for _, state := range h.runs {
		state.Segments = slices.Clone(state.Segments)
		out = append(out, state)
	}
	return out
}

// stopHosted stops the runs on this host once another instance has taken the
// state over. The successor has fenced every attempt and will retry its Work,
// and it can neither adopt nor stop a run here: with none of this host's run
// directories, its executors find nothing to stop. A run left going would be a
// second agent on the Work that nobody records.
//
// A run in a container the successor can reattach to is off this host, and is
// the successor's to carry on or to stop.
//
// The host calls it once every attendance has ended, so nothing launches
// meanwhile. The runs are stopped at once, each within stopFollowupTimeout for
// its executor and as long again for the host. The state is no longer this
// daemon's to write, so its log is the only record.
func (d *daemon) stopHosted() {
	for _, state := range d.hosted.all() {
		run := []any{"execution", string(state.ExecutionID), "work", string(state.WorkID), "executor", state.Executor, "epoch", state.Epoch}
		if pin := state.ContainerPin(); pin != nil && extension.Reattaches(d.containers.providers.all()[pin.Provider]) {
			d.log.Info("left a run off this host to the instance that took over", append(run, "container", pin.Provider)...)
			continue
		}
		d.goSafe("superseded", func() {
			if err := d.stopHostedRun(state); err != nil {
				d.log.Error("could not show that a run on this host stopped, and the instance that took over retries its Work: stop any process it left", append(run, "error", err.Error())...)
				return
			}
			d.log.Warn("stopped a run on this host: the instance that took over retries its Work", run...)
		})
	}
	d.wg.Wait()
}

// stopHostedRun stops one run without the store: through its executor, then
// what the host made for it. Its error is safe to log.
func (d *daemon) stopHostedRun(state runtime.AttemptState) error {
	err := extension.ErrUnsupported
	if s, ok := d.executorMap()[state.Executor].(extension.StopExecutor); ok {
		ctx, cancel := context.WithTimeout(context.Background(), stopFollowupTimeout)
		err = s.Stop(ctx, state.ExecutionID, state.Epoch)
		cancel()
	}
	if errors.Is(err, extension.ErrUnsupported) && state.Capabilities.NoProcess {
		return nil // Its package runs it, and stops with this daemon.
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopFollowupTimeout)
	defer cancel()
	if err != nil {
		err = fmt.Errorf("its executor: %s", cmp.Or(runtime.ExecutorCause(err), errorCode(err)))
		return errors.Join(err, d.stopConfined(ctx, state))
	}
	return d.stopContainer(ctx, state)
}
