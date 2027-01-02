package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// Scheduled jobs (05-01) as an in-process extension, composed by the host
// through the public contract alone. Each enabled scope's `schedule` entry
// registers a one-shot webhook ingress (custom POSTs at /schedule/<scope>/
// <entry>/<job>/<token> on the webhook listener); its timed jobs get durable
// core timers whose calendar recurrence and six-hour catch-up are
// Recurrence, reconciled with every configure; code-host deliveries a job's
// `on.events` selects become derived job triggers; and the `schedule` route
// makes every trigger input of the job's standing Work. A job therefore runs
// only through event → route → Work → Execution.

const (
	ensureGap = time.Minute
	passLimit = 100
)

// The code-host delivery Events a job's `on.events` selects: the raw
// deliveries the GitHub extension accepts, read by their public schema.
const (
	typeDelivery     = "github.delivery"
	schemaDelivery   = "github.delivery.v1"
	maxDeliveryFiles = 1000
	maxPushCommits   = 2048
)

type deliveryPayload struct {
	Event    string `json:"event"`
	Action   string `json:"action,omitempty"`
	Delivery string `json:"delivery"`
	Ref      string `json:"ref,omitempty"`
	Before   string `json:"before,omitempty"`
	After    string `json:"after,omitempty"`
	// Conclusion is how a finished check suite or run ended.
	Conclusion string   `json:"conclusion,omitempty"`
	Files      []string `json:"files,omitempty"`
	Commits    int      `json:"commits,omitempty"`
}

// source is a registered entry's ingress.
type source struct {
	name      string
	scope     domain.ID
	namespace string
	ingress   *Ingress
}

// Extension is the schedule extension.
type Extension struct {
	extension.NoWords

	h inproc.Host

	mu         sync.Mutex
	entries    []Entry // the last configure's, enabled scopes' and disabled ones'
	configured bool    // whether a configure has carried a generation
	public     string
	sources    map[string]*source // by namespace, the enabled entries'
	lastEnsure time.Time
	codes      map[string]string // by task
	// jobs are the job Works' IDs as of jobsAt (jobWorksInTx).
	jobs   []domain.ID
	jobsAt time.Time
}

// New returns the schedule extension.
func New() *Extension { return &Extension{sources: map[string]*source{}, codes: map[string]string{}} }

var (
	_ inproc.Typed      = (*Extension)(nil)
	_ inproc.Router     = (*Extension)(nil)
	_ inproc.WorkKinder = (*Extension)(nil)
	_ inproc.Recurring  = (*Extension)(nil)
	_ inproc.Starter    = (*Extension)(nil)
	_ inproc.Configurer = (*Extension)(nil)
	_ inproc.Ingester   = (*Extension)(nil)
	_ inproc.Webhooker  = (*Extension)(nil)
	_ inproc.Tasker     = (*Extension)(nil)
	_ inproc.Checker    = (*Extension)(nil)
	_ inproc.Targeter   = (*Extension)(nil)

	_ extension.AddressProvider = (*Extension)(nil)
	_ extension.AddressRevealer = (*Extension)(nil)
)

func (*Extension) Name() string { return Type }

func (*Extension) Types() []inproc.ConfigType {
	return []inproc.ConfigType{
		{Kind: protocol.ValidateExtension, Type: Type, Ingress: true, Validate: ValidateExtension, Sources: entrySources, Describe: describeJobs, Fields: []protocol.FieldDecl{
			{Name: "namespace", Help: "stable source identity and correlation-key source", Required: true},
			{Name: "scope", Help: "the containing scope's id, which it is when left out"},
			{Name: "webhook_secret", Help: "names a selected scope secret that verifies webhook triggers"},
			{Name: "jobs", Help: "name, prompt (what an agent is told to do), every_minutes | at | cron, time_zone (of at and cron, UTC by default), on {events, branches, paths, conclusions, webhook}", Required: true},
		}},
		{Kind: protocol.ValidateRoute, Type: Type, Fields: []protocol.FieldDecl{{Name: "jobs", Help: "job names the route takes"}, {Name: "triggers", Help: "trigger kinds"}},
			Validate: func(c json.RawMessage, _ []string) error { return ValidateRoute(c) }, Describe: func(c json.RawMessage) []inproc.Entry {
				if d := DescribeRoute(c); d != "" {
					return []inproc.Entry{{Detail: d}}
				}
				return nil
			}},
	}
}

