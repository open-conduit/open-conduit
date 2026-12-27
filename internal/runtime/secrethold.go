package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Secret holds (#1823). A launch whose binding needs a secret that nothing is
// stored for has run nothing, and nothing is wrong that trying again would
// show: somebody has yet to store it, as on a new setup. So the claim is given
// back, as for a container provider with no room (capacity.go): the inputs go
// back on the queue, the budget charge is refunded, the retry count is left
// alone, a parked attempt is parked again, and the Work is held with a hold of
// kind "secret", recorded by a core.secret.held Event.
//
// Only a secret that isn't there does this (MissingSecretError, which the
// host's resolver decides). One that is refused, or whose store didn't answer,
// fails the attempt as any launch may.
//
// The hold has no end of its own and so no Timer, and it keeps no daemon
// awake. It ends, with a core.secret.released Event, once everything the
// Work's next start needs resolves. RecheckLimits looks: at once when the host
// knows a secret changed, as a config is applied and as a daemon starts, and
// every recheckEvery for a value put there some other way. An operator's
// release tries the Work whatever is stored, and moving it to another binding
// (Control.Rebind) ends the hold as well.
//
// The hold and its Events name the secret as the config does, never its
// reference or a value.

const (
	// HoldKindSecret marks a hold placed because a secret the Work's binding
	// needs isn't stored.
	HoldKindSecret = "secret"

	// secretLaunchState is the LaunchState of a fresh attempt ended because a
	// secret wasn't stored. client.Run.NoSecret reads it.
	secretLaunchState = "no_secret"
)

// ErrSecretHeld is a launch refused because a secret its binding needs isn't
// stored: the claim was returned and the Work is held. It matches ErrWorkHeld.
var ErrSecretHeld = fmt.Errorf("%w: a secret it needs isn't stored", ErrWorkHeld)

// MissingSecretError is SchedulerOptions.Secrets' answer when nothing is stored
// for one of the attempt's secrets: Name, as the config names it.
type MissingSecretError struct{ Name string }

func (e *MissingSecretError) Error() string { return "the secret " + e.Name + " isn't stored" }

// SecretHold is what a secret hold waits for: the secret, by its config name.
type SecretHold struct {
	Name string `json:"name"`
}

// SecretNotice is the data of a core.secret.* Event (schema core.secret.v1).
type SecretNotice struct {
	Reason    string    `json:"reason"`
	Execution domain.ID `json:"execution,omitempty"`
	Secret    string    `json:"secret"`
}

func secretEventInTx(tx storage.Tx, now time.Time, w domain.Work, typ string, n SecretNotice) (domain.ID, error) {
	data, err := json.Marshal(n)
	if err != nil {
		return "", err
	}
	// As limitEventInTx, told apart by the Work's revision.
	delivery := strings.TrimPrefix(typ, "core.secret.") + "/" + identity(string(w.ID), now.UTC().Format(time.RFC3339Nano), string(n.Execution), fmt.Sprint(w.Revision))
	e := domain.Event{ID: domain.ID("secret-" + delivery), Type: typ, Source: "core.secret", DeliveryID: delivery, WorkID: w.ID, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: "core.secret.v1", Data: data}}
	accepted, _, err := AcceptInTx(tx, w.ScopeID, e)
	if err != nil {
		return "", err
	}
	return accepted.Event.ID, tx.MarkRouted(accepted.Event.ID, "", "control")
}

// placeSecretHoldInTx holds w until the secret name is stored, in place of any
// secret hold it has. execution is the attempt whose launch needed it, "" when
// a recheck found it.
func placeSecretHoldInTx(tx storage.Tx, now time.Time, w domain.Work, execution domain.ID, name string) error {
	reason := "Waiting for the secret `" + name + "` to be stored."
	event, err := secretEventInTx(tx, now, w, domain.EventSecretHeld, SecretNotice{Reason: reason, Execution: execution, Secret: name})
	if err != nil {
		return err
	}
	if err = putJSON(tx, holdNamespace, identity(string(w.ID)), Hold{EventID: event, Reason: reason, At: now.UTC(), Kind: HoldKindSecret, Secret: &SecretHold{Name: name}}); err != nil {
		return err
	}
	// Advance the revision, as an operator hold does, so views see it.
	current, err := tx.Work(w.ID)
	if err != nil {
		return err
	}
	return tx.PutWork(current, current.Revision)
}

