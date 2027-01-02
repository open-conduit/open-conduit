package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// ResourceConfigSchema labels the opaque binding resource config handed to a
// provider.
const ResourceConfigSchema = "core.config.resource.v1"

// resourceState is the host side of the optional resource providers: the
// registered providers and the last reconcile and sweep reports for doctor.
type resourceState struct {
	providers providerSet[extension.ResourceProvider]
	// pass is held for a whole reconcile pass: the resource duty's, or the
	// one before containers at sites are removed (settleSites).
	pass    sync.Mutex
	mu      sync.Mutex
	running bool
	// due asks for a pass now, not at the interval (releaseSoon).
	due    bool
	last   time.Time
	report extension.ResourceReport
	err    error
	// The spare-workspace sweep: when it last ran (or the daemon started),
	// what it found and whether it failed.
	sweeping  bool
	swept     bool
	lastSweep time.Time
	sweep     extension.ResourceSweepReport
	sweepErr  error
}

// openResources starts the host side of the resource providers, which the
// packages' declared ones (manifest resources) join as they start.
func (d *daemon) openResources() {
	d.resources.lastSweep = d.now()
	// The first sweep is one interval after the first start; a restart
	// keeps the stored time, so restarts can't put it off for ever.
	r, err := d.loadDuty(context.Background(), dutySweep, d.now().Add(d.o.SweepInterval), d.o.SweepInterval)
	if err != nil {
		d.report("duty_schedule", "", errorCode(err))
		return
	}
	d.setDuty(context.Background(), dutySweep, r)
	// Retention is due at once on a first start, as it always was.
	if _, err = d.loadDuty(context.Background(), dutyRetention, d.now(), d.o.RetentionInterval); err != nil {
		d.report("duty_schedule", "", errorCode(err))
	}
}

// sweepResources runs each sweeping provider's spare-workspace sweep in the
// background, once per SweepInterval (every 6 hours), by its durable due
// time (duties.go).
func (d *daemon) sweepResources(c *components) {
	r := &d.resources
	r.mu.Lock()
	if r.sweeping || len(r.providers.all()) == 0 || !d.dutyDue(dutySweep) {
		r.mu.Unlock()
		return
	}
	r.sweeping = true
	r.mu.Unlock()
	d.goSafe("resource_sweep", func() {
		defer func() {
			r.mu.Lock()
			r.sweeping = false
			r.mu.Unlock()
		}()
		var total extension.ResourceSweepReport
		var errs []error
		providers := r.providers.all()
		for _, name := range providerNames(providers) {
			s, ok := providers[name].(extension.ResourceSweeper)
			if !ok {
				continue
			}
			report, err := s.Sweep(d.ctx, func(ctx context.Context, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
				return d.ownerStatus(ctx, c, o)
			})
			total.Removed = append(total.Removed, report.Removed...)
			total.Kept = append(total.Kept, report.Kept...)
			if err != nil && d.ctx.Err() == nil {
				errs = append(errs, err)
			}
		}
		// The last pass may have listed as retained what the sweep has just
		// removed, so another runs before doctor hears of the sweep (#1560).
		// Dropping the removed refs from its report would be wrong: a copy the
		// provider set aside has the same ref, and is still there.
		if len(total.Removed) > 0 {
			d.reconcileProviders(d.ctx, c, nil)
		}
		r.mu.Lock()
		r.sweeping, r.swept, r.lastSweep, r.sweep, r.sweepErr = false, true, d.now(), total, errors.Join(errs...)
		r.mu.Unlock()
		d.dutyRan(d.ctx, dutySweep, d.now().Add(d.o.SweepInterval))
	})
}

// bindResources gives an attempt its binding's resource provider, bound to the
// attempt's trusted owner. A binding without a resource gets none; core never
// sees what the provider supplies.
func (d *daemon) bindResources(ctx context.Context, state runtime.AttemptState) (extension.ResourceBroker, error) {
	return d.bindResourcesAt(ctx, state, nil)
}