// describeJobs lists a schedule entry's jobs and when each runs. The entry
// was validated when its config loaded.
func describeJobs(c json.RawMessage) []inproc.Entry {
	var s ExtensionConfig
	if json.Unmarshal(c, &s) != nil {
		return nil
	}
	out := make([]inproc.Entry, len(s.Jobs))
	for i, j := range s.Jobs {
		out[i] = inproc.Entry{Name: j.Name, Detail: j.Describe()}
	}
	return out
}

func (*Extension) Routes() map[string]extension.RouteHandler {
	return map[string]extension.RouteHandler{Type: Route{}}
}

// WorkKinds: job Work is standing, with the one-pending-run trigger
// selection, and timed, so a dry run starts no job. Standing Work arms no
// automatic retry (an executor may still hint one): a job is often not safe
// to repeat (posting, deploying), and its next trigger is its retry.
func (*Extension) WorkKinds() []inproc.WorkKind {
	return []inproc.WorkKind{{Kind: WorkKind, Standing: true, Timed: true, Trigger: SelectTrigger}}
}

func (*Extension) Recurrences() map[string]inproc.RecurrenceFunc {
	return map[string]inproc.RecurrenceFunc{RecurrenceKind: Recurrence}
}

func (x *Extension) Start(_ context.Context, h inproc.Host) error {
	x.h = h
	return nil
}

// Configure takes the generation's entries, makes the registered sources the
// enabled ones', and reconciles the timers and the jobs' places in the event
// log with them at once.
func (x *Extension) Configure(ctx context.Context, p protocol.ConfigureParams) {
	var entries []Entry
	add := func(es []protocol.ConfigEntry, enabled bool) {
		for _, e := range es {
			if e.Type != Type {
				continue
			}
			settings, err := ParseExtension(e.Config, e.Secrets)
			if err != nil || settings.Scope != e.ScopeID {
				continue
			}
			entries = append(entries, Entry{Scope: domain.ID(e.ScopeID), Enabled: enabled, Settings: settings, name: e.Name})
		}
	}
	add(p.Entries, true)
	add(p.Disabled, false)
	x.mu.Lock()
	x.entries, x.public = entries, p.PublicURL
	// A daemon that is starting configures its packages before it has a
	// generation: no entries then doesn't mean the jobs are gone.
	x.configured = p.Generation != "" || len(entries) > 0
	x.registerLocked()
	x.mu.Unlock()
	x.ensure(ctx, true)
	x.place(ctx)
}

// registerLocked keeps the registration of each enabled entry named as
// before, whose ingress reads its current settings, and registers the rest.
// An entry that was removed, or moved to another scope, name or namespace,
// is let go.
func (x *Extension) registerLocked() {
	registered := x.sources
	x.sources = map[string]*source{}
	for _, e := range x.entries {
		ns := e.Settings.Namespace
		if !e.Enabled || x.sources[ns] != nil {
			continue
		}
		name := Type + "/" + string(e.Scope) + "/" + e.name
		if prev := registered[ns]; prev != nil && prev.name == name {
			x.sources[ns] = prev
			continue
		}
		x.sources[ns] = &source{name: name, scope: e.Scope, namespace: ns, ingress: NewIngress(ns, x.settings(ns), x.now)}
	}
}

// settings reads an entry's settings from the current generation, so job
// edits apply without re-registering the ingress.
func (x *Extension) settings(namespace string) func() (Settings, bool) {
	return func() (Settings, bool) {
		x.mu.Lock()
		defer x.mu.Unlock()
		for _, e := range x.entries {
			if e.Settings.Namespace == namespace && e.Enabled {
				return e.Settings, true
			}
		}
		return Settings{}, false
	}
}

