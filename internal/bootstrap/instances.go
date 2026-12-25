package bootstrap

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// Resources made while a run keeps going (B12). A run asks for one it is granted
// (acquireInstance), and the host makes it, tells the run how to reach it, and
// removes it once what it belongs to has ended.
//
// Its record (runtime.Instance) says what is to be done, and is written first, so
// the work belongs to the instance and not to the call that asked: it outlasts a
// call that gives up, a turn and a daemon. One provider call for an instance runs
// at a time (startInstance), and whoever asks meanwhile gets its answer.

const (
	// instanceTimeout bounds one call to a provider to make or remove an
	// instance. How that went isn't known then, so it is asked again.
	instanceTimeout = 5 * time.Minute
	// reachTimeout bounds asking it how an instance is reached.
	reachTimeout = 30 * time.Second
	// instanceWait is how long a call waits for the instance it asks for
	// (Options.instanceWait). A toolbelt client gives up after a minute.
	instanceWait = 40 * time.Second
	// instanceCalls bounds the instances made and removed at once.
	instanceCalls = 16
	// instanceStuck is how many calls in a row settle nothing before doctor
	// says so.
	instanceStuck = 3
)

// instanceState is what this process is doing with instances.
type instanceState struct {
	mu    sync.Mutex
	runs  map[string]*instanceRun // by runtime.Instance.Key
	seen  []runtime.Instance      // at the last pass
	last  time.Time
	busy  atomic.Bool
	due   atomic.Bool // asks for a pass now (releaseSoon)
	slots chan struct{}
}

// instanceRun is one call to a provider, for the instance with that ID. problem
// is why it refused, once done.
type instanceRun struct {
	id      string
	done    chan struct{}
	problem string
}

// acquireInput is extension.AcquireResource's input.
type acquireInput struct {
	Resource string `json:"resource,omitempty" doc:"the resource you are granted, by its name; leave it out for your workspace"`
	Access   string `json:"access,omitempty" doc:"how you want to reach it, one of the ways you are granted; may be left out when there is only one"`
	Name     string `json:"name,omitempty" doc:"a name of your choice, for a second one where you may have several"`
}

// instanceAnswer is extension.AcquireResource's answer for an instance.
type instanceAnswer struct {
	State    string `json:"state"`
	Resource string `json:"resource"`
	Access   string `json:"access"`
	Name     string `json:"name,omitempty"`
	// Handle and Secrets are how to reach it (extension.InstanceReach).
	Handle  map[string]string `json:"handle,omitempty"`
	Secrets map[string]string `json:"secrets,omitempty"`
	Note    string            `json:"note,omitempty"`
	Next    string            `json:"next,omitempty"`
}

func parseAcquire(in domain.Payload) (ask acquireInput, err error) {
	data := bytes.TrimSpace(in.Data)
	if len(data) == 0 || string(data) == "null" {
		return ask, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&ask) != nil || ask.Resource == "" && ask != (acquireInput{}) {
		return ask, &extension.OperationError{Code: "invalid_input", Message: extension.AcquireResource + " takes a resource, with the access you want and a name if you have several, or nothing for your workspace"}
	}
	return ask, nil
}