// bindResourcesAt is bindResources with the site the attempt's container
// placed it at (extension.ResourceAcquisition.Site), nil for the host.
func (d *daemon) bindResourcesAt(ctx context.Context, state runtime.AttemptState, site extension.Site) (extension.ResourceBroker, error) {
	desc, err := d.configs.Resource(state)
	if err != nil {
		return nil, err
	}
	if desc == nil {
		return nil, nil
	}
	p := d.resources.providers.all()[desc.Provider]
	if p == nil {
		return nil, fmt.Errorf("%w: resource provider %s", extension.ErrUnsupported, desc.Provider)
	}
	if site != nil {
		// Its store is the site's for this resource type alone.
		if at, ok := site.(extension.PlacedSite); ok {
			at.StoreFor = desc.Provider
			site = at
		}
		// Recorded before anything is acquired there, so the provider can
		// reach what it makes again (resolveSite), and only that.
		if err := d.sites.give(desc.Provider, site.ID()); err != nil {
			return nil, fmt.Errorf("%w: recording the site: %v", extension.ErrSandboxUnavailable, err)
		}
		// And with the attempt, so only this provider can say what the run
		// lost there (recordLoss).
		if err := d.coord.Transact(ctx, storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
			return runtime.ServedAtSiteInTx(tx, state.ExecutionID, runtime.SiteProvider{Provider: desc.Provider, Site: site.ID()})
		}); err != nil {
			return nil, fmt.Errorf("%w: recording the run's site: %v", extension.ErrSandboxUnavailable, err)
		}
	}
	owner := extension.ResourceOwner{ScopeID: state.ScopeID, WorkID: state.WorkID, ExecutionID: state.ExecutionID}
	hostEnv := resourceEnv(desc.PassEnv, os.LookupEnv)
	refresher, _ := p.(extension.ResourceRefresher)
	reader, _ := p.(extension.ResourceReader)
	readOnly, err := d.readOnlyRun(ctx, state)
	if err != nil {
		return nil, err
	}
	p = answeringProvider{p, readOnly, func(ctx context.Context, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
		return d.ownerStatus(ctx, d.current.Load(), o)
	}}
	config := domain.Payload{Schema: ResourceConfigSchema, Data: append([]byte(nil), desc.Config...)}
	remembered := d.rememberedResources(extension.BindResourcesAt(p, owner, config, hostEnv, site), state.WorkID, *desc.Declared())
	if refresher != nil {
		remembered.look = func(ctx context.Context, ref string) string {
			ctx, cancel := context.WithTimeout(ctx, lookTimeout)
			defer cancel()
			v, err := refresher.Refresh(ctx, extension.ResourceRefresh{Owner: owner, Config: config, HostEnv: hostEnv, Ref: ref, Look: true, Site: site})
			why := v.Next
			if err != nil {
				why = err.Error()
			}
			if v.Latest == "" && !errors.Is(err, extension.ErrUnsupported) {
				d.log.Info("couldn't look for a newer version of a run's resource", "provider", desc.Provider, "work", state.WorkID, "error", why)
			}
			return v.Latest
		}
	}
	phased := phasedResources{remembered, runtime.LaunchPhases(ctx), runtime.LaunchSteps(ctx)}
	if !desc.OnDemand {
		return newest{phased}, nil
	}
	read := func(ctx context.Context, version string, files []string) (map[string]string, error) {
		if reader == nil {
			return nil, extension.ErrUnsupported
		}
		ctx, cancel := context.WithTimeout(ctx, readTimeout)
		defer cancel()
		got, err := reader.ReadResource(ctx, extension.ResourceRead{Owner: owner, Config: config, HostEnv: hostEnv, Version: version, Files: files, Site: site})
		if err == nil {
			err = extension.CheckResourceFiles(files, got)
		}
		if err != nil && !errors.Is(err, extension.ErrUnsupported) {
			d.log.Warn("couldn't read a project's files for a run with no workspace", "provider", desc.Provider, "work", state.WorkID, "error", err.Error())
		}
		return got, err
	}
	return d.onDemand(phased, remembered.look, read, state, *desc.Declared()), nil
}

// readTimeout is how long a launch waits for the files its executor named of a
// resource that isn't made (extension.ResourceReader).
const readTimeout = 30 * time.Second

// lookTimeout is how long a launch waits to hear whether its resource is at
// the newest version (extension.ResourceRefresh.Look). It is longer than a
// provider's own bound should be, so the provider can say why it couldn't.
const lookTimeout = 10 * time.Second

// readOnlyRun reports whether all that the attempt's grant signs it in with
// only reads (extension.ResourceAcquisition.ReadOnly).
func (d *daemon) readOnlyRun(ctx context.Context, state runtime.AttemptState) (bool, error) {
	c := d.current.Load()
	if c == nil || c.toolbelt == nil {
		return false, nil
	}
	grant, err := d.configs.Grant(nil, nil)(ctx, state)
	return err == nil && c.toolbelt.ReadOnly(grant.Operations), err
}