// Sources are the enabled entries' webhook ingresses.
func (x *Extension) Sources() []inproc.Source {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make([]inproc.Source, 0, len(x.sources))
	for _, s := range x.sources {
		out = append(out, inproc.Source{Name: s.name, Source: extension.Source{Namespace: s.namespace, ScopeID: s.scope}, Ingress: s.ingress})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Webhook serves an entry's job webhooks: path is "<scope>/<entry>/<job>/
// <token>". The entry's mount, "<scope>/<entry>", has the handler too (it
// finds no job there), so a host that mounts a webhook path with the paths
// beneath it (a package's configure result) mounts the entry.
func (x *Extension) Webhook(path string) http.Handler {
	parts := strings.SplitN(path, "/", 3)
	if len(parts) < 2 {
		return nil
	}
	if len(parts) == 2 {
		parts = append(parts, "")
	}
	mount := Type + "/" + parts[0] + "/" + parts[1]
	var src *source
	x.mu.Lock()
	for _, s := range x.sources {
		if s.name == mount {
			src = s
		}
	}
	x.mu.Unlock()
	if src == nil {
		return nil
	}
	push := func(ctx context.Context, d extension.Delivery) error { return x.h.Deliver(ctx, src.name, d) }
	inner := WebhookHandler(src.namespace, x.secret(src), x.settings(src.namespace), push, x.now)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.URL.Path, r2.URL.RawPath = "/"+parts[2], ""
		inner.ServeHTTP(w, r2)
	})
}

// DeliveryAddresses are the enabled entries' webhook jobs' URLs, each named
// for its job and a secret, since it ends in the job's token.
func (x *Extension) DeliveryAddresses(context.Context) ([]extension.DeliveryAddress, error) {
	x.mu.Lock()
	sources := make([]*source, 0, len(x.sources))
	for _, s := range x.sources {
		sources = append(sources, s)
	}
	x.mu.Unlock()
	sort.Slice(sources, func(i, j int) bool { return sources[i].name < sources[j].name })
	var out []extension.DeliveryAddress
	for _, src := range sources {
		settings, ok := x.settings(src.namespace)()
		if !ok {
			continue
		}
		for _, j := range settings.Jobs {
			if j.Webhook() {
				out = append(out, extension.DeliveryAddress{Source: src.name, Name: j.Name, Secret: true})
			}
		}
	}
	return out, nil
}

// RevealAddress is a webhook job's path with its token.
func (x *Extension) RevealAddress(ctx context.Context, name, job string) (string, error) {
	var src *source
	x.mu.Lock()
	for _, s := range x.sources {
		if s.name == name {
			src = s
		}
	}
	x.mu.Unlock()
	if src == nil {
		return "", storage.ErrNotFound
	}
	settings, ok := x.settings(src.namespace)()
	if !ok || !slices.ContainsFunc(settings.Jobs, func(j Job) bool { return j.Name == job && j.Webhook() }) {
		return "", storage.ErrNotFound
	}
	secret, err := x.secret(src)(ctx)
	if err != nil {
		return "", &extension.OperationError{Code: "secret_unavailable", Message: "the entry's webhook_secret is unavailable, so the job's URL can't be worked out"}
	}
	return "/" + src.name + "/" + job + "/" + Token(secret, src.namespace, job), nil
}

// secret resolves an entry's webhook_secret in its scope.
func (x *Extension) secret(src *source) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		settings, ok := x.settings(src.namespace)()
		if !ok || settings.WebhookSecret == "" || x.h.Secrets == nil {
			return "", ErrCredential
		}
		values, err := x.h.Secrets(ctx, src.scope, "", []string{settings.WebhookSecret})
		if err != nil || values[settings.WebhookSecret] == "" {
			return "", ErrCredential
		}
		return values[settings.WebhookSecret], nil
	}
}

// prompt is what the current generation's job with that key is told to do.
func (x *Extension) prompt(key domain.CorrelationKey) string {
	name, ok := ParseJobKey(key.ExternalID)
	if !ok {
		return ""
	}
	for _, e := range x.snapshot() {
		if e.Enabled && e.Settings.Namespace == key.Source {
			if j, ok := e.Settings.Job(name); ok {
				return strings.TrimSpace(j.Prompt)
			}
		}
	}
	return ""
}

func (x *Extension) now() time.Time {
	if x.h.Now != nil {
		return x.h.Now()
	}
	return time.Now()
}

// Tasks: deliveries become job triggers when one is accepted, finished runs
// are announced when Work changes, and the timers get a repair pass when a
// slot fires, besides the one each configure makes. A task with a backlog or
// a failure keeps its pace until it clears.
func (x *Extension) Tasks() []inproc.Task {
	return []inproc.Task{
		{Name: "deliveries", Plan: x.planDeliveries},
		{Name: "runs", Plan: x.planRuns},
		{Name: "timers", Pace: ensureGap, Plan: x.planTimers},
	}
}

