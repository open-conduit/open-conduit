package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Something a run asked to have made while it keeps going (B12): one record for
// each instance, from before its provider is first asked for it until the
// provider has confirmed that nothing is left of it. The record's ID is what the
// provider knows it by, and it is replaced only once nothing exists under it, so
// a crash at any point leaves one instance or none.

// instanceNamespace keeps the instances, by instanceKey.
const instanceNamespace = "core.instance"

// InstanceState is where an instance is in its life.
type InstanceState string

const (
	// InstanceMaking: its provider has been, or is about to be, asked for it,
	// and how that went isn't known. It may exist.
	InstanceMaking InstanceState = "making"
	// InstanceReady: it was made.
	InstanceReady InstanceState = "ready"
	// InstanceRetained: its owner failed, and it is kept until Due for a person
	// to look at.
	InstanceRetained InstanceState = "retained"
	// InstanceRemoving: its provider is to remove it.
	InstanceRemoving InstanceState = "removing"
)

// Instance is the record of one.
type Instance struct {
	Key string
	// ID is the host's name for it, the same on every call to its provider.
	ID string
	// Provider and the rest of the grant are as they were when it was first
	// asked for, so it can be removed whatever the config says by then.
	Provider     string
	Config       json.RawMessage `json:",omitempty"`
	PassEnv      []string        `json:",omitempty"`
	Grant        string
	Kind         string
	Name         string `json:",omitempty"`
	BelongsTo    string
	RetainFailed time.Duration `json:",omitempty"`
	// Owner is the execution or Work it belongs to, by BelongsTo, and By the run
	// whose ask had it made.
	Owner domain.ID
	By    extension.ResourceOwner
	State InstanceState
	// Ref is its provider's own name for it, once that is known.
	Ref     string    `json:",omitempty"`
	AskedAt time.Time `json:",omitzero"`
	MadeAt  time.Time `json:",omitzero"`
	// Due is when to go on with it: to ask its provider again after Tries
	// calls that settled nothing, or to end its retention. Problem is what the
	// last of those calls said.
	Due     time.Time `json:",omitzero"`
	Tries   int       `json:",omitempty"`
	Problem string    `json:",omitempty"`
	// Asking are the runs to tell how it went, and Told that they have heard
	// that it isn't known yet.
	Asking []InstanceAsker `json:",omitempty"`
	Told   bool            `json:",omitempty"`
}

// InstanceAsker is a run that stopped waiting for an instance before it was
// ready, and the access it asked for.
type InstanceAsker struct {
	Work, Execution domain.ID
	Access          string
}

// InstanceAsk is a run's ask for an instance of one of its grants.
type InstanceAsk struct {
	By           extension.ResourceOwner
	Grant        extension.ResourceGrant
	PassEnv      []string
	RetainFailed time.Duration
	Kind, Name   string
}

// InstanceAsked is how an ask found the instance.
type InstanceAsked string

const (
	InstanceNew      InstanceAsked = "new"      // there was none, and it is to be made
	InstanceExisting InstanceAsked = "existing" // it was made earlier
	InstanceJoined   InstanceAsked = "joined"   // it was already being made
)

// maxFamily bounds how far up an ask looks for a Work that shares.
const maxFamily = 32

// owned is the prefix of the keys of the instances of ask's kind that belong to
// owner: what a grant's limit counts.
func (ask InstanceAsk) owned(owner domain.ID) string {
	of := resourceIdentity(extension.BindingResource{Provider: ask.Grant.Provider, Config: ask.Grant.Config})
	return identity(of, ask.Kind, ask.Grant.BelongsTo, string(owner)) + "/"
}

// AskInstanceInTx finds the instance a run asks for, or records it, under id,
// before anything is asked of its provider. Asks for one instance always find
// the same record. One that a Work shares with the Work beneath it is looked for
// up the chain of Work that asked for this one, and otherwise is this Work's.
func AskInstanceInTx(tx storage.Tx, now time.Time, ask InstanceAsk, id string) (Instance, InstanceAsked, error) {
	owner := ask.By.WorkID
	if ask.Grant.BelongsTo == extension.BelongsToExecution {
		owner = ask.By.ExecutionID
	}
	for at, depth := owner, 0; at != "" && depth < maxFamily; depth++ {
		i, err := instanceInTx(tx, ask.owned(at)+ask.Name)
		if err == nil {
			switch i.State {
			case InstanceReady:
				return i, InstanceExisting, nil
			case InstanceMaking:
				return i, InstanceJoined, nil
			}
			return Instance{}, "", &extension.OperationError{Code: "being_removed", Message: "what was made for this before is still being removed; ask again in a minute"}
		}
		if !errors.Is(err, storage.ErrNotFound) {
			return Instance{}, "", err
		}
		if ask.Grant.BelongsTo != extension.BelongsToFamily {
			break
		}
		w, err := tx.Work(at)
		if err != nil {
			return Instance{}, "", err
		}
		at = w.ParentID
	}
	rows, err := tx.List(instanceNamespace, ask.owned(owner))
	if err != nil {
		return Instance{}, "", err
	}
	if len(rows) >= max(ask.Grant.Limit, 1) {
		return Instance{}, "", &extension.OperationError{Code: "limit_reached", Message: fmt.Sprintf("you may have %d of these at once, and have them already: %s", max(ask.Grant.Limit, 1), instanceNames(rows))}
	}
	i := Instance{Key: ask.owned(owner) + ask.Name, ID: id, Provider: ask.Grant.Provider, Config: ask.Grant.Config, PassEnv: ask.PassEnv, Grant: ask.Grant.Name,
		Kind: ask.Kind, Name: ask.Name, BelongsTo: ask.Grant.BelongsTo, RetainFailed: ask.RetainFailed, Owner: owner, By: ask.By, State: InstanceMaking, AskedAt: now.UTC(), Due: now.UTC()}
	return i, InstanceNew, putInstance(tx, i)
}