// answeringProvider gives each acquisition what only the host knows: whether
// the run is signed in only to read, and its word on the other owners the
// provider knows (extension.ResourceAcquisition.Status).
type answeringProvider struct {
	extension.ResourceProvider
	readOnly bool
	status   extension.ResourceStatusFunc
}

func (p answeringProvider) Acquire(ctx context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	a.ReadOnly, a.Status = p.readOnly, p.status
	return p.ResourceProvider.Acquire(ctx, a)
}

// resourceEnv is the host's values of the variables a binding's resource
// pass_env names, those it has set (extension.ResourceAcquisition.HostEnv).
// It is the provider's own grant, apart from the binding's pass_env, which
// reaches the run. Reserved names never pass, whatever the config says.
func resourceEnv(names []string, lookup func(string) (string, bool)) map[string]string {
	var out map[string]string
	for _, name := range names {
		if domain.ReservedEnv(name) {
			continue
		}
		if value, ok := lookup(name); ok {
			if out == nil {
				out = map[string]string{}
			}
			out[name] = value
		}
	}
	return out
}

// remadeSummary is added to the summary of a resource the provider made
// again, so run history says what the agent was told.
const remadeSummary = "made again: the one earlier turns used was lost"

// rememberedResources tells the executor when a resource the Work had
// before was made again (extension.Resource.Remade), when it holds another
// version than the Work's last turn started with (MovedFrom), and whether the
// Work was told of the newest version upstream (LatestTold). A provider's own
// record is on the host, so only the shared store can say the Work had one.
func (d *daemon) rememberedResources(b extension.ResourceBroker, work domain.ID, of extension.BindingResource) rememberedResources {
	return rememberedResources{ResourceBroker: b, acquired: func(ctx context.Context, res extension.Resource, setupFailed bool) (news runtime.ResourceNews, err error) {
		err = d.coord.Transact(ctx, storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
			news, err = runtime.AcquiredResourceInTx(tx, work, runtime.AcquiredResource{Of: of, Ref: res.Ref, Created: res.Created, Snapshot: res.Snapshot, Line: res.Line, Latest: res.Latest, SetupFailed: setupFailed})
			return err
		})
		return news, err
	}, refused: func(err error) {
		d.log.Warn("ignored the version a resource provider named", "provider", of.Provider, "work", work, "error", err.Error())
	}}
}

type rememberedResources struct {
	extension.ResourceBroker
	acquired func(ctx context.Context, res extension.Resource, setupFailed bool) (runtime.ResourceNews, error)
	// refused hears of a Snapshot or Latest the host won't keep.
	refused func(error)
	// look asks the provider for the newest version upstream of the resource
	// ref names, "" when it can't say. It is nil for a provider that has no
	// way to look.
	look func(ctx context.Context, ref string) string
}

func (r rememberedResources) Acquire(ctx context.Context, req extension.ResourceRequest) (extension.Resource, error) {
	res, err := r.ResourceBroker.Acquire(ctx, req)
	return r.remember(ctx, res, err, req.Step)
}

func (r rememberedResources) Lookup(ctx context.Context, ref string) (extension.Resource, error) {
	res, err := r.ResourceBroker.Lookup(ctx, ref)
	res.Created = false
	return r.remember(ctx, res, err, nil)
}

