package conformance

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// UndecidedAdoptionFixture is an executor that runs its attempts in a
// container or a sandbox, and attempts of it that a restarted host recovers.
type UndecidedAdoptionFixture struct {
	// Executor recovers the attempts.
	Executor extension.Executor
	// Lose launches an attempt of execution in a container (or a sandbox, with
	// Sandboxed) and loses the executor that did, as a restart does. It
	// returns the attempt's request, whose lease the recoveries follow, and
	// the metadata it persisted.
	Lose func(execution domain.ID) (extension.RunRequest, domain.Payload, error)
	// Sandboxed says the attempts run in a sandbox.
	Sandboxed bool
}

// adoptionAnswer is a container and a sandbox broker whose provider answers
// every question about a recovered run with err, or, when that is nil, that it
// is the one launched.
type adoptionAnswer struct {
	err   error
	asked int
}

var errRelaunched = errors.New("a recovery launched")

func (b *adoptionAnswer) Launch(context.Context, extension.SandboxNeeds, extension.SandboxLaunch) (extension.SandboxPlan, error) {
	return extension.SandboxPlan{}, errRelaunched
}

func (b *adoptionAnswer) Adopt(_ context.Context, alive bool) (extension.ContainerExit, error) {
	b.asked++
	return extension.ContainerExit{Exited: b.err == nil && !alive}, b.err
}

func (b *adoptionAnswer) Reattach(context.Context, string) (extension.SandboxPlan, error) {
	return extension.SandboxPlan{}, fmt.Errorf("%w: the provider can't reattach", extension.ErrNotAdoptable)
}

type sandboxAnswer struct{ *adoptionAnswer }

func (b sandboxAnswer) Plan(ctx context.Context, n extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	return b.Launch(ctx, n, l)
}

func (b sandboxAnswer) Adopt(context.Context, int) error { b.asked++; return b.err }

// CheckUndecidedAdoption verifies what an executor's Recover makes of the
// answers its broker gives about a run:
//   - a provider that couldn't tell (extension.ErrAdoptionUnavailable) leaves
//     the run undecided, however often it is asked, and never not adoptable;
//   - that changes nothing: once the provider answers, the same metadata
//     adopts the run;
//   - a provider that says it isn't the run's refuses it for good
//     (extension.ErrNotAdoptable).
func CheckUndecidedAdoption(f UndecidedAdoptionFixture) error {
	ctx := context.Background()
	recover := func(r extension.RunRequest, state domain.Payload, epoch uint64, answer error) (extension.RunHandle, bool, error) {
		b := &adoptionAnswer{err: answer}
		if f.Sandboxed {
			r.Context.Sandbox = sandboxAnswer{b}
		} else {
			r.Context.Container = b
		}
		r.Execution.Lease.Epoch += epoch
		acknowledged := false
		r.PersistRecovery = func(p domain.Payload) error {
			if !reflect.DeepEqual(p, state) {
				return errRelaunched
			}
			acknowledged = true
			return nil
		}
		h, err := f.Executor.Recover(ctx, r, state)
		if b.asked == 0 {
			return h, false, fmt.Errorf("the executor never asked its broker about the run (%v)", err)
		}
		return h, acknowledged, err
	}

	r, state, err := f.Lose("conformance-undecided")
	if err != nil {
		return err
	}
	for try := uint64(1); try <= 2; try++ {
		h, _, err := recover(r, state, try, fmt.Errorf("%w: the daemon didn't answer", extension.ErrAdoptionUnavailable))
		if h != nil || !extension.AdoptionUnavailable(err) {
			return fmt.Errorf("try %d with a provider that couldn't tell: handle %v, %v; want ErrAdoptionUnavailable alone", try, h != nil, err)
		}
	}
	h, acknowledged, err := recover(r, state, 3, nil)
	if err != nil || h == nil || !acknowledged {
		return fmt.Errorf("the run once its provider answers: handle %v, acknowledged %v, %v; want it adopted", h != nil, acknowledged, err)
	}

	if r, state, err = f.Lose("conformance-refused"); err != nil {
		return err
	}
	if h, _, err := recover(r, state, 1, errors.New("the container is not the pinned one")); h != nil || !errors.Is(err, extension.ErrNotAdoptable) || extension.AdoptionUnavailable(err) {
		return fmt.Errorf("a run its provider refuses: handle %v, %v; want ErrNotAdoptable", h != nil, err)
	}
	return nil
}

// RunUndecidedAdoption runs CheckUndecidedAdoption.
func RunUndecidedAdoption(t *testing.T, f UndecidedAdoptionFixture) {
	t.Helper()
	if err := CheckUndecidedAdoption(f); err != nil {
		t.Fatal(err)
	}
}