// acquireInstance serves an ask for something the run is granted. The host checks
// the grant and records the ask before the provider hears of it, and the run goes
// on whatever the answer.
func (d *daemon) acquireInstance(ctx context.Context, a extension.Authority, in acquireInput) (extension.WaitPlan, error) {
	attrs := map[string]string{}
	asked := func(result string) {
		attrs["resource.result"] = result
		d.observeResource(ctx, observability.Record{Name: "resource.asked", Attributes: attrs,
			Correlation: observability.Correlation{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID, EventID: a.TriggerID}})
	}
	refuse := func(code, message string) (extension.WaitPlan, error) {
		asked(code)
		return extension.WaitPlan{}, &extension.OperationError{Code: code, Message: message}
	}
	k := slices.IndexFunc(a.Resources, func(g extension.ResourceGrant) bool { return g.Name == in.Resource })
	if k < 0 {
		names := make([]string, 0, len(a.Resources))
		for _, g := range a.Resources {
			names = append(names, g.Name)
		}
		if len(names) == 0 {
			return refuse("no_resource", "this run is granted no such resource")
		}
		return refuse("no_resource", "name one of the resources this run is granted: "+strings.Join(names, ", "))
	}
	grant := a.Resources[k]
	attrs["resource.provider"], attrs["resource.name"] = grant.Provider, grant.Name
	if in.Access == "" && len(grant.Access) == 1 {
		in.Access = grant.Access[0].Name
	}
	access, ok := extension.FindAccess(grant.Access, in.Access)
	if !ok {
		names := make([]string, 0, len(grant.Access))
		for _, a := range grant.Access {
			names = append(names, a.Name)
		}
		return refuse("access_denied", "this run may reach "+grant.Name+" only by: "+strings.Join(names, ", "))
	}
	attrs["resource.access"] = access.Name
	if d.o.DryRun {
		return refuse("dry_run", "nothing is made in a dry run; carry on without it")
	}
	if in.Name != "" && !extension.InstanceName(in.Name) {
		return refuse("invalid_name", "a name is up to 63 lower-case letters, digits, - and _, and starts with a letter")
	}
	provider, err := d.instanceProvider(grant.Provider)
	if err != nil {
		return refuse("provider_unavailable", "what makes "+grant.Name+" isn't running now; try again later")
	}
	var state runtime.AttemptState
	if err := storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) (err error) {
		state, err = runtime.AttemptStateInTx(tx, a.ExecutionID)
		return err
	}); err != nil {
		return extension.WaitPlan{}, err
	}
	config, err := d.configs.ResourceGrant(state, grant.Name)
	if err != nil {
		return extension.WaitPlan{}, err
	}
	if config == nil {
		return refuse("no_resource", "this run is granted no such resource")
	}
	ask := runtime.InstanceAsk{By: extension.ResourceOwner{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID}, Grant: grant, PassEnv: config.PassEnv,
		RetainFailed: time.Duration(config.RetainFailedSeconds) * time.Second, Kind: access.Kind, Name: in.Name}
	var i runtime.Instance
	var found runtime.InstanceAsked
	id := "oc-" + strings.ToLower(rand.Text())
	guard := func() storage.Guard { return storage.Guard{Now: d.now(), Lease: &a.Lease} }
	if err = d.coord.Transact(ctx, guard(), func(tx storage.Tx) (err error) {
		i, found, err = runtime.AskInstanceInTx(tx, d.now(), ask, id)
		return err
	}); err != nil {
		var refused *extension.OperationError
		if errors.As(err, &refused) {
			asked(refused.Code)
		}
		return extension.WaitPlan{}, err
	}
	attrs["resource.instance"] = i.ID
	asked(string(found))

	var run *instanceRun
	//duty:resource_wait
	wait := time.NewTimer(d.o.instanceWait)
	defer wait.Stop()
	for waiting := i.State == runtime.InstanceMaking; waiting; {
		if run = d.startInstance(i); run == nil {
			break // it is to be asked again later
		}
		select {
		case <-run.done:
			// The call may have been the last of an instance that had this
			// one's place.
			waiting = run.id != i.ID
		case <-wait.C:
			waiting = false
		case <-ctx.Done():
			return extension.WaitPlan{}, ctx.Err()
		}
	}
	// Whoever isn't answered now is told by an Event, and which it is is decided
	// in one transaction with the instance's own record, so never both.
	err = d.coord.Transact(ctx, guard(), func(tx storage.Tx) (err error) {
		i, err = runtime.AwaitInstanceInTx(tx, i.Key, i.ID, runtime.InstanceAsker{Work: a.WorkID, Execution: a.ExecutionID, Access: access.Name})
		return err
	})
	answer := instanceAnswer{State: string(i.State), Resource: grant.Name, Access: access.Name, Name: in.Name}
	switch {
	case errors.Is(err, storage.ErrNotFound):
		problem := "it couldn't be made; ask again to have it tried again"
		if run != nil && run.problem != "" {
			problem = run.problem
		}
		return extension.WaitPlan{}, &extension.OperationError{Code: "not_made", Message: problem}
	case err != nil:
		return extension.WaitPlan{}, err
	case i.State == runtime.InstanceMaking:
		answer.Next = "It is still being made. Carry on with what doesn't need it. You are told with " + domain.TypeResourceSettled + " when it is ready or couldn't be made."
		if i.Tries > 0 {
			answer.Next = "It isn't known yet whether it was made, and nothing else is until that is. Carry on with what doesn't need it. You are told with " + domain.TypeResourceSettled + " once it is known."
		}
	case i.State == runtime.InstanceReady:
		reach, err := d.reachInstance(ctx, provider, i, access.Name)
		if err != nil {
			return extension.WaitPlan{}, err
		}
		answer.Handle, answer.Secrets, answer.Note = reach.Handle, reach.Secrets, reach.Note
	default:
		return extension.WaitPlan{}, &extension.OperationError{Code: "being_removed", Message: "it is being removed; ask again in a minute"}
	}
	out, err := json.Marshal(answer)
	return extension.WaitPlan{Answered: true, Output: domain.Payload{Schema: acquireSchema, Data: out}}, err
}