// remember is what both ways to a resource do with it. step, when it isn't
// nil, says what the acquisition is on.
func (r rememberedResources) remember(ctx context.Context, res extension.Resource, err error, step func(string)) (extension.Resource, error) {
	res.Remade, res.MovedFrom, res.LatestTold, res.Unmade, res.Asked, res.Problem, res.Unread = false, "", false, false, false, "", false
	// A resource with no version has none newer, and a run whose resource
	// can't be used isn't told of one.
	if err == nil && res.Ref != "" && res.Snapshot != "" && res.Latest == "" && r.look != nil {
		if step != nil {
			step("looking for a newer version")
		}
		res.Latest = r.look(ctx, res.Ref)
	}
	// A version or line the host can't keep isn't worth the run: it goes on as if
	// the provider had named none.
	for _, name := range []*string{&res.Snapshot, &res.Latest, &res.Line} {
		if e := extension.CheckSnapshot(*name); e != nil {
			r.refused(e)
			*name = ""
		}
	}
	// A resource whose setup failed was made all the same.
	if res.Ref == "" || err != nil && !errors.Is(err, extension.ErrResourceSetup) {
		return res, err
	}
	news, e := r.acquired(ctx, res, err != nil)
	if e != nil {
		return res, errors.Join(err, e)
	}
	res.Remade, res.MovedFrom, res.Latest, res.LatestTold, res.Asked = news.Remade, news.MovedFrom, news.Latest, news.LatestTold, news.Asked
	say := func(what string) {
		if res.Summary != "" {
			res.Summary += "; "
		}
		res.Summary += what
	}
	if res.Remade {
		say(remadeSummary)
	}
	if res.MovedFrom != "" {
		say("at upstream version " + res.Snapshot + ", was " + res.MovedFrom)
	}
	if res.Latest != "" && res.Latest != res.Snapshot {
		say("a newer upstream version is " + res.Latest)
	}
	return res, err
}

// phasedResources records each acquisition of the attempt's resource (its
// workspace, cloned or reused) as a launch phase named for the provider's
// kind of resource, and each step the provider says it is on
// (extension.ResourceRequest.Step) as a part of that phase.
type phasedResources struct {
	extension.ResourceBroker
	phase runtime.PhaseFunc
	step  runtime.StepFunc
}

// maxAcquireSteps bounds the steps one acquisition records, so a provider
// that reports many leaves room for the launch's other phases
// (runtime.MaxLaunchPhases).
const maxAcquireSteps = 8

// acquireSteps records an acquisition's steps, one at a time: each ends the
// one before, and the acquisition's end ends the last and takes no more.
type acquireSteps struct {
	begin runtime.StepFunc
	mu    sync.Mutex
	end   func(error)
	n     int
	done  bool
}

func (a *acquireSteps) next(step string) {
	step = extension.Clip(step, extension.MaxLaunchStep)
	a.mu.Lock()
	defer a.mu.Unlock()
	if step == "" || a.done || a.n == maxAcquireSteps {
		return
	}
	if a.end != nil {
		a.end(nil)
	}
	a.n++
	a.end = a.begin("workspace", step)
}

func (a *acquireSteps) finish(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.done = true
	if a.end != nil {
		a.end(err)
	}
}

func (r phasedResources) Acquire(ctx context.Context, req extension.ResourceRequest) (res extension.Resource, err error) {
	r.during(func(step func(string)) error {
		req.Step = step
		res, err = r.ResourceBroker.Acquire(ctx, req)
		return err
	})
	return res, err
}

// newest is the broker of a binding whose resource is made at launch, always at
// the newest version (extension.ResourceRequest.Version is the host's).
type newest struct{ phasedResources }

func (r newest) Acquire(ctx context.Context, req extension.ResourceRequest) (extension.Resource, error) {
	req.Version = ""
	return r.phasedResources.Acquire(ctx, req)
}

// during records do as the launch's workspace phase, with the steps it says it
// is on.
func (r phasedResources) during(do func(step func(string)) error) {
	end := r.phase("workspace")
	steps := &acquireSteps{begin: r.step}
	err := do(steps.next)
	steps.finish(err)
	end(err)
}

// Lookup is a phase too: a run that carries on in its workspace waits for what
// is there to be read, and for the look upstream (rememberedResources).
func (r phasedResources) Lookup(ctx context.Context, ref string) (extension.Resource, error) {
	end := r.phase("workspace")
	res, err := r.ResourceBroker.Lookup(ctx, ref)
	end(err)
	return res, err
}

// releaseSoon asks for a container and a resource pass now, not at the next
// interval: a run has ended or parked, and another may be waiting for the
// container or the room its workspace held. Nothing relies on when they run.
func (d *daemon) releaseSoon() {
	d.containers.due.Store(true)
	d.resources.mu.Lock()
	d.resources.due = true
	d.resources.mu.Unlock()
	d.instances.due.Store(true)
	d.poke()
}

