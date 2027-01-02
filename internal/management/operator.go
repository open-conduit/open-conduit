package management

import (
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Operator controls (03-05): rebind, hold/release, attach and scope
// reconcile. Like every other control they authenticate as the operator,
// require an Idempotency-Key and commit an accepted core.manual.* Event.

// Annotation is one line of extension-contributed context for Work (for
// example the tracker item it owns or why it is held). Values are safe,
// display-only strings; core never interprets them.
type Annotation struct {
	Source string `json:"source"`
	Name   string `json:"name"`
	Value  string `json:"value"`
}

// AttachSpec is an interactive command an operator runs locally to attach
// to a Work's executor-private continuity. It carries no environment: the
// operator's own shell supplies it.
type AttachSpec struct {
	Argv []string `json:"argv"`
	Dir  string   `json:"dir,omitempty"`
}

var (
	// ErrAttachUnsupported means the Work's executor offers no attach.
	ErrAttachUnsupported = errors.New("executor does not support attach")
	// ErrNothingToAttach means the executor has nothing to attach to yet
	// (extension.ErrNothingToAttach).
	ErrNothingToAttach = extension.ErrNothingToAttach
	// ErrAttachSandboxed means the Work ran in a sandbox (B09). An attach
	// runs on the host, outside it, so it is refused.
	ErrAttachSandboxed = errors.New("attach refused: the work ran in a sandbox")
	// ErrLiveUnsupported means the run's executor offers no live output.
	ErrLiveUnsupported = errors.New("executor does not support live output")
	// ErrNotLive means the run is not running (extension.ErrNotLive).
	ErrNotLive = extension.ErrNotLive
	// ErrContinuityUnsupported means the Work's executor doesn't show or
	// clear what it keeps for a Work.
	ErrContinuityUnsupported = errors.New("executor does not support continuity")
	// ErrNoContinuity means the executor keeps nothing for the Work
	// (extension.ErrNoContinuity).
	ErrNoContinuity = extension.ErrNoContinuity
)

// Continuity shows and clears what an executor keeps for a Work between
// attempts (extension.ContinuityExecutor), by executor registration.
type Continuity interface {
	Continuity(ctx context.Context, executor string, work domain.ID, tail int64) ([]extension.LiveOutput, error)
	ClearContinuity(ctx context.Context, executor string, work domain.ID) error
}

// wireContinuity is what the Work's executor keeps for it between attempts.
type wireContinuity struct {
	WorkID   string           `json:"work_id"`
	Executor string           `json:"executor"`
	Outputs  []wireLiveOutput `json:"outputs"`
}

// workExecutor is the executor registration that ran the Work's latest
// attempt: the one whose continuity its next attempt carries on.
func (s *Server) workExecutor(ctx context.Context, work domain.ID) (string, error) {
	var executor string
	err := s.read(ctx, func(tx storage.Tx) error {
		executor = ""
		if _, err := tx.Work(work); err != nil {
			return err
		}
		// The latest attempt with a state recorded: nearly always the
		// latest there is.
		q := storage.ExecutionQuery{WorkID: work, Order: storage.ExecutionAttemptDesc, Limit: 1}
		for {
			xs, err := tx.QueryExecutions(q)
			if err != nil || len(xs) == 0 {
				return err
			}
			st, err := runtime.AttemptStateInTx(tx, xs[0].ID)
			if !errors.Is(err, storage.ErrNotFound) {
				executor = st.Executor
				return err
			}
			before := storage.KeyOf(xs[0])
			q.After = &before
		}
	})
	if err == nil && executor == "" {
		err = ErrNoContinuity
	}
	return executor, err
}

// workContinuity shows what the Work's executor keeps for it.
func (s *Server) workContinuity(c *call) (int, *wireContinuity, error) {
	tail, err := liveTail(c)
	if err != nil {
		return 0, nil, err
	}
	executor, err := s.workExecutor(c.ctx, domain.ID(c.params[0]))
	if err != nil {
		return 0, nil, err
	}
	if s.o.Continuity == nil {
		return 0, nil, ErrContinuityUnsupported
	}
	outputs, err := s.o.Continuity.Continuity(c.ctx, executor, domain.ID(c.params[0]), tail)
	if err != nil {
		return 0, nil, err
	}
	return 200, &wireContinuity{WorkID: c.params[0], Executor: executor, Outputs: liveItems(outputs)}, nil
}

// clearContinuity has the Work's executor discard what it keeps for it.
func (s *Server) clearContinuity(c *call, in *wireControlRequest) (int, *wireWorkControl, error) {
	rev, reason, err := s.control(c, in)
	if err != nil {
		return 0, nil, err
	}
	work := domain.ID(c.params[0])
	executor, err := s.workExecutor(c.ctx, work)
	if err != nil {
		return 0, nil, err
	}
	if s.o.Continuity == nil {
		return 0, nil, ErrContinuityUnsupported
	}
	event, err := s.o.Control.ClearContinuity(c.ctx, work, rev, reason, c.key, func(ctx context.Context) error {
		return s.o.Continuity.ClearContinuity(ctx, executor, work)
	})
	if err != nil {
		return 0, nil, err
	}
	return 202, &wireWorkControl{EventID: string(event), WorkID: c.params[0]}, nil
}

type wireHold struct {
	EventID string `json:"event_id"`
	Reason  string `json:"reason,omitempty"`
	At      string `json:"at"`
	// Kind is what placed a hold no person did: "budget", "gate",
	// "admission", "capacity", "usage_limit" for Work whose account is at its
	// usage limit, "outage" for Work that a service it can't run without
	// didn't answer, or "secret" for Work whose binding needs a secret that
	// isn't stored yet, which Reason names.
	Kind string `json:"kind,omitempty"`
	// Until is when Work held at a usage limit or for capacity is next tried
	// by itself, or, for an outage, when one of the Work held for it is, past
	// while one is trying. ResetsAt is the reset a limit's provider gave, absent
	// when it gave none.
	Until    string `json:"until,omitempty"`
	ResetsAt string `json:"resets_at,omitempty"`
	// Capacity is whose capacity Work held for it waits for, "container" or
	// "executor", and Detail what that said of why, in its own words. EndsAt is
	// when it said the cause ends, which may be long after Until: something else
	// may lift it sooner. Each is absent when it isn't known.
	Capacity string `json:"capacity,omitempty"`
	Detail   string `json:"detail,omitempty"`
	EndsAt   string `json:"ends_at,omitempty"`
	// Account names what the Work signs in with that is at its limit, or
	// whose service isn't answering: a secret's name, or "Claude login".
	Account string `json:"account,omitempty"`
	// CarryOn are the scope's enabled bindings on another account, which the
	// Work could be moved to and run on now.
	CarryOn []string `json:"carry_on,omitempty"`
}

func toHold(h runtime.Hold) *wireHold {
	out := &wireHold{EventID: string(h.EventID), Reason: h.Reason, At: ts(h.At), Kind: h.Kind}
	if l := h.Limit; l != nil {
		out.Until, out.Account = ts(l.Until), l.Account
		if l.ResetsAt != nil {
			out.ResetsAt = ts(*l.ResetsAt)
		}
	}
	if o := h.Outage; o != nil {
		out.Until, out.Account = ts(o.Until), o.Account
	}
	if c := h.Capacity; c != nil {
		out.Until, out.Capacity, out.Detail = ts(c.RetryAt), c.Of, c.Refusal
		if c.EndsAt != nil {
			out.EndsAt = ts(*c.EndsAt)
		}
	}
	return out
}

// workDetail is GET /work/{id}: the primitive plus its operator hold, the
// count of input for it that no attempt has read and extension annotations.
// Ready Work with none is idle: it waits for its next event, not for a slot.
// An Event accepted for it counts before it is routed, so that Work about to
// start on something new never reads as idle.
type workDetail struct {
	wireWork
	Hold        *wireHold    `json:"hold,omitempty"`
	Inputs      int          `json:"inputs"`
	Annotations []Annotation `json:"annotations,omitempty"`
	// Erasure is how the Work's erasure stands, when it was asked for.
	Erasure *wireErasure `json:"erasure,omitempty"`
}

func (s *Server) detail(ctx context.Context, w domain.Work, extensions bool) (workDetail, error) {
	out := workDetail{wireWork: toWork(w)}
	err := s.read(ctx, func(tx storage.Tx) error {
		out.Hold, out.Inputs, out.Erasure = nil, 0, nil
		if w.Erased != nil {
			if e, ok, err := runtime.ErasureInTx(tx, w.ID); err != nil {
				return err
			} else if ok {
				out.Erasure = ptr(toErasure(e))
			}
		}
		h, held, e := runtime.HoldInTx(tx, w.ID)
		if held {
			out.Hold = toHold(h)
		}
		if e != nil {
			return e
		}
		inputs, e := runtime.UnreadInputsInTx(tx, w.ID)
		out.Inputs = len(inputs)
		return e
	})
	if err != nil {
		return out, err
	}
	if out.Hold != nil && out.Hold.Kind == runtime.HoldKindUsageLimit && extensions && s.o.Scheduler != nil {
		// For show: without it, the Work can still be moved by name.
		out.Hold.CarryOn, _ = s.o.Scheduler.CarryOnBindings(ctx, w.ID)
	}
	out.Annotations = s.annotate(ctx, w, extensions)
	return out, nil
}

// Annotator is one extension that annotates Work: Name is what its health
// is known by (providerHealth, doctor, provider.* records), and Annotate
// what it says about a Work.
type Annotator struct {
	Name     string
	Annotate func(context.Context, domain.Work) []Annotation
}

// annotate is the host's annotations of w and, when extensions is set, the
// annotators'.
func (s *Server) annotate(ctx context.Context, w domain.Work, extensions bool) []Annotation {
	var raw []Annotation
	if s.o.Annotate != nil {
		raw = s.o.Annotate(ctx, w)
	}
	if extensions {
		raw = append(raw, s.extensionAnnotations(ctx, w)...)
	}
	var out []Annotation
	for _, a := range raw {
		if a.Name == "" || len(a.Value) > 2048 {
			continue
		}
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out
}

// extensionAnnotations asks every annotator about w at once, within one
// view deadline, each call as an action provider's (providerCall): bounded
// by the provider timeout, skipped while known to be timing out, and
// reported when it starts or stops. An annotator that fails or runs out of
// time contributes nothing.
func (s *Server) extensionAnnotations(ctx context.Context, w domain.Work) []Annotation {
	if s.o.Annotators == nil {
		return nil
	}
	as := s.o.Annotators()
	if len(as) == 0 {
		return nil
	}
	v, cancel := s.viewer(ctx)
	defer cancel()
	t := extension.ActionTarget{Scope: domain.Scope{ID: w.ScopeID}, Work: &w}
	got := make([][]Annotation, len(as))
	var wg sync.WaitGroup
	for i, a := range as {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _ = providerCall(v, t, a.Name, "annotations", func(ctx context.Context) ([]Annotation, error) { return a.Annotate(ctx, w), nil })
		}()
	}
	wg.Wait()
	var out []Annotation
	for _, g := range got {
		out = append(out, g...)
	}
	return out
}

// wireRebindWorkRequest is the body of POST /v1/work/{id}/rebind.
type wireRebindWorkRequest struct {
	ExpectedRevision string `json:"expected_revision"`
	Binding          string `json:"binding" api:"required"`
	Reason           string `json:"reason"`
}

func (s *Server) rebindWork(c *call, in *wireRebindWorkRequest) (int, *wireRebound, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	rev, err := parseRevision(in.ExpectedRevision)
	if err != nil {
		return 0, nil, err
	}
	if len(in.Reason) > 1024 || in.Binding == "" || len(in.Binding) > 63 {
		return 0, nil, fail(400, "malformed", "binding is required and reason must be short")
	}
	event, err := s.o.Control.Rebind(c.ctx, domain.ID(c.params[0]), rev, in.Binding, in.Reason, c.key)
	if err != nil {
		return 0, nil, err
	}
	return 202, &wireRebound{EventID: string(event), WorkID: c.params[0], Binding: in.Binding}, nil
}

func (s *Server) holdWork(c *call, in *wireControlRequest) (int, *wireWorkControl, error) {
	rev, reason, err := s.control(c, in)
	if err != nil {
		return 0, nil, err
	}
	event, err := s.o.Control.HoldWork(c.ctx, domain.ID(c.params[0]), rev, reason, c.key)
	if err != nil {
		return 0, nil, err
	}
	return 202, &wireWorkControl{EventID: string(event), WorkID: c.params[0]}, nil
}

// interruptWork stops running Work's current attempt and keeps the Work,
// with its queued input, for the next attempt (runtime.Control.InterruptWork).
func (s *Server) interruptWork(c *call, in *wireControlRequest) (int, *wireExecutionControl, error) {
	rev, reason, err := s.control(c, in)
	if err != nil {
		return 0, nil, err
	}
	event, execution, err := s.o.Control.InterruptWork(c.ctx, domain.ID(c.params[0]), rev, reason, c.key)
	if err != nil {
		return 0, nil, err
	}
	return 202, &wireExecutionControl{EventID: string(event), WorkID: c.params[0], ExecutionID: string(execution)}, nil
}

func (s *Server) releaseWork(c *call, in *wireControlRequest) (int, *wireRelease, error) {
	rev, reason, err := s.control(c, in)
	if err != nil {
		return 0, nil, err
	}
	released, err := s.o.Control.ReleaseWork(c.ctx, domain.ID(c.params[0]), rev, reason, c.key)
	if err != nil {
		return 0, nil, err
	}
	return 202, &wireRelease{EventID: string(released.EventID), WorkID: c.params[0], AheadOf: released.AheadOf}, nil
}

// attachWork returns the attach command for held Work with no live attempt.
// The hold keeps incoming input queued while the operator is in the session;
// releasing it lets the next attempt continue that session. Work that ran in
// a process sandbox is refused; Work that ran in a container attaches in one
// (`open-conduit container attach`), which is the only command its
// executor may return.
func (s *Server) attachWork(c *call, in *noBody) (int, *wireAttachCommand, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	if s.o.Attach == nil {
		return 0, nil, ErrAttachUnsupported
	}
	if err := s.noTerminal(c); err != nil {
		return 0, nil, err
	}
	t, err := s.attachTarget(c)
	if err != nil {
		return 0, nil, err
	}
	if t.sandboxed {
		return 0, nil, ErrAttachSandboxed
	}
	spec, err := s.o.Attach(c.ctx, t.executor, t.work)
	if err != nil {
		return 0, nil, err
	}
	if len(spec.Argv) == 0 {
		return 0, nil, ErrNothingToAttach
	}
	if t.contained && !ContainerAttachCommand(spec.Argv) {
		return 0, nil, ErrAttachSandboxed
	}
	return 200, &wireAttachCommand{WorkID: string(t.work.ID), Executor: t.executor, Argv: spec.Argv, Dir: spec.Dir}, nil
}

// ContainerAttachCommand reports whether argv is `<open-conduit> container
// attach <work>`, the attach of Work that ran in a container.
func ContainerAttachCommand(argv []string) bool {
	return len(argv) == 4 && argv[1] == "container" && argv[2] == "attach"
}

// attachTarget is held Work with no live attempt, its latest attempt's
// execution and executor, and whether any segment ran in a process sandbox
// or a container.
type attachTarget struct {
	work                 domain.Work
	executor             string
	execution            domain.ID
	sandboxed, contained bool
}

func (s *Server) attachTarget(c *call) (attachTarget, error) {
	var t attachTarget
	err := s.read(c.ctx, func(tx storage.Tx) error {
		t = attachTarget{}
		var e error
		if t.work, e = tx.Work(domain.ID(c.params[0])); e != nil {
			return e
		}
		if _, held, e := runtime.HoldInTx(tx, t.work.ID); e != nil {
			return e
		} else if !held {
			return fail(409, "not_held", "hold the Work before attaching (open-conduit work attach does this)")
		}
		xs, e := tx.ListExecutions(t.work.ID)
		if e != nil {
			return e
		}
		var latest uint32
		for _, x := range xs {
			if x.State == domain.ExecutionPending || x.State == domain.ExecutionRunning {
				return fail(409, "attempt_running", "an attempt is running; wait for it or cancel it first")
			}
			st, er := runtime.AttemptStateInTx(tx, x.ID)
			if er != nil && !errors.Is(er, storage.ErrNotFound) {
				return er
			}
			sandboxed, contained := ranConfined(st)
			t.sandboxed, t.contained = t.sandboxed || sandboxed, t.contained || contained
			if x.Attempt >= latest {
				latest = x.Attempt
				t.executor, t.execution = st.Executor, x.ID
			}
		}
		return nil
	})
	if err == nil && t.executor == "" {
		err = ErrNothingToAttach
	}
	return t, err
}

// ranConfined reports whether any segment of the attempt was launched in a
// process sandbox (B09), and whether any was in a container. Its agent could
// then write the workspace's project config (claude-code's
// .claude/settings.json hooks, .mcp.json servers), which an attach on the
// host would load outside the boundary.
func ranConfined(st runtime.AttemptState) (sandboxed, contained bool) {
	for _, g := range st.Segments {
		sandboxed = sandboxed || g.Sandbox != nil
		contained = contained || g.Container != nil
	}
	return sandboxed, contained
}

// ContainerAttachment is an attach container made for an operator: its
// reference, and the argv and environment that start it attached on their
// terminal.
type ContainerAttachment struct {
	Ref  string   `json:"ref"`
	Argv []string `json:"argv"`
	Env  []string `json:"env,omitempty"`
}

// containerAttach makes the attach container for held Work with no live
// attempt whose latest session ran in a container (what `open-conduit
// container attach` runs).
func (s *Server) containerAttach(c *call, in *noBody) (int, *ContainerAttachment, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	if s.o.ContainerAttach == nil {
		return 0, nil, ErrAttachUnsupported
	}
	if err := s.noTerminal(c); err != nil {
		return 0, nil, err
	}
	t, err := s.attachTarget(c)
	if err != nil {
		return 0, nil, err
	}
	if t.sandboxed {
		return 0, nil, ErrAttachSandboxed
	}
	if !t.contained {
		return 0, nil, fail(409, "not_contained", "the Work did not run in a container; use open-conduit work attach")
	}
	a, err := s.o.ContainerAttach(c.ctx, t.executor, t.work, t.execution)
	if errors.Is(err, extension.ErrSandboxUnavailable) || errors.Is(err, extension.ErrSandboxDenied) || errors.Is(err, extension.ErrContainerRunning) || errors.Is(err, extension.ErrOutage) {
		// What refused the container (a path, the daemon) is the operator's
		// to fix; it names no secret.
		return 0, nil, fail(422, "container_unavailable", err.Error())
	} else if err != nil {
		return 0, nil, err
	}
	return 200, &a, nil
}

// wireContainerDetachRequest is the body of POST /v1/work/{id}/container-detach.
type wireContainerDetachRequest struct {
	Ref string `json:"ref" api:"required"`
}

// containerDetach removes an attach container of the Work, with what was
// made for it, once the operator's session ends.
func (s *Server) containerDetach(c *call, in *wireContainerDetachRequest) (int, *wireDetached, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	if s.o.ContainerDetach == nil {
		return 0, nil, ErrAttachUnsupported
	}
	if in.Ref == "" {
		return 0, nil, fail(400, "invalid_request", "ref is required")
	}
	var w domain.Work
	if err := s.read(c.ctx, func(tx storage.Tx) error {
		var e error
		w, e = tx.Work(domain.ID(c.params[0]))
		return e
	}); err != nil {
		return 0, nil, err
	}
	if err := s.o.ContainerDetach(c.ctx, w, in.Ref); err != nil {
		return 0, nil, err
	}
	return 200, &wireDetached{WorkID: string(w.ID), Ref: in.Ref, Removed: true}, nil
}

// wireReconcileScopeRequest is the body of POST /v1/scopes/{id}/reconcile.
type wireReconcileScopeRequest struct {
	ExpectedRevision string `json:"expected_revision"`
}

func (s *Server) reconcileScope(c *call, in *wireReconcileScopeRequest) (int, *wireReconcile, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	rev, err := parseRevision(in.ExpectedRevision)
	if err != nil {
		return 0, nil, err
	}
	event, sources, err := s.o.Control.RequestReconcile(c.ctx, domain.ID(c.params[0]), rev, c.key)
	if err != nil {
		return 0, nil, err
	}
	if sources == nil {
		sources = []string{}
	}
	if s.o.Nudge != nil {
		s.o.Nudge()
	}
	return 202, &wireReconcile{EventID: string(event), ScopeID: c.params[0], Sources: sources}, nil
}