// reachInstance asks the provider how the run reaches an instance. One that is no
// longer there was lost: its record goes once the provider has confirmed that
// nothing is left, and only then can another be made.
func (d *daemon) reachInstance(ctx context.Context, p extension.InstanceProvider, i runtime.Instance, access string) (extension.InstanceReach, error) {
	ctx, cancel := context.WithTimeout(ctx, reachTimeout)
	defer cancel()
	reach, err := p.ReachInstance(ctx, d.instanceRequest(i), access)
	if err == nil {
		err = extension.CheckInstanceReach(reach)
	}
	var refused *extension.OperationError
	switch {
	case err == nil:
		return reach, nil
	case errors.Is(err, extension.ErrResourceNotFound):
		d.releaseInstance(ctx, i, false, "lost")
		return reach, &extension.OperationError{Code: "lost", Message: "it is gone, and what was in it with it. Ask again in a moment to have a new one made"}
	case errors.As(err, &refused):
		return reach, refused
	}
	d.log.Warn("couldn't find out how a resource is reached", "provider", i.Provider, "instance", i.ID, "work", i.By.WorkID, "error", err.Error())
	return reach, &extension.OperationError{Code: "unreachable", Message: "it was made, but what makes it couldn't say how to reach it; ask again"}
}

func (d *daemon) instanceRequest(i runtime.Instance) extension.InstanceRequest {
	return extension.InstanceRequest{ID: i.ID, Kind: i.Kind, Ref: i.Ref, Owner: i.By, Config: domain.Payload{Schema: ResourceConfigSchema, Data: slices.Clone(i.Config)}, HostEnv: resourceEnv(i.PassEnv, os.LookupEnv)}
}

// errNoProvider: nothing that is running makes instances under that name.
var errNoProvider = errors.New("its provider isn't running, or no longer makes this")

func (d *daemon) instanceProvider(name string) (extension.InstanceProvider, error) {
	p, ok := d.resources.providers.all()[name].(extension.InstanceProvider)
	if !ok || len(p.Accesses()) == 0 {
		return nil, errNoProvider
	}
	return p, nil
}

// startInstance does what the instance's record says is due, in the background,
// and returns the call under way for it, nil when there is none.
func (d *daemon) startInstance(i runtime.Instance) *instanceRun {
	s := &d.instances
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[i.Key]; run != nil {
		return run
	}
	//duty:resource_instances
	if i.State != runtime.InstanceMaking && i.State != runtime.InstanceRemoving || i.Due.After(d.now()) || d.ctx.Err() != nil {
		return nil
	}
	if s.runs == nil {
		s.runs, s.slots = map[string]*instanceRun{}, make(chan struct{}, instanceCalls)
	}
	run := &instanceRun{id: i.ID, done: make(chan struct{})}
	s.runs[i.Key] = run
	d.goSafe("instance", func() {
		defer func() {
			s.mu.Lock()
			delete(s.runs, i.Key)
			s.mu.Unlock()
			close(run.done)
			d.poke()
		}()
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
		case <-d.ctx.Done():
			return
		}
		run.problem = d.settleInstance(i.Key, i.ID)
	})
	return run
}