func (x *Extension) planDeliveries(ctx context.Context) (inproc.TaskPlan, error) {
	examined, err := x.translate(ctx)
	if err != nil || examined >= passLimit || x.code("deliveries") != "" {
		return inproc.TaskPlan{}, err
	}
	return inproc.TaskPlan{Families: []string{typeDelivery}}, nil
}

func (x *Extension) planRuns(ctx context.Context) (inproc.TaskPlan, error) {
	// Woken by a change, so the job Work that changed may be a new one.
	x.mu.Lock()
	x.jobs = nil
	x.mu.Unlock()
	n, err := x.publish(ctx)
	if err != nil || n >= passLimit || x.code("runs") != "" {
		return inproc.TaskPlan{}, err
	}
	return inproc.TaskPlan{Work: true}, nil
}

func (x *Extension) planTimers(ctx context.Context) (inproc.TaskPlan, error) {
	x.ensure(ctx, false)
	if x.code("timers") != "" {
		return inproc.TaskPlan{}, nil
	}
	// The timers are durable and change outside a configure only when one
	// fires, so that is when the pass looks again. It asks for no time: a
	// daemon stopped until its next slot owes the pass nothing before then.
	return inproc.TaskPlan{Families: []string{TypeSlot}}, nil
}

// report records one task's code and reports them all, so one task's
// success never clears another's failure.
func (x *Extension) report(task, code string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.codes[task] = code
	var codes []string
	for _, task := range []string{"timers", "deliveries", "runs"} {
		if c := x.codes[task]; c != "" {
			codes = append(codes, c)
		}
	}
	if x.h.Report != nil {
		x.h.Report(strings.Join(codes, ","))
	}
}

func (x *Extension) code(task string) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.codes[task]
}

func (x *Extension) snapshot() []Entry {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]Entry(nil), x.entries...)
}

// ensure reconciles the schedule timers with the generation: each configure,
// and a repair pass when a slot fires (every minute while one fails). A dry
// run arms nothing.
func (x *Extension) ensure(ctx context.Context, force bool) {
	if x.h.DryRun || x.h.Timers == nil {
		return
	}
	x.mu.Lock()
	if !force && x.now().Sub(x.lastEnsure) < ensureGap {
		x.mu.Unlock()
		return
	}
	x.lastEnsure = x.now()
	x.mu.Unlock()
	res, err := Ensure(ctx, x.h.Store, x.now(), x.h.Timers, x.snapshot())
	code := strings.Join(res.Codes, ",")
	if err != nil {
		code = storageCode(err)
	}
	x.report("timers", code)
	if res.Armed+res.Rearmed+res.Cancelled > 0 {
		if x.h.Log != nil {
			x.h.Log.Info("schedule timers reconciled", "armed", res.Armed, "rearmed", res.Rearmed, "cancelled", res.Cancelled, "kept", res.Kept)
		}
		x.nudge()
	}
}

func (x *Extension) nudge() {
	if x.h.Nudge != nil {
		x.h.Nudge()
	}
}

func storageCode(err error) string {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	case errors.Is(err, storage.ErrConflict):
		return "conflict"
	case errors.Is(err, inproc.ErrCausalLimit):
		// Out of process, a derived trigger the causal limits refuse is
		// reported once the rest of the batch has committed (#428).
		return "causal_rejected"
	}
	return "storage_failed"
}

// place records where the jobs that take deliveries start, and forgets the
// ones that are gone. A failure is reported, and the deliveries task, which
// reconciles them too, tries again.
func (x *Extension) place(ctx context.Context) {
	if x.h.Store == nil {
		return
	}
	err := x.h.Store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
		entries, ok := x.generation()
		if !ok {
			return nil
		}
		latest, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		stored, at, err := placesInTx(tx, entries, latest)
		if err != nil {
			return err
		}
		return at.put(tx, stored)
	})
	if err != nil {
		x.report("deliveries", storageCode(err))
	}
}

// generation is the current generation's entries, false before the first.
func (x *Extension) generation() ([]Entry, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]Entry(nil), x.entries...), x.configured
}

// translate turns code-host deliveries into job triggers.
func (x *Extension) translate(ctx context.Context) (int, error) {
	examined, codes, err := x.translateDeliveries(ctx, passLimit)
	code := strings.Join(codes, ",")
	if err != nil && ctx.Err() == nil {
		code = storageCode(err)
	}
	x.report("deliveries", code)
	return examined, nil
}