// reconcileResources releases leases whose owners finished, applies retention
// and retries failed cleanup, in the background (removal may wait for stray
// processes), once per interval and when releaseSoon asks.
func (d *daemon) reconcileResources(c *components) {
	r := &d.resources
	r.mu.Lock()
	//duty:resource_reconcile
	if r.running || len(r.providers.all()) == 0 || !r.due && d.now().Sub(r.last) < d.o.ResourceInterval {
		r.mu.Unlock()
		return
	}
	r.running, r.due = true, false
	r.mu.Unlock()
	d.goSafe("resources", func() {
		defer func() {
			r.mu.Lock()
			r.running = false
			due := r.due
			r.mu.Unlock()
			if due {
				d.poke() // a run ended during the pass
			}
		}()
		d.reconcileProviders(d.ctx, c, nil)
	})
}

// reconcileProviders runs one reconcile pass of every resource provider,
// one pass at a time. leaving are the executions whose containers the
// caller removes next (ResourceOwnerStatus.SiteLeaving), nil for none. It
// returns what of theirs the pass couldn't settle or look at.
func (d *daemon) reconcileProviders(ctx context.Context, c *components, leaving map[domain.ID]runtime.AttemptState) []unsettledSite {
	r := &d.resources
	r.pass.Lock()
	defer r.pass.Unlock()
	var total extension.ResourceReport
	var errs []error
	var unsettled []unsettledSite
	providers := r.providers.all()
	for _, name := range providerNames(providers) {
		asked := leavingAsked{provider: name, leaving: leaving}
		report, err := providers[name].Reconcile(ctx, func(ctx context.Context, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
			st, err := d.ownerStatus(ctx, c, o)
			_, st.SiteLeaving = leaving[o.ExecutionID]
			asked.answered(o, err)
			return st, err
		})
		unsettled = append(unsettled, asked.unsettled(report.Unsettled, err)...)
		total.Active += report.Active
		total.Released += report.Released
		total.Removed += report.Removed
		total.Retained += report.Retained
		total.Attention = append(total.Attention, report.Attention...)
		// What a pass found lost is said once, so it is recorded whether or
		// not the rest of the pass failed.
		for _, loss := range report.Lost {
			d.recordLoss(ctx, name, loss)
		}
		if len(report.Gone) > 0 {
			if e := d.sites.forget(name, report.Gone); e != nil {
				d.log.Warn("couldn't forget sites that are gone", "provider", name, "error", e.Error())
			}
		}
		if err != nil && ctx.Err() == nil {
			errs = append(errs, err)
		}
	}
	err := errors.Join(errs...)
	if err != nil {
		d.report("resources", "", "reconcile_failed", err.Error())
	} else {
		d.clear("resources", "")
	}
	r.mu.Lock()
	r.last, r.report, r.err = d.now(), total, err
	r.mu.Unlock()
	return unsettled
}

// recordLoss puts work that went with a resource's site in the history of
// the run that left it there, and in the log. It is written even as the
// daemon stops: the provider doesn't say it twice. One from a provider the
// run never had there is refused, and only logged.
func (d *daemon) recordLoss(ctx context.Context, provider string, loss extension.ResourceLoss) {
	d.log.Warn("work was lost with the machine it was on", "provider", provider, "work", loss.Owner.WorkID, "execution", loss.Owner.ExecutionID, "ref", loss.Ref, "site", loss.Site, "reason", loss.Reason, "summary", loss.Summary)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	bound := d.boundProvider(ctx, loss.Owner.ExecutionID)
	err := d.coord.Transact(ctx, storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
		return runtime.RecordLossInTx(tx, d.now(), provider, loss, bound)
	})
	if err != nil {
		d.log.Error("couldn't record lost work in its run's history", "provider", provider, "execution", loss.Owner.ExecutionID, "error", err.Error())
	}
}

// boundProvider is the resource provider the binding of an attempt names,
// for one with no record of those it was given at a site; "" for none. The
// config is read outside a transaction: a pinned one may need its own.
func (d *daemon) boundProvider(ctx context.Context, execution domain.ID) string {
	var state runtime.AttemptState
	if err := storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) (err error) {
		state, err = runtime.AttemptStateInTx(tx, execution)
		return err
	}); err != nil || len(state.Served) > 0 {
		return ""
	}
	desc, err := d.configs.Resource(state)
	if err != nil || desc == nil {
		return ""
	}
	return desc.Provider
}

