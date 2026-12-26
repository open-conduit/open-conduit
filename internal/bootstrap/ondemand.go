package bootstrap

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// acquireSchema is extension.AcquireResource's output.
const acquireSchema = "core.resource.acquire.v1"

const acquireGuidance = "## Get a workspace (`resource.acquire`)\n\n" +
	"A run may start without its workspace, the copy of the project's files it can work in: you are told when yours does. " +
	"When you need the files on disk, to change, build or run them, call `resource.acquire`. To read a few files or answer a question, your other operations are quicker.\n\n" +
	"**Your turn ends when you call it.** Every later call is refused, and anything you left running stops, so finish those first, then end the turn. " +
	"You are started again straight away with this conversation, in your workspace, at the version your Work has been reading. " +
	"If it can't be made, you are started again where you were and told why."

// acquired is extension.AcquireResource's answer.
type acquired struct {
	State string `json:"state"`
	Next  string `json:"next"`
}

// acquireResource serves extension.AcquireResource (B12): the run parks, and
// the launch that resumes it makes the resource (onDemandResources). The
// runtime records the ask as it declares this wait, and wakes it. What a
// resource brings, its paths, environment and rules, is fixed as a process
// starts, so a running one is never given it.
//
// An ask that names one of the run's grants is for an instance of that, which
// such a run can be given (acquireInstance).
func (d *daemon) acquireResource(ctx context.Context, a extension.Authority, in domain.Payload) (extension.WaitPlan, error) {
	ask, err := parseAcquire(in)
	if err != nil {
		return extension.WaitPlan{}, err
	}
	if ask.Resource != "" || a.Resource == nil && len(a.Resources) > 0 {
		return d.acquireInstance(ctx, a, ask)
	}
	asked := func(result string) {
		rec := observability.Record{Name: "resource.asked", Attributes: map[string]string{"resource.result": result},
			Correlation: observability.Correlation{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID, EventID: a.TriggerID}}
		if a.Resource != nil {
			rec.Attributes["resource.provider"] = a.Resource.Provider
		}
		d.observeResource(ctx, rec)
	}
	refuse := func(code, message string) (extension.WaitPlan, error) {
		asked(code)
		return extension.WaitPlan{}, &extension.OperationError{Code: code, Message: message}
	}
	if a.Resource == nil {
		return refuse("no_resource", "this run's binding gives it no workspace, so none can be made")
	}
	var state runtime.AttemptState
	var demand runtime.ResourceDemand
	if err := storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) (err error) {
		if state, err = runtime.AttemptStateInTx(tx, a.ExecutionID); err != nil {
			return err
		}
		demand, err = runtime.ResourceDemandInTx(tx, a.WorkID, *a.Resource)
		return err
	}); err != nil {
		return extension.WaitPlan{}, err
	}
	desc, err := d.configs.Resource(state)
	if err != nil {
		return extension.WaitPlan{}, err
	}
	if desc == nil {
		return refuse("no_resource", "this run's binding gives it no workspace, so none can be made")
	}
	if !desc.OnDemand || demand.Wanted {
		return refuse("already_made", "you have your workspace already: it is the directory you were started in")
	}
	out, err := json.Marshal(acquired{State: "parked", Next: "End your turn now. You will be started again in your workspace, with this conversation."})
	if err != nil {
		return extension.WaitPlan{}, err
	}
	asked("parked")
	return extension.WaitPlan{
		Wait:   extension.WaitRequest{Match: domain.EventMatch{Types: []string{domain.TypeResourceAsked}}, Description: "its workspace, which is made as it starts again"},
		Output: domain.Payload{Schema: acquireSchema, Data: out},
	}, nil
}

// noInput refuses any input to an operation that takes none.
func noInput(operation string, in domain.Payload) error {
	data := bytes.TrimSpace(in.Data)
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&struct{}{}) != nil {
		return &extension.OperationError{Code: "invalid_input", Message: operation + " takes no input"}
	}
	return nil
}

// onDemandResources is the broker of a binding that has its resource made on
// demand. A launch of Work that hasn't asked for it gets none, but finds out
// the version the Work is at (extension.Resource.Unmade). The launch after an
// ask makes it, at that version, and an ask that fails is answered rather than
// failing the launch. Once it is made, every launch has it, and one that can't
// fails as any other binding's does.
//
// A launch without it is given the files its executor names, as they are at
// the Work's version. Asked again, it answers the same with the files named
// then, so an executor can follow what one file says to another.
type onDemandResources struct {
	phasedResources
	// look finds the newest version of a resource that isn't made (ref ""),
	// nil when its provider can't.
	look func(ctx context.Context, ref string) string
	// read reads files of the resource at a version. Its error is
	// extension.ErrUnsupported when its provider can't.
	read func(ctx context.Context, version string, files []string) (map[string]string, error)
	// without is this launch's answer when it has no resource.
	without *withoutResource
	// demand reads how the Work stands with it, and unmade records a launch
	// without it.
	demand func(context.Context) (runtime.ResourceDemand, error)
	unmade func(ctx context.Context, latest, problem string) (runtime.ResourceNews, string, error)
	// settled hears how an ask made at asked went: code is "" when it was
	// made, and took is the provider's part.
	settled func(ctx context.Context, asked time.Time, code string, took time.Duration, err error)
	now     func() time.Time
}