// settleInstance makes or removes an instance, as its record says now, and
// records how that went. It returns why its provider refused, if it did.
//
// A daemon killed anywhere in here leaves the record as it was, and the next one
// asks the provider again under the same ID.
func (d *daemon) settleInstance(key, id string) (problem string) {
	var i runtime.Instance
	if err := storage.View(d.ctx, d.coord, d.now(), func(tx storage.Tx) (err error) {
		i, err = runtime.InstanceInTx(tx, key, id)
		return err
	}); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(d.ctx, instanceTimeout)
	defer cancel()
	began := d.now()
	provider, err := d.instanceProvider(i.Provider)
	var made extension.Instance
	if err == nil && i.State == runtime.InstanceMaking {
		if made, err = provider.MakeInstance(ctx, d.instanceRequest(i)); err == nil {
			if e := extension.CheckInstance(made); e != nil {
				d.log.Warn("ignored the name a provider gave what it made", "provider", i.Provider, "instance", i.ID, "error", e.Error())
				made = extension.Instance{}
			}
		}
	} else if err == nil && i.State == runtime.InstanceRemoving {
		err = provider.RemoveInstance(ctx, d.instanceRequest(i))
	} else if err == nil {
		return ""
	}
	if err != nil && d.ctx.Err() != nil {
		return "" // the daemon is stopping, which says nothing of the instance
	}
	took := d.now().Sub(began)
	why := ""
	if err != nil {
		why = clipText(instanceProblem(err), extension.MaxResourceProblem)
	}
	var after runtime.Instance
	record, stop := context.WithTimeout(context.WithoutCancel(d.ctx), 30*time.Second)
	defer stop()
	removing := i.State == runtime.InstanceRemoving
	refused := !removing && extension.InstanceRefused(err)
	if e := d.coord.Transact(record, storage.Guard{Now: d.now()}, func(tx storage.Tx) (e error) {
		if removing {
			after, e = runtime.RemovedInstanceInTx(tx, d.now(), key, id, why)
		} else {
			after, e = runtime.SettleInstanceInTx(tx, d.now(), key, id, runtime.InstanceOutcome{Made: err == nil, Refused: refused, Ref: made.Ref, Problem: why})
		}
		return e
	}); e != nil {
		d.log.Error("couldn't record how a call for an instance went; it is asked again", "provider", i.Provider, "instance", i.ID, "error", e.Error())
		return ""
	}
	name, result, since := "resource.settled", "made", i.AskedAt
	switch {
	case removing && err == nil:
		name, result, since = "resource.removed", "removed", i.MadeAt
	case removing:
		name, result, since = "resource.removed", "failed", i.MadeAt
	case refused:
		result, problem = "failed", why
	case err != nil:
		result = "unknown"
	}
	attrs := map[string]string{"resource.provider": i.Provider, "resource.name": i.Grant, "resource.instance": i.ID, "resource.result": result, "resource.provider_ms": strconv.FormatInt(took.Milliseconds(), 10)}
	if !since.IsZero() {
		attrs["duration_ms"] = strconv.FormatInt(d.now().Sub(since).Milliseconds(), 10)
	}
	if err != nil {
		attrs["resource.code"] = instanceCode(err)
		d.log.Warn("a call for an instance didn't succeed", "provider", i.Provider, "instance", i.ID, "work", i.By.WorkID, "state", string(i.State), "result", result, "code", attrs["resource.code"], "tries", after.Tries, "error", err.Error())
	}
	d.observeResource(record, observability.Record{Name: name, Attributes: attrs, Correlation: observability.Correlation{ScopeID: i.By.ScopeID, WorkID: i.By.WorkID, ExecutionID: i.By.ExecutionID}})
	return problem
}

// instanceCode is a fixed code for how a call to a provider failed: the
// provider's own when it refused.
func instanceCode(err error) string {
	var refused *extension.OperationError
	switch {
	case errors.As(err, &refused):
		return refused.Code
	case errors.Is(err, errNoProvider):
		return "provider_unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed_out"
	}
	if code := protocol.ErrorCode(err); code != "" {
		return code
	}
	return "provider_failed"
}

// instanceProblem is what a provider said went wrong, in one line.
func instanceProblem(err error) string {
	var refused *extension.OperationError
	if errors.As(err, &refused) {
		return refused.Message
	}
	if line := providerReason(err); line != "" {
		return line
	}
	if code := protocol.ErrorCode(err); code != "" {
		return "its provider failed (" + code + ")"
	}
	return "its provider failed"
}