// endSecretHoldInTx ends w's secret hold, and says why in its history.
func endSecretHoldInTx(tx storage.Tx, now time.Time, w domain.Work, h Hold, reason string) error {
	if err := tx.Delete(holdNamespace, identity(string(w.ID))); err != nil {
		return err
	}
	n := SecretNotice{Reason: reason}
	if h.Secret != nil {
		n.Secret = h.Secret.Name
	}
	if _, err := secretEventInTx(tx, now, w, domain.EventSecretReleased, n); err != nil {
		return err
	}
	current, err := tx.Work(w.ID)
	if err != nil || current.State.Terminal() {
		return err
	}
	return tx.PutWork(current, current.Revision)
}

// holdForSecret returns the claim of an attempt whose launch needs a secret
// that isn't stored, and holds its Work until it is. It is fenced by the
// attempt's lease.
func (s *Scheduler) holdForSecret(ctx context.Context, ref domain.LeaseRef, name string) error {
	err := s.transact(ctx, &ref, func(tx storage.Tx) error {
		now := s.now()
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		state, err := attemptState(tx, x.ID)
		if err != nil {
			return err
		}
		w, err := s.returnClaimInTx(tx, now, x, state, secretLaunchState, "held for a secret")
		if err != nil {
			return err
		}
		// Work let go to try whether a service answers won't find out now.
		if err = endOutageTryInTx(tx, now, w.ID); err != nil {
			return err
		}
		// A hold someone else placed meanwhile stands: it says when the
		// Work may start, and that start needs the secret too.
		if _, held, err := HoldInTx(tx, w.ID); err != nil || held {
			return err
		}
		return placeSecretHoldInTx(tx, now, w, x.ID, name)
	})
	if err == nil {
		s.watchLimits()
	}
	return err
}

// secretLook is what one pass of RecheckLimits found for each binding's
// secrets, so Work waiting on the same ones asks their stores once.
type secretLook map[string]error

// recheckSecret ends the secret hold of work once what its next start (state)
// needs resolves, and reports whether it did. A hold whose secret is there now
// while another is missing goes on for that one. Any other failure leaves the
// hold as it is: it doesn't say the secret is there, and a provider may not
// have started yet just after a restart.
func (s *Scheduler) recheckSecret(ctx context.Context, work domain.ID, hold Hold, state AttemptState, seen secretLook) (ended bool, err error) {
	var found error
	if s.options.Secrets != nil {
		key := identity(append([]string{string(state.ScopeID), state.Binding.Name, state.Generation}, state.Grants...)...)
		asked := false
		if found, asked = seen[key]; !asked {
			_, found = s.options.Secrets(ctx, state)
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			seen[key] = found
		}
	}
	var missing *MissingSecretError
	if errors.As(found, &missing) && hold.Secret != nil && hold.Secret.Name == missing.Name || found != nil && missing == nil {
		return false, nil
	}
	err = s.transact(ctx, nil, func(tx storage.Tx) error {
		ended = false
		h, held, err := HoldInTx(tx, work)
		if err != nil || !held || h.EventID != hold.EventID {
			return err
		}
		w, err := tx.Work(work)
		if err != nil || w.State.Terminal() {
			return err
		}
		if missing != nil {
			return placeSecretHoldInTx(tx, s.now(), w, "", missing.Name)
		}
		ended = true
		return endSecretHoldInTx(tx, s.now(), w, h, "Every secret it needs is stored now.")
	})
	return ended && err == nil, err
}