// instanceNames are the names of rows' instances, for the agent that has them.
func instanceNames(rows []storage.Entry) string {
	out := ""
	for _, row := range rows {
		var i Instance
		if json.Unmarshal(row.Value, &i) != nil {
			continue
		}
		if out != "" {
			out += ", "
		}
		if i.Name == "" {
			out += "the one without a name"
		} else {
			out += "`" + i.Name + "`"
		}
	}
	return out
}

func putInstance(tx storage.Tx, i Instance) error { return putJSON(tx, instanceNamespace, i.Key, i) }

func instanceInTx(tx storage.Tx, key string) (i Instance, err error) {
	err = getJSON(tx, instanceNamespace, key, &i)
	return i, err
}

// InstancesInTx is every instance recorded.
func InstancesInTx(tx storage.Tx) ([]Instance, error) {
	rows, err := tx.List(instanceNamespace, "")
	if err != nil {
		return nil, err
	}
	out := make([]Instance, 0, len(rows))
	for _, row := range rows {
		var i Instance
		if err = json.Unmarshal(row.Value, &i); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, nil
}

// InstanceInTx is the instance recorded under key while it still has that ID,
// and storage.ErrNotFound once it is gone.
func InstanceInTx(tx storage.Tx, key, id string) (Instance, error) {
	i, err := instanceInTx(tx, key)
	if err == nil && i.ID != id {
		return Instance{}, storage.ErrNotFound
	}
	return i, err
}

// AwaitInstanceInTx has a run told, by an Event, how an instance that is still
// being made went. It returns the instance as it is: one that is settled by now
// tells nobody.
func AwaitInstanceInTx(tx storage.Tx, key, id string, asker InstanceAsker) (Instance, error) {
	i, err := InstanceInTx(tx, key, id)
	if err != nil || i.State != InstanceMaking || slices.Contains(i.Asking, asker) {
		return i, err
	}
	w, err := tx.Work(asker.Work)
	if err != nil {
		return i, err
	}
	// Its lineage key is what the Event arrives on.
	if _, err = claimLineageInTx(tx, w); err != nil {
		return i, err
	}
	i.Asking = append(i.Asking, asker)
	return i, putInstance(tx, i)
}

// instanceTold is how long an instance's outcome may stay unknown before those
// that asked are told so.
const instanceTold = 5 * time.Minute

// instanceRetry is when to ask a provider again after tries calls that settled
// nothing.
func instanceRetry(tries int) time.Duration {
	return min(5*time.Second<<min(tries, 10), 10*time.Minute)
}

// InstanceOutcome is what a call to a provider to make an instance settled.
type InstanceOutcome struct {
	// Ref is the provider's name for it, when it was made. Refused says that
	// nothing exists under its ID, and with neither its outcome is unknown.
	Made, Refused bool
	Ref           string
	// Problem is why it wasn't made, for the agent when it was refused and for
	// the operator when it isn't known.
	Problem string
}

// SettleInstanceInTx records what a call to make the instance settled, and tells
// the runs that asked and no longer wait. An instance that was refused leaves no
// record, so the next ask starts afresh under a new ID. One whose outcome is
// unknown is asked for again later under its own.
func SettleInstanceInTx(tx storage.Tx, now time.Time, key, id string, got InstanceOutcome) (Instance, error) {
	i, err := InstanceInTx(tx, key, id)
	if err != nil {
		return i, err
	}
	switch {
	case got.Made:
		i.Ref, i.MadeAt, i.Tries, i.Problem = got.Ref, now.UTC(), 0, ""
		if i.State != InstanceMaking {
			return i, putInstance(tx, i)
		}
		if err = i.tellInTx(tx, now, domain.ResourceReady, ""); err != nil {
			return i, err
		}
		i.State, i.Asking, i.Told = InstanceReady, nil, false
		return i, putInstance(tx, i)
	case got.Refused:
		if err = i.tellInTx(tx, now, domain.ResourceFailed, got.Problem); err != nil {
			return i, err
		}
		return i, tx.Delete(instanceNamespace, key)
	}
	i.Due, i.Tries, i.Problem = now.Add(instanceRetry(i.Tries)).UTC(), i.Tries+1, got.Problem
	if !i.Told && now.Sub(i.AskedAt) >= instanceTold {
		if err = i.tellInTx(tx, now, domain.ResourceUnknown, "it isn't known whether it was made, so nothing else will be until that is; Open Conduit goes on trying to find out"); err != nil {
			return i, err
		}
		i.Told = len(i.Asking) > 0
	}
	return i, putInstance(tx, i)
}

// tellInTx tells each run that asked how it went: an Event on its Work's lineage
// key, which no route decides. It is a fact, recorded whatever the causal limits
// say, as a child's end is (childEndedInTx).
func (i Instance) tellInTx(tx storage.Tx, now time.Time, state domain.ResourceSettledState, problem string) error {
	for _, asker := range i.Asking {
		w, err := tx.Work(asker.Work)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if w.State.Terminal() {
			continue
		}
		x, err := tx.Execution(asker.Execution)
		if err != nil {
			return err
		}
		trigger, err := executionTriggerInTx(tx, x)
		if err != nil {
			return err
		}
		data, err := json.Marshal(domain.ResourceSettled{Resource: i.Grant, Access: asker.Access, Name: i.Name, State: state, Problem: problem})
		if err != nil {
			return err
		}
		key := domain.LineageKey(w.ID)
		delivery := "resource-settled/" + identity(i.ID, string(state), string(asker.Work), string(asker.Execution), asker.Access)
		if _, _, err = AcceptInTx(tx, w.ScopeID, domain.Event{ID: domain.ID(delivery), Type: domain.TypeResourceSettled, Source: domain.LineageSource, DeliveryID: delivery,
			CorrelationKey: &key, WorkID: w.ID, CausationID: trigger, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: domain.SchemaResourceSettled, Data: data}}); err != nil {
			return err
		}
	}
	return nil
}

