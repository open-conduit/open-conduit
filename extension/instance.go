package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
)

// A binding's resource (ResourceProvider) is a workspace: it changes what a run
// is started with, so it is made as a run starts. Anything a run can reach where
// it already is, through its toolbelt or at an address its isolation allows, can
// be made while it keeps going: a branch of a database, a browser session. Those
// are instances (B12), granted by a binding's resources and served by an
// InstanceProvider.

// Who an instance belongs to (ResourceGrant.BelongsTo): who shares it, and
// whose end releases it.
const (
	// BelongsToExecution is one attempt.
	BelongsToExecution = "execution"
	// BelongsToWork is the Work, and so each of its attempts. It is the default.
	BelongsToWork = "work"
	// BelongsToFamily is the Work that asked first and the child Work asked for
	// beneath it, each of which needs the same grant to share it.
	BelongsToFamily = "work_and_children"
)

// ResourceAccess is one way of reaching what a provider makes, as the provider
// declares it. Kind names the kind of instance it needs: accesses that name the
// same kind share an instance, and others never do.
type ResourceAccess struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Summary says in one line what a run can do with it, for an agent.
	Summary string `json:"summary,omitempty"`
}

// ResourceGrant is a resource a binding grants its runs under a name, with the
// accesses it lists and no others. The host makes an instance of it only when a
// run asks (AcquireResource). Config is the provider's, as the operator wrote it.
type ResourceGrant struct {
	Name     string           `json:"name"`
	Provider string           `json:"provider"`
	Config   json.RawMessage  `json:"config,omitempty"`
	Access   []ResourceAccess `json:"access"`
	// BelongsTo is one of the BelongsTo constants.
	BelongsTo string `json:"belongs_to"`
	// Limit is how many instances of each kind there may be at once, each with
	// a name of its own.
	Limit int `json:"limit"`
}

// InstanceProvider is implemented by a ResourceProvider that makes instances. A
// provider that makes no workspace embeds InstancesOnly.
//
// The host gives each instance an ID, and records it before it calls the
// provider. That ID is all a later call can count on: the daemon may have been
// killed after the outside system made something and before the provider had
// answered. So a provider passes the ID to the outside system, as an idempotency
// key or as a name or tag it can look up, and keeps to this:
//
//   - MakeInstance with an ID that was made before answers with that instance,
//     and never makes a second.
//   - An OperationError, with a code of the provider's own, says that nothing
//     exists under the ID and nothing will (InstanceRefused). A call that may
//     still be under way is no reason for one. Its message is what the agent is
//     told, and only after one is an instance given a new ID.
//   - Any other error says that the provider can't tell. The host makes nothing
//     else, and calls again later with the same ID.
//   - RemoveInstance is done only once nothing is left under the ID, whether or
//     not it was ever made. The host repeats it until then.
//
// An outside system that can neither take a key nor be searched for one can't be
// offered as an instance.
type InstanceProvider interface {
	// Accesses are the ways of reaching what it makes.
	Accesses() []ResourceAccess
	// MakeInstance makes the instance, or finds the one made under its ID.
	MakeInstance(context.Context, InstanceRequest) (Instance, error)
	// ReachInstance says how a run reaches an instance that was made, by one of
	// its accesses. It is asked each time a run is told, so that nothing secret
	// is kept. An instance that is no longer there is ErrResourceNotFound.
	ReachInstance(context.Context, InstanceRequest, string) (InstanceReach, error)
	// RemoveInstance removes the instance and all it holds.
	RemoveInstance(context.Context, InstanceRequest) error
}

// InstanceRequest is the trusted request an InstanceProvider receives. Owner is
// the run whose ask had the instance made, whoever it belongs to now. Config is
// the grant's, as it was then, and HostEnv is as an acquisition has it
// (ResourceAcquisition.HostEnv). Ref is the provider's own name for the
// instance, "" until the host has heard it. ID is at most 32 lower-case letters,
// digits and dashes, so that it can be a name or tag in most outside systems.
type InstanceRequest struct {
	ID      string
	Kind    string
	Ref     string
	Owner   ResourceOwner
	Config  domain.Payload
	HostEnv map[string]string
}

// Instance is one that was made. Ref is the provider's own name for it, for a
// person to find it by in the outside system, and never holds a secret.
type Instance struct {
	Ref string
}

// InstanceReach is how a run reaches an instance. Handle is what the agent needs
// that isn't secret (a host, a database's name), and Secrets what is: the host
// scrubs those from what the run publishes, and stores neither. Note says in
// Markdown what the agent has to know to use them, if anything.
type InstanceReach struct {
	Handle  map[string]string
	Secrets map[string]string
	Note    string
}