// translateDeliveries reads accepted code-host deliveries after a durable
// cursor and, for each job in the delivery's scope whose `on` selects it and
// that was there when it arrived (places), accepts a derived schedule.event
// trigger (parent: the delivery), all in one transaction with the cursor.
// Replaying a delivery yields the same trigger identity, so a crash repeats
// nothing.
func (x *Extension) translateDeliveries(ctx context.Context, limit int) (int, []string, error) {
	var examined int
	var codes []string
	now := x.now()
	err := x.h.Store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		examined, codes = 0, nil
		// Read here, so a pass that an apply overtakes and that runs again
		// doesn't bring back a job the apply removed.
		all, ok := x.generation()
		if !ok {
			return nil
		}
		entries := map[domain.ID][]Settings{}
		active, hidden := false, false
		for _, e := range all {
			takes := slices.ContainsFunc(e.Settings.Jobs, Job.takesDeliveries)
			if !e.Enabled {
				hidden = hidden || takes
				continue
			}
			active = active || takes
			entries[e.Scope] = append(entries[e.Scope], e.Settings)
		}
		// Read before the Events, so the end of the log is no later than
		// what the page after it has seen.
		latest, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		stored, at, err := placesInTx(tx, all, latest)
		if err != nil {
			return err
		}
		events, err := tx.Events(at.cursor, limit)
		if err != nil {
			return err
		}
		for _, a := range events {
			examined++
			at.cursor = a.Sequence
			if !active || a.Event.Type != typeDelivery {
				continue
			}
			var p deliveryPayload
			if a.Event.Data.Schema != schemaDelivery || json.Unmarshal(a.Event.Data.Data, &p) != nil {
				continue
			}
			scope, err := x.h.EventScope(tx, a)
			if err != nil || len(entries[scope]) == 0 {
				continue
			}
			delivery := Delivery{EventID: a.Event.ID, ID: p.Delivery, Event: p.Event, Action: p.Action, Ref: p.Ref, Before: p.Before, SHA: p.After, Conclusion: p.Conclusion, Files: p.Files,
				Truncated: len(p.Files) >= maxDeliveryFiles || p.Commits >= maxPushCommits}
			for _, s := range entries[scope] {
				for _, j := range s.Jobs {
					if !j.Matches(delivery) || a.Sequence <= at.starts[startKey(scope, s.Namespace, j.Name)] {
						continue
					}
					if other, err := workElsewhere(tx, scope, s.Namespace, j.Name); err != nil {
						return err
					} else if other != "" {
						// The host would refuse the trigger, and the
						// whole pass with it.
						codes = append(codes, codeWorkElsewhere)
						continue
					}
					trigger := EventTrigger(s.Namespace, j, delivery, a.Event)
					trigger.ReceivedAt = now
					if _, _, err := x.h.AcceptDerivedInTx(tx, scope, a.Event.ID, trigger); errors.Is(err, inproc.ErrCausalLimit) {
						codes = append(codes, "causal_rejected")
					} else if err != nil {
						return err
					}
				}
			}
		}
		// The host shows only the Events of enabled scopes with an entry, so
		// the last one seen can be far behind the log's end. Going on from the
		// end keeps an entry added in a busy scope from paging through that
		// scope's past. A disabled scope's Events are not shown and may be
		// waiting, so they hold the cursor back.
		if examined < limit && !hidden {
			at.cursor = max(at.cursor, latest)
		}
		return at.put(tx, stored)
	})
	return examined, codes, err
}

// publish announces each finished job run (05-02) as a derived Event of its
// trigger on the job's key, in one transaction with the job's checkpoint,
// so `job:` waits wake through ordinary dependency aliases and a crash
// repeats nothing.
func (x *Extension) publish(ctx context.Context) (int, error) {
	n, codes, err := x.publishRuns(ctx, passLimit)
	code := strings.Join(codes, ",")
	if err != nil && ctx.Err() == nil {
		code = storageCode(err)
	}
	x.report("runs", code)
	if n > 0 {
		x.nudge()
	}
	return n, nil
}