// withoutResource is what a launch with no resource was told, once it has been.
type withoutResource struct {
	mu   sync.Mutex
	told *extension.Resource
}

func (d *daemon) onDemand(b phasedResources, look func(context.Context, string) string, read func(context.Context, string, []string) (map[string]string, error), state runtime.AttemptState, of extension.BindingResource) onDemandResources {
	return onDemandResources{phasedResources: b, look: look, read: read, without: &withoutResource{}, now: d.now,
		demand: func(ctx context.Context) (demand runtime.ResourceDemand, err error) {
			err = storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) error {
				demand, err = runtime.ResourceDemandInTx(tx, state.WorkID, of)
				return err
			})
			return demand, err
		},
		unmade: func(ctx context.Context, latest, problem string) (news runtime.ResourceNews, snapshot string, err error) {
			err = d.coord.Transact(ctx, storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
				news, snapshot, err = runtime.UnmadeResourceInTx(tx, state.WorkID, runtime.UnmadeResource{Of: of, Latest: latest, Problem: problem})
				return err
			})
			return news, snapshot, err
		},
		settled: func(ctx context.Context, asked time.Time, code string, took time.Duration, err error) {
			attrs := map[string]string{"resource.provider": of.Provider, "resource.result": "made", "duration_ms": strconv.FormatInt(d.now().Sub(asked).Milliseconds(), 10), "resource.provider_ms": strconv.FormatInt(took.Milliseconds(), 10)}
			if code != "" {
				attrs["resource.result"], attrs["resource.code"] = "failed", code
				d.log.Warn("a resource an agent asked for couldn't be made", "provider", of.Provider, "work", state.WorkID, "code", code, "error", err.Error())
			}
			d.observeResource(ctx, observability.Record{Name: "resource.settled", Attributes: attrs,
				Correlation: observability.Correlation{ScopeID: state.ScopeID, WorkID: state.WorkID, ExecutionID: state.ExecutionID}})
		}}
}

func (r onDemandResources) Acquire(ctx context.Context, req extension.ResourceRequest) (extension.Resource, error) {
	r.without.mu.Lock()
	defer r.without.mu.Unlock()
	if r.without.told == nil {
		res, err := r.acquire(ctx, req)
		if err != nil || !res.Unmade {
			return res, err
		}
		r.without.told = &res
	}
	res := *r.without.told
	res.Files, res.Unread = r.files(ctx, res.Snapshot, req.Files)
	return res, nil
}

// files reads those of the resource named at version, and says whether it
// couldn't.
func (r onDemandResources) files(ctx context.Context, version string, named []string) (files map[string]string, unread bool) {
	if named = extension.ResourceFileNames(named); len(named) == 0 {
		return nil, false
	}
	if version == "" {
		return nil, true
	}
	var err error
	r.during(func(step func(string)) error {
		step("reading files at its version")
		if files, err = r.read(ctx, version, named); errors.Is(err, extension.ErrUnsupported) {
			return nil // nothing was tried, so nothing failed
		}
		return err
	})
	if err != nil {
		return nil, true
	}
	return files, false
}

func (r onDemandResources) acquire(ctx context.Context, req extension.ResourceRequest) (extension.Resource, error) {
	demand, err := r.demand(ctx)
	if err != nil {
		return extension.Resource{}, err
	}
	problem := ""
	req.Version = ""
	if demand.Wanted {
		if !demand.Asked {
			return r.phasedResources.Acquire(ctx, req)
		}
		req.Version = demand.Snapshot
		tail := &tailWriter{to: req.Log}
		req.Log = tail
		began := r.now()
		res, err := r.phasedResources.Acquire(ctx, req)
		took := r.now().Sub(began)
		if err == nil {
			r.settled(ctx, demand.AskedAt, "", took, nil)
			return res, nil
		}
		// What stops the whole launch says nothing of the resource, so the
		// ask stands for the next. One whose host is down is made once that
		// answers.
		if ctx.Err() != nil || errors.Is(err, extension.ErrOutage) || errors.Is(err, extension.ErrSandboxUnavailable) || errors.Is(err, extension.ErrSiteUnavailable) || errors.Is(err, extension.ErrNoCapacity) {
			return res, err
		}
		var code string
		code, problem = resourceProblem(err, demand.Snapshot, tail.String())
		r.settled(ctx, demand.AskedAt, code, took, err)
	}
	latest := ""
	if r.look != nil {
		r.during(func(step func(string)) error {
			step("looking for the latest version")
			latest = r.look(ctx, "")
			return nil
		})
		if extension.CheckSnapshot(latest) != nil {
			latest = ""
		}
	}
	news, snapshot, err := r.unmade(ctx, latest, problem)
	if err != nil {
		return extension.Resource{}, err
	}
	return extension.Resource{Unmade: true, Snapshot: snapshot, MovedFrom: news.MovedFrom, Latest: news.Latest, LatestTold: news.LatestTold, Asked: news.Asked, Problem: news.Problem}, nil
}