// releaseInstance has an instance removed, or kept for a while when what it
// belongs to failed. why is what the records say of it.
func (d *daemon) releaseInstance(ctx context.Context, i runtime.Instance, failed bool, why string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var after runtime.Instance
	if err := d.coord.Transact(ctx, storage.Guard{Now: d.now()}, func(tx storage.Tx) (err error) {
		after, err = runtime.ReleaseInstanceInTx(tx, d.now(), i.Key, i.ID, failed)
		return err
	}); err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			d.log.Warn("couldn't release an instance; it is tried again", "instance", i.ID, "error", err.Error())
		}
		return
	}
	if after.State == runtime.InstanceRetained {
		why = "retained"
	}
	d.observeResource(ctx, observability.Record{Name: "resource.released", Attributes: map[string]string{"resource.provider": i.Provider, "resource.name": i.Grant, "resource.instance": i.ID, "resource.result": why},
		Correlation: observability.Correlation{ScopeID: i.By.ScopeID, WorkID: i.By.WorkID, ExecutionID: i.By.ExecutionID}})
	d.startInstance(after)
}

// reconcileInstances goes on with every instance that is due: one a stopped
// daemon left half made, one whose outcome isn't known, one whose owner has
// ended. It runs in the background, once per interval and when a run ends, and
// never in a dry run, whose state may be a copy of a daemon's that has them.
func (d *daemon) reconcileInstances() {
	if d.o.DryRun {
		return
	}
	s := &d.instances
	s.mu.Lock()
	now := d.now()
	//duty:resource_instances
	if due := s.due.Swap(false); !due && now.Sub(s.last) < d.o.ResourceInterval || !s.busy.CompareAndSwap(false, true) {
		if due {
			s.due.Store(true)
		}
		s.mu.Unlock()
		return
	}
	s.last = now
	s.mu.Unlock()
	d.goSafe("instances", func() {
		defer s.busy.Store(false)
		var all []runtime.Instance
		ended, failed := map[string]bool{}, map[string]bool{}
		if err := storage.View(d.ctx, d.coord, now, func(tx storage.Tx) (err error) {
			if all, err = runtime.InstancesInTx(tx); err != nil {
				return err
			}
			for _, i := range all {
				if i.State == runtime.InstanceMaking || i.State == runtime.InstanceReady {
					if ended[i.Key], failed[i.Key], err = runtime.InstanceEndedInTx(tx, i); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			if d.ctx.Err() == nil {
				d.report("instances", "", errorCode(err))
			}
			return
		}
		d.clear("instances", "")
		s.mu.Lock()
		s.seen = all
		busy := map[string]bool{}
		for key := range s.runs {
			busy[key] = true
		}
		s.mu.Unlock()
		for _, i := range all {
			switch {
			case busy[i.Key]:
				// Its call is under way, and is settled first.
			case ended[i.Key]:
				d.releaseInstance(d.ctx, i, failed[i.Key], "ended")
			//duty:resource_instances
			case i.State == runtime.InstanceRetained && !i.Due.After(now):
				d.releaseInstance(d.ctx, i, false, "expired")
			default:
				d.startInstance(i)
			}
		}
	})
}

// counts is how many instances there were at the last pass, by provider and
// state. One whose outcome isn't known counts as unknown, not as being made.
func (s *instanceState) counts() map[[2]string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[[2]string]int64{}
	for _, i := range s.seen {
		state := string(i.State)
		if i.State == runtime.InstanceMaking && i.Tries > 0 {
			state = "unknown"
		}
		out[[2]string{i.Provider, state}]++
	}
	return out
}

// check adds to doctor's resource check the instances that need a person: one
// that can't be removed, and one that may or may not have been made.
func (s *instanceState) check(check *runtime.Check) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.seen) == 0 {
		return
	}
	check.Detail += fmt.Sprintf("; %d resource(s) made for runs", len(s.seen))
	for _, i := range s.seen {
		code := "outcome_unknown"
		switch {
		case i.State == runtime.InstanceRetained:
			check.Items = append(check.Items, "retained "+describeInstance(i)+" until "+i.Due.Format(time.RFC3339))
			if check.Status == runtime.CheckOK {
				check.Status, check.Code = runtime.CheckInfo, "retained"
			}
			continue
		case i.Tries < instanceStuck:
			continue
		case i.State == runtime.InstanceRemoving:
			code = "cleanup_failed"
		}
		check.Status, check.Code = runtime.CheckWarn, code
		check.Items = append(check.Items, code+" "+describeInstance(i)+": "+i.Problem)
	}
}

// describeInstance names an instance so that a person can find it, here and in
// the outside system.
func describeInstance(i runtime.Instance) string {
	out := i.Provider + " " + i.Kind + " " + i.ID
	if i.Ref != "" {
		out += " (" + i.Ref + ")"
	}
	return out + " of work " + string(i.By.WorkID)
}