func (x *Extension) publishRuns(ctx context.Context, limit int) (int, []string, error) {
	var published int
	var codes []string
	now := x.now()
	// The host takes no Event into a scope without an enabled entry, and
	// would refuse the whole pass for one. A run that ends in such a scope is
	// announced once the scope has an enabled entry again.
	open := map[domain.ID]bool{}
	for _, e := range x.snapshot() {
		open[e.Scope] = open[e.Scope] || e.Enabled
	}
	err := x.h.Store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		published, codes = 0, nil
		works, err := x.jobWorksInTx(tx, now)
		if err != nil {
			return err
		}
		works = slices.DeleteFunc(works, func(w domain.Work) bool { return !open[w.ScopeID] })
		ended, err := endedRunsInTx(tx, works, now, limit)
		if err != nil {
			return err
		}
		for _, e := range ended {
			if e.Event.ID != "" {
				if _, _, err := x.h.AcceptDerivedInTx(tx, e.Scope, e.Parent, e.Event); errors.Is(err, inproc.ErrCausalLimit) {
					codes = append(codes, "causal_rejected")
				} else if err != nil {
					return err
				} else {
					published++
				}
			}
			if err := MarkEndedInTx(tx, e.Work, e.Attempt); err != nil {
				return err
			}
		}
		return nil
	})
	return published, codes, err
}

// jobWorksInTx are the job Works. The query for them still has the host
// read every job Work ever made, so the job Works' IDs are kept and the
// query made again only every ensureGap; between, each known job Work is
// read by ID. A job Work made since is found at the next query, so its
// first run is announced up to ensureGap late.
func (x *Extension) jobWorksInTx(tx storage.Tx, now time.Time) ([]domain.Work, error) {
	x.mu.Lock()
	ids, at := x.jobs, x.jobsAt
	x.mu.Unlock()
	if ids == nil || now.Sub(at) >= ensureGap || now.Before(at) {
		works, err := tx.QueryWorks(storage.WorkQuery{Kind: WorkKind})
		if err != nil {
			return nil, err
		}
		ids := make([]domain.ID, 0, len(works))
		for _, w := range works {
			ids = append(ids, w.ID)
		}
		x.mu.Lock()
		x.jobs, x.jobsAt = ids, now
		x.mu.Unlock()
		return works, nil
	}
	var works []domain.Work
	for _, id := range ids {
		w, err := tx.Work(id)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		works = append(works, w)
	}
	return works, nil
}

// Targets resolves `job:<name>` waits (05-02) against the current
// generation: the job's key in its schedule entry and the run-ended types.
func (x *Extension) Targets() map[string]func(context.Context, domain.ID, string) (domain.CorrelationKey, []string, bool) {
	return map[string]func(context.Context, domain.ID, string) (domain.CorrelationKey, []string, bool){"job": x.job}
}

func (x *Extension) job(_ context.Context, scope domain.ID, name string) (domain.CorrelationKey, []string, bool) {
	for _, e := range x.snapshot() {
		if e.Scope != scope {
			continue
		}
		if _, ok := e.Settings.Job(name); ok {
			return domain.CorrelationKey{Source: e.Settings.Namespace, ExternalID: JobKey(name)}, append([]string(nil), RunTypes...), true
		}
	}
	return domain.CorrelationKey{}, nil, false
}

// Checks: each entry's jobs and their next timed slot, (with secrets) each
// webhook job's full signed URL, and what the configuration says and can't do.
func (x *Extension) Checks() []inproc.Check {
	return []inproc.Check{{Run: x.check}, {Deep: true, Run: x.webhookCheck}, inproc.ConfigCheck(reviewConfig)}
}