// ReleaseInstanceInTx has an instance removed whose owner has ended, or that is
// gone. One whose owner failed is kept first for as long as its grant says.
func ReleaseInstanceInTx(tx storage.Tx, now time.Time, key, id string, failed bool) (Instance, error) {
	i, err := InstanceInTx(tx, key, id)
	if err != nil || i.State == InstanceRemoving {
		return i, err
	}
	if failed && i.State == InstanceReady && i.RetainFailed > 0 {
		i.State, i.Due = InstanceRetained, now.Add(i.RetainFailed).UTC()
		return i, putInstance(tx, i)
	}
	i.State, i.Due, i.Tries, i.Problem, i.Asking = InstanceRemoving, now.UTC(), 0, "", nil
	return i, putInstance(tx, i)
}

// RemovedInstanceInTx records how a call to remove an instance went: with no
// problem nothing is left of it, and its record goes. Otherwise it is asked
// again later.
func RemovedInstanceInTx(tx storage.Tx, now time.Time, key, id, problem string) (Instance, error) {
	i, err := InstanceInTx(tx, key, id)
	if err != nil {
		return i, err
	}
	if problem == "" {
		return i, tx.Delete(instanceNamespace, key)
	}
	i.Due, i.Tries, i.Problem = now.Add(instanceRetry(i.Tries)).UTC(), i.Tries+1, problem
	return i, putInstance(tx, i)
}

// InstanceEndedInTx reports whether what the instance belongs to has ended, with
// none of its processes left that could still use it, and whether it failed. It
// is asked of every instance on every pass, so it reads only that owner's own
// records, never every attempt there is.
func InstanceEndedInTx(tx storage.Tx, i Instance) (ended, failed bool, err error) {
	if i.BelongsTo == extension.BelongsToExecution {
		x, err := tx.Execution(i.Owner)
		if errors.Is(err, storage.ErrNotFound) {
			return true, false, nil
		}
		if err != nil {
			return false, false, err
		}
		if needs, err := needsExecutorInTx(tx, x); err != nil || needs {
			return false, false, err
		}
		return true, x.State == domain.ExecutionFailed || x.State == domain.ExecutionCancelled, nil
	}
	for next := []domain.ID{i.Owner}; len(next) > 0; next = next[1:] {
		w, err := tx.Work(next[0])
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return false, false, err
		}
		if err == nil {
			if !w.State.Terminal() {
				return false, false, nil
			}
			attempts, err := tx.ListExecutions(w.ID)
			if err != nil {
				return false, false, err
			}
			for _, x := range attempts {
				if needs, err := needsExecutorInTx(tx, x); err != nil || needs {
					return false, false, err
				}
			}
			failed = failed || w.ID == i.Owner && w.State != domain.WorkCompleted
		}
		if i.BelongsTo != extension.BelongsToFamily {
			break
		}
		children, err := tx.QueryWorks(storage.WorkQuery{ParentID: next[0]})
		if err != nil {
			return false, false, err
		}
		for _, c := range children {
			next = append(next, c.ID)
		}
	}
	return true, failed, nil
}
