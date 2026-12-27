package runtime

import (
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Run is the unified operator history record of one attempt. Every executor
// (shell, agent or a future one) produces exactly this shape from generic
// runtime state; nothing here interprets executor payloads or work kinds.
type Run struct {
	Execution domain.Execution
	ScopeID   domain.ID
	WorkKind  string
	WorkState domain.WorkState
	// Trigger is the event that started the attempt; CurrentTrigger differs
	// only after a resumed segment was woken by another event.
	Trigger, CurrentTrigger *domain.Event
	Executor, Generation    string
	LaunchState             string
	ResourceExcluded        bool
	// Deadline is the running segment's deadline: each turn gets its
	// binding's full timeout (#564).
	Deadline time.Time
	Usage    *extension.Usage
	// Workspace is the resource the attempt ran in, as its executor reported
	// it (B07): the same record for every executor.
	Workspace           *extension.WorkspaceRecord
	Inputs              int
	WaitID, WakeEventID domain.ID
	// InterruptEventID is the Event whose interrupt ended the attempt: an
	// operator's core.manual.interrupt, input a route with policy interrupt
	// delivered, or the core.execution.timeout of a turn that reached its
	// time limit (AttemptState.InterruptEventID). Interrupt is its envelope.
	InterruptEventID domain.ID
	Interrupt        *domain.Event
	// Segments are the attempt's kept active stretches
	// (AttemptState.Segments), the last ended at the execution's finish once
	// it is terminal. ActiveTime sums the ended ones and the dropped ones
	// (DroppedSegments of them).
	Segments        []Segment
	DroppedSegments int
	ActiveTime      time.Duration
	// Attaches are the operators' attach containers (AttemptState.Attaches).
	Attaches []extension.ContainerPin
	// Losses are what went with the attempt's workspace (AttemptState.Losses).
	Losses []WorkspaceLoss
	// Retry is the Work's retry eligibility when this attempt is the latest
	// recorded failure.
	Retry     *RetryState
	Retention RetentionStatus
	// AgentData says the outcome's data is what the agent declared
	// (declare_outcome), rather than its executor's or the host's. An agent
	// may declare any schema and any code, so neither is a fact about the
	// run then.
	AgentData bool
	// DroppedArtifacts are artifact IDs the attempt's results named that
	// were not attached because their content had been released.
	DroppedArtifacts []string
}

// HostSaid says the outcome's summary is the host's own words, for a failure
// it recorded itself. Any other summary is what the agent, or the executor
// that ran it, reported. The schema alone doesn't tell them apart, since an
// agent can declare an outcome under domain.FailureSchema too.
func (r Run) HostSaid() bool {
	o := r.Execution.Outcome
	if o == nil || o.Kind != domain.OutcomeFailed {
		return false
	}
	return o.Data.Schema == domain.FailureSchema && !r.AgentData || o.Summary == MissingResultSummary || o.Summary == UnstorableResultSummary
}

// CarriesOn says the attempt failed at a usage limit or for a service that
// didn't answer: no retry was spent, and the Work goes on by itself once what
// holds it lifts.
func (r Run) CarriesOn() bool {
	return r.LaunchState == limitLaunchState || r.LaunchState == outageLaunchState
}

func envelope(tx storage.Tx, id domain.ID) *domain.Event {
	if id == "" {
		return nil
	}
	a, err := tx.Event(id)
	if err != nil {
		return nil
	}
	e := a.Event
	e.Data = domain.Payload{}
	return &e
}

func runInTx(tx storage.Tx, x domain.Execution, works map[domain.ID]domain.Work) (Run, error) {
	w, ok := works[x.WorkID]
	if !ok {
		var err error
		if w, err = tx.Work(x.WorkID); err != nil {
			return Run{}, err
		}
		if works != nil {
			works[x.WorkID] = w
		}
	}
	run := Run{Execution: x, ScopeID: w.ScopeID, WorkKind: w.Kind, WorkState: w.State, Trigger: envelope(tx, x.TriggerID)}
	state, err := attemptState(tx, x.ID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return Run{}, err
	}
	if err == nil {
		run.Executor, run.Generation, run.LaunchState = state.Executor, state.Generation, state.LaunchState
		run.ResourceExcluded = state.Excluded
		run.Deadline = state.Deadline
		run.Inputs = len(state.InputEventIDs)
		run.WaitID, run.WakeEventID = state.WaitID, state.WakeEventID
		run.InterruptEventID, run.Interrupt = state.InterruptEventID, envelope(tx, state.InterruptEventID)
		run.Segments, run.ActiveTime = segments(state.Segments, x)
		if n := len(run.Segments); n > 0 && x.State.Terminal() && !state.Excluded && !state.StoppedTurnRecorded {
			// The run ended while its last turn ran, and that turn's
			// process has not been seen to stop: what it wrote up to the
			// stop may still be recorded (RecordStopped).
			run.Segments[n-1].ArtifactsPending = true
		}
		run.DroppedSegments, run.ActiveTime = state.DroppedSegments, run.ActiveTime+state.DroppedActive
		run.Attaches, run.Losses = state.Attaches, state.Losses
		if state.CurrentTriggerID != "" && state.CurrentTriggerID != x.TriggerID {
			run.CurrentTrigger = envelope(tx, state.CurrentTriggerID)
		}
		if u := state.Usage(); !usageEmpty(u) {
			run.Usage = &u
		}
		if state.Result != nil {
			run.Workspace = state.Result.Workspace
		}
		if d := state.Declaration; d != nil && d.Outcome != nil && x.Outcome != nil {
			run.AgentData = len(d.Outcome.Data.Data) > 0 && d.Outcome.Data.Schema == x.Outcome.Data.Schema
		}
	}
	retry, err := retryState(tx, x.WorkID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return Run{}, err
	}
	if err == nil && retry.FailedExecutionID == x.ID {
		run.Retry = &retry
	}
	if run.DroppedArtifacts, err = DroppedArtifactsInTx(tx, x.ID); err != nil {
		return Run{}, err
	}
	if run.Retention, err = RetentionInTx(tx, x.ID); err != nil {
		return Run{}, err
	}
	return run, nil
}

// segments closes the open segment of a finished execution at its finish
// and sums the ended segments.
func segments(recorded []Segment, x domain.Execution) ([]Segment, time.Duration) {
	out := append([]Segment(nil), recorded...)
	var active time.Duration
	for i := range out {
		if out[i].EndedAt == nil && x.State.Terminal() && x.FinishedAt != nil {
			end := *x.FinishedAt
			out[i].EndedAt = &end
		}
		if out[i].EndedAt != nil {
			active += out[i].EndedAt.Sub(out[i].StartedAt)
		}
	}
	return out, active
}

// RunInTx builds the unified history record for one execution.
func RunInTx(tx storage.Tx, id domain.ID) (Run, error) {
	x, err := tx.Execution(id)
	if err != nil {
		return Run{}, err
	}
	return runInTx(tx, x, nil)
}

// RunOfInTx builds the unified history record of an execution already read.
// works caches the Work records read so far, so a list of runs reads each
// Work once.
func RunOfInTx(tx storage.Tx, x domain.Execution, works map[domain.ID]domain.Work) (Run, error) {
	return runInTx(tx, x, works)
}
