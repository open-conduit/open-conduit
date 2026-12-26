package conformance_test

import (
	"context"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// provenExecutor is the reference executor with every attempt in a container
// or a sandbox: answer makes Recover's error of its broker's, and forgets says
// an attempt it didn't adopt is gone.
type provenExecutor struct {
	reference.Executor
	answer  func(error) error
	forgets bool
	gone    map[domain.ID]bool
}

func (e *provenExecutor) Recover(ctx context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
	var err error
	if r.Context.Container != nil {
		_, err = r.Context.Container.Adopt(ctx, true)
	} else {
		err = r.Context.Sandbox.Adopt(ctx, 1)
	}
	if e.gone[r.Execution.ID] {
		return nil, extension.ErrNotAdoptable
	}
	if err != nil {
		if e.forgets {
			e.gone = map[domain.ID]bool{r.Execution.ID: true}
		}
		if err = e.answer(err); err != nil {
			return nil, err
		}
	}
	return e.Executor.Recover(ctx, r, state)
}

func adoptionFixture(e extension.Executor, sandboxed bool) conformance.UndecidedAdoptionFixture {
	return conformance.UndecidedAdoptionFixture{Executor: e, Sandboxed: sandboxed,
		Lose: func(id domain.ID) (extension.RunRequest, domain.Payload, error) {
			var state domain.Payload
			r := extension.RunRequest{Work: domain.Work{ID: "work"}, Execution: domain.Execution{ID: id, WorkID: "work", Lease: domain.Lease{Epoch: 1}}}
			r.PersistRecovery = func(p domain.Payload) error { state = p; return nil }
			_, err := e.Run(context.Background(), r)
			return r, state, err
		}}
}

func TestReferenceUndecidedAdoption(t *testing.T) {
	for _, sandboxed := range []bool{false, true} {
		conformance.RunUndecidedAdoption(t, adoptionFixture(&provenExecutor{answer: func(err error) error { return extension.AdoptionError(err) }}, sandboxed))
	}
}

func TestUndecidedAdoptionNegativeControls(t *testing.T) {
	for name, e := range map[string]extension.Executor{
		"takes no answer for a refusal": &provenExecutor{answer: func(err error) error { return errors.Join(extension.ErrNotAdoptable, err) }},
		"takes a refusal for no answer": &provenExecutor{answer: func(error) error { return extension.ErrAdoptionUnavailable }},
		"adopts whatever the answer":    &provenExecutor{answer: func(error) error { return nil }},
		"forgets a run it can't tell of": &provenExecutor{forgets: true,
			answer: func(err error) error { return extension.AdoptionError(err) }},
		"never asks": &reference.Executor{},
	} {
		if err := conformance.CheckUndecidedAdoption(adoptionFixture(e, false)); err == nil {
			t.Errorf("an executor that %s passed", name)
		}
	}
}