func providerNames(m map[string]extension.ResourceProvider) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ownerStatus reports durable state: an execution is done only when terminal
// with its physical resource exclusion confirmed, so nothing still runs in a
// workspace that is about to be removed.
func (d *daemon) ownerStatus(ctx context.Context, c *components, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
	var st extension.ResourceOwnerStatus
	var x domain.Execution
	err := storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) error {
		w, err := tx.Work(o.WorkID)
		if err != nil {
			return err
		}
		if w.ScopeID != o.ScopeID {
			return storage.ErrNotFound
		}
		st.WorkDone = w.State == domain.WorkCompleted || w.State == domain.WorkFailed || w.State == domain.WorkCancelled
		st.WorkSucceeded = w.State == domain.WorkCompleted
		x, err = tx.Execution(o.ExecutionID)
		return err
	})
	if errors.Is(err, storage.ErrNotFound) {
		return extension.ResourceOwnerStatus{}, nil
	} else if err != nil {
		return st, err
	}
	st.Known = true
	atSite := false
	switch x.State {
	case domain.ExecutionCompleted, domain.ExecutionWaiting, domain.ExecutionHandoff, domain.ExecutionFailed, domain.ExecutionCancelled:
		state, err := c.scheduler.InspectAttempt(ctx, o.ExecutionID)
		if err != nil {
			return st, err
		}
		st.ExecutionDone, atSite = state.Excluded, state.AtSite()
		st.ExecutionSucceeded = x.State != domain.ExecutionFailed && x.State != domain.ExecutionCancelled
	}
	if err := d.containerStatus(ctx, o, atSite, &st); err != nil {
		return st, err
	}
	return st, nil
}

// resourceCheck reports leases needing attention for doctor, and the
// containers the last container reconcile couldn't remove: one whose
// output couldn't be collected stays, with the workspace it would come
// back to, until a later pass collects it.
func (d *daemon) resourceCheck(ctx context.Context) runtime.Check {
	check := d.resourceLeaseCheck(ctx)
	d.instances.check(&check)
	if err := d.containers.reconcileFailed(); err != nil {
		check.Status, check.Code = runtime.CheckWarn, "container_reconcile_failed"
		if errors.Is(err, extension.ErrContainerUncollected) {
			check.Code = "container_uncollected"
		}
		for _, line := range strings.Split(err.Error(), "\n") {
			check.Items = append(check.Items, "container "+line)
		}
	}
	return check
}

func (d *daemon) resourceLeaseCheck(context.Context) runtime.Check {
	r := &d.resources
	r.mu.Lock()
	defer r.mu.Unlock()
	check := runtime.Check{Name: "resources", Status: runtime.CheckOK, Code: "ok", Detail: fmt.Sprintf("%d active resource lease(s)", r.report.Active)}
	if r.last.IsZero() {
		check.Status, check.Code, check.Detail = runtime.CheckInfo, "not_reconciled", "resource leases not yet reconciled"
		return check
	}
	for _, a := range r.report.Attention {
		item := a.Mode + " " + a.Ref + " " + a.Code
		if !a.RetainUntil.IsZero() {
			item += " until " + a.RetainUntil.UTC().Format(time.RFC3339)
		}
		check.Items = append(check.Items, item)
		if a.Code == "cleanup_failed" {
			check.Status, check.Code = runtime.CheckWarn, "cleanup_failed"
		} else if check.Status == runtime.CheckOK {
			check.Status, check.Code = runtime.CheckInfo, "retained"
		}
	}
	if r.swept {
		// The last sweep: what it removed, and the spare workspaces it kept
		// because they hold unsaved work or something runs from them.
		check.Detail += fmt.Sprintf("; the sweep at %s removed %d spare workspace(s) and kept %d", r.lastSweep.UTC().Format(time.RFC3339), len(r.sweep.Removed), len(r.sweep.Kept))
		for _, s := range r.sweep.Removed {
			check.Items = append(check.Items, "swept "+s.Mode+" "+s.Ref+" "+s.Spare)
		}
		for _, s := range r.sweep.Kept {
			check.Items = append(check.Items, "kept "+s.Mode+" "+s.Ref+" "+s.Spare+": "+s.Kept)
			if check.Status == runtime.CheckOK {
				check.Status, check.Code = runtime.CheckInfo, "spare_kept"
			}
		}
		if r.sweepErr != nil && check.Status != runtime.CheckWarn {
			check.Status, check.Code = runtime.CheckWarn, "sweep_failed"
		}
	}
	if r.err != nil {
		check.Status, check.Code = runtime.CheckWarn, "reconcile_failed"
	}
	return check
}