// check reports each entry's jobs and their next timed slot. It makes no
// service calls.
func (x *Extension) check(ctx context.Context, _ protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: "schedule", Status: inproc.CheckOK, Code: "ok"}
	entries := x.snapshot()
	if len(entries) == 0 {
		check.Status, check.Code, check.Detail = inproc.CheckInfo, "not_configured", "no schedule entries are configured"
		return check
	}
	var timers map[domain.ID]domain.Timer
	var elsewhere map[domain.ID]domain.ID // by timer ID, the other scope that has the job's Work
	_ = x.h.Store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
		timers, elsewhere = map[domain.ID]domain.Timer{}, map[domain.ID]domain.ID{}
		all, err := tx.ListTimers()
		if err != nil {
			return err
		}
		for _, t := range all {
			timers[t.ID] = t
		}
		for _, e := range entries {
			for _, j := range e.Settings.Jobs {
				id := domain.ID(TimerID(e.Settings.Namespace, j.Name))
				if elsewhere[id], err = workElsewhere(tx, e.Scope, e.Settings.Namespace, j.Name); err != nil {
					return err
				}
			}
		}
		return nil
	})
	for _, task := range []string{"timers", "deliveries"} {
		if code := x.code(task); code != "" && check.Status == inproc.CheckOK {
			check.Status, check.Code = inproc.CheckWarn, code
		}
	}
	if x.h.DryRun {
		check.Detail = "dry run: no schedule timers are armed and no job starts"
	}
	for _, e := range entries {
		for _, j := range e.Settings.Jobs {
			item := e.Settings.Namespace + ": job " + j.Name
			id := domain.ID(TimerID(e.Settings.Namespace, j.Name))
			if other := elsewhere[id]; other != "" {
				if check.Status == inproc.CheckOK {
					check.Status, check.Code = inproc.CheckWarn, codeWorkElsewhere
				}
				check.Items = append(check.Items, item+": never runs here, because its Work is in scope "+string(other)+"; give the entry a namespace of its own in this scope")
				continue
			}
			var triggers []string
			if t, ok := timers[id]; ok && j.Recurring() {
				triggers = append(triggers, "next "+t.FireAt.UTC().Format(time.RFC3339))
			} else if j.Recurring() {
				triggers = append(triggers, "timer pending")
			}
			if j.On != nil && len(j.On.Events) > 0 {
				triggers = append(triggers, "events "+strings.Join(j.On.Events, ","))
			}
			if j.Webhook() {
				triggers = append(triggers, "webhook")
			}
			if len(triggers) == 0 {
				triggers = append(triggers, "manual only")
			}
			if !e.Enabled {
				triggers = append(triggers, "scope disabled")
			}
			check.Items = append(check.Items, item+": "+strings.Join(triggers, "; "))
		}
	}
	check.Items = append(check.Items, x.webhookItems()...)
	sort.Strings(check.Items)
	return check
}

// webhookItems describes each entry's webhook exposure.
func (x *Extension) webhookItems() []string {
	x.mu.Lock()
	sources := make([]*source, 0, len(x.sources))
	for _, s := range x.sources {
		sources = append(sources, s)
	}
	x.mu.Unlock()
	var out []string
	for _, src := range sources {
		settings, ok := x.settings(src.namespace)()
		if !ok {
			continue
		}
		for _, j := range settings.Jobs {
			if j.Webhook() {
				out = append(out, src.namespace+": job "+j.Name+" POST /"+src.name+"/"+j.Name+"/<token> (doctor --check-secrets prints the URL)")
			}
		}
	}
	return out
}

// webhookCheck (check_secrets only) prints each webhook job's full signed
// path; the token is a capability derived from the entry's secret.
func (x *Extension) webhookCheck(ctx context.Context, _ protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: "schedule_webhooks", Status: inproc.CheckOK, Code: "ok"}
	x.mu.Lock()
	sources := make([]*source, 0, len(x.sources))
	for _, s := range x.sources {
		sources = append(sources, s)
	}
	public := x.public
	x.mu.Unlock()
	for _, src := range sources {
		settings, ok := x.settings(src.namespace)()
		if !ok {
			continue
		}
		for _, j := range settings.Jobs {
			if !j.Webhook() {
				continue
			}
			secret, err := x.secret(src)(ctx)
			if err != nil {
				check.Status, check.Code = inproc.CheckFail, "credential_unavailable"
				check.Items = append(check.Items, fmt.Sprintf("%s: job %s: webhook secret unavailable", src.namespace, j.Name))
				continue
			}
			check.Items = append(check.Items, fmt.Sprintf("%s: job %s: POST %s/%s/%s/%s", src.namespace, j.Name, public, src.name, j.Name, Token(secret, src.namespace, j.Name)))
		}
	}
	if len(check.Items) == 0 {
		check.Status, check.Code = inproc.CheckInfo, "not_configured"
	}
	sort.Strings(check.Items)
	return check
}

// entrySources are the sources an entry registers: its namespace, in the scope
// it is in (inproc.ConfigType.Sources). Configure leaves out an entry that
// doesn't parse or names another scope.
func entrySources(e protocol.ConfigEntry) ([]extension.Source, error) {
	s, err := ParseExtension(e.Config, e.Secrets)
	if err != nil || s.Scope != e.ScopeID {
		return nil, err
	}
	return []extension.Source{{Namespace: s.Namespace, ScopeID: domain.ID(e.ScopeID)}}, nil
}