// resourceProblem is why a resource an agent asked for couldn't be made: a
// fixed code for the records, and what the agent is told.
func resourceProblem(err error, version, log string) (code, problem string) {
	var refused *extension.OperationError
	why := func(before, after string) string {
		if line := providerReason(err); line != "" {
			return before + line + after
		}
		return ""
	}
	switch {
	case errors.Is(err, extension.ErrResourceVersion):
		code, problem = "version_gone", "The version your Work is at, `"+version+"`, no longer exists upstream, and it is never replaced by another without your asking. Call `"+extension.RefreshResource+"`, if you have it, to move your Work to the latest version, then ask again."
	case errors.Is(err, extension.ErrResourceSetup):
		code, problem = "setup_failed", "Its files were there, but the project's setup failed in it."
		if log = strings.TrimSpace(log); log != "" {
			problem += " The end of what it printed:\n\n```\n" + strings.ReplaceAll(log, "```", "") + "\n```"
		}
	case errors.Is(err, extension.ErrResourceExhausted):
		code, problem = "no_space", "There is no room for it"+why(": ", "")+"."
	case errors.Is(err, extension.ErrInvalid), errors.Is(err, extension.ErrUnsupported):
		code, problem = "misconfigured", "The project's settings for it are wrong"+why(" (", ")")+", so asking again gives the same answer until its operator changes them."
	case errors.As(err, &refused):
		code, problem = "refused", refused.Message
	default:
		code, problem = "failed", "Its provider failed"+why(" (", ")")+"."
	}
	return code, clipText(problem, extension.MaxResourceProblem)
}

// providerReason is the first line of what a provider says went wrong, "" when
// it says no more than its error's code. A provider that runs as a package
// says it in the message that crosses (protocol.Error).
func providerReason(err error) string {
	said := err.Error()
	var crossed *protocol.Error
	if errors.As(err, &crossed) {
		if said = crossed.Message; said == crossed.Code || crossed.Code == protocol.CodeInternal {
			return ""
		}
	}
	line, _, _ := strings.Cut(strings.TrimSpace(said), "\n")
	return line
}

// tailWriter passes what is written on, and keeps the end of it.
type tailWriter struct {
	to  io.Writer
	end []byte
}

// maxTail is how much a tailWriter keeps, so that it fits in what an agent is
// told (extension.MaxResourceProblem).
const maxTail = 768

func (w *tailWriter) Write(b []byte) (int, error) {
	w.end = append(w.end, b...)
	if n := len(w.end) - maxTail; n > 0 {
		w.end = append([]byte(nil), w.end[n:]...)
	}
	if w.to == nil {
		return len(b), nil
	}
	return w.to.Write(b)
}

func (w *tailWriter) String() string { return string(bytes.ToValidUTF8(w.end, nil)) }

// observeResource records something of a Work's resource (rec: an agent's ask,
// say, or how one was settled), filling in the time, its run's trace and,
// when it names none, the Event the run is on.
func (d *daemon) observeResource(ctx context.Context, rec observability.Record) {
	if d.pipeline == nil {
		return
	}
	rec.At = d.now()
	// Each is its own occurrence, and a run may ask twice in one tick of the clock.
	rec.Attributes["record_id"] = rand.Text()
	if err := storage.View(context.WithoutCancel(ctx), d.coord, rec.At, func(tx storage.Tx) error {
		x, err := tx.Execution(rec.Correlation.ExecutionID)
		rec.Correlation.TraceID, rec.Correlation.ExecutorBinding = x.TraceID, x.ExecutorBinding
		if err == nil && rec.Correlation.EventID == "" {
			rec.Correlation.EventID, err = runtime.TriggerInTx(tx, x)
		}
		return err
	}); err != nil || observability.Validate(rec) != nil {
		return
	}
	_ = d.pipeline.Observe(ctx, rec)
}