// Bounds on what an InstanceProvider answers with, in bytes.
const (
	MaxInstanceRef   = 256
	MaxInstanceReach = 16 << 10
)

// InstanceRefused reports whether an InstanceProvider's error says that nothing
// exists under the ID it was given. Of any other error the host knows only that
// something may.
func InstanceRefused(err error) bool {
	var refused *OperationError
	return errors.As(err, &refused)
}

// CheckInstance reports whether i can be MakeInstance's answer.
func CheckInstance(i Instance) error {
	if len(i.Ref) > MaxInstanceRef || !utf8.ValidString(i.Ref) || strings.ContainsFunc(i.Ref, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return fmt.Errorf("%w: an instance's ref is at most %d bytes of printable text on one line", ErrInvalid, MaxInstanceRef)
	}
	return nil
}

// CheckInstanceReach reports whether r can be ReachInstance's answer.
func CheckInstanceReach(r InstanceReach) error {
	size := len(r.Note)
	for _, m := range []map[string]string{r.Handle, r.Secrets} {
		for k, v := range m {
			if k == "" {
				return fmt.Errorf("%w: a handle's field has no name", ErrInvalid)
			}
			size += len(k) + len(v)
		}
	}
	if size > MaxInstanceReach {
		return fmt.Errorf("%w: a handle is at most %d bytes", ErrInvalid, MaxInstanceReach)
	}
	return nil
}

// SettledNote tells an agent, in Markdown, how a resource it asked for went, from
// the domain.TypeResourceSettled Event that says so. It is empty for any other.
func SettledNote(e domain.Event) string {
	var s domain.ResourceSettled
	if e.Type != domain.TypeResourceSettled || json.Unmarshal(e.Data.Data, &s) != nil || s.Resource == "" {
		return ""
	}
	what := "`" + s.Resource + "`"
	if s.Name != "" {
		what += ", the one you named `" + s.Name + "`,"
	}
	switch s.State {
	case domain.ResourceReady:
		return "### Your resource " + what + " is ready\n\nCall `" + AcquireResource + "` again as you did, for `" + s.Access + "`, to be told how to reach it."
	case domain.ResourceFailed:
		return "### Your resource " + what + " couldn't be made\n\n" + s.Problem + "\n\nCarry on without it if you can, or call `" + AcquireResource + "` to have it tried again."
	}
	return "### It isn't known yet whether your resource " + what + " was made\n\nNothing else is made until that is known, and it is still being looked into. Carry on without it if you can. You are told once it is known."
}

var accessName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

// CheckAccesses reports whether a provider can declare accesses: at least one,
// each with a name of its own and the kind of instance it needs.
func CheckAccesses(accesses []ResourceAccess) error {
	if len(accesses) == 0 || len(accesses) > 32 {
		return fmt.Errorf("%w: a provider of instances declares 1 to 32 accesses", ErrInvalid)
	}
	seen := map[string]bool{}
	for _, a := range accesses {
		switch {
		case !accessName.MatchString(a.Name) || seen[a.Name]:
			return fmt.Errorf("%w: access %q needs a name of its own, of lower-case letters, digits, - and _", ErrInvalid, a.Name)
		case !accessName.MatchString(a.Kind):
			return fmt.Errorf("%w: access %q needs the kind of instance it uses", ErrInvalid, a.Name)
		case len(a.Summary) > MaxSummary || strings.ContainsAny(a.Summary, "\r\n"):
			return fmt.Errorf("%w: access %q needs a summary of one line of at most %d bytes", ErrInvalid, a.Name, MaxSummary)
		}
		seen[a.Name] = true
	}
	return nil
}

// FindAccess is the access of that name, ok false when there is none.
func FindAccess(accesses []ResourceAccess, name string) (access ResourceAccess, ok bool) {
	i := slices.IndexFunc(accesses, func(a ResourceAccess) bool { return a.Name == name })
	if i < 0 {
		return ResourceAccess{}, false
	}
	return accesses[i], true
}

// InstanceName reports whether name can be an instance's: one a run gives to ask
// for a second of a kind.
func InstanceName(name string) bool { return accessName.MatchString(name) }

// InstancesOnly is embedded by an InstanceProvider that makes no workspace.
type InstancesOnly struct{}

func (InstancesOnly) Acquire(context.Context, ResourceAcquisition) (Resource, error) {
	return Resource{}, fmt.Errorf("%w: this provider makes no workspace", ErrUnsupported)
}
func (InstancesOnly) Lookup(context.Context, ResourceOwner, string) (Resource, error) {
	return Resource{}, ErrResourceNotFound
}
func (InstancesOnly) Reconcile(context.Context, ResourceStatusFunc) (ResourceReport, error) {
	return ResourceReport{}, nil
}
