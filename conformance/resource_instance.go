package conformance

import (
	"context"
	"errors"
	"fmt"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// ResourceInstanceFixture is a provider that makes instances
// (extension.InstanceProvider) to check, with a stand-in for the outside system
// it makes them in, which has nothing in it.
type ResourceInstanceFixture struct {
	Provider extension.InstanceProvider
	Config   domain.Payload
	// Made is how many instances the outside system has.
	Made func() (int, error)
	// LoseAnswer has the next one made there, and the answer that says so never
	// arrive, as when a connection drops or the host is killed.
	LoseAnswer func() error
	// Unreachable has the outside system answer nothing until restore is called.
	Unreachable func() (restore func(), err error)
	// Refuse has the outside system refuse to make any until restore is called.
	Refuse func() (restore func(), err error)
}

// CheckResourceInstances checks what a host relies on to make one instance or
// none, whatever goes wrong: a provider that is asked again for an ID never makes
// a second, says that nothing was made only when that is so, and removes whatever
// an ID left behind. It also checks that each access it declares reaches the
// instance of its kind.
func CheckResourceInstances(f ResourceInstanceFixture) error {
	ctx := context.Background()
	accesses := f.Provider.Accesses()
	if err := extension.CheckAccesses(accesses); err != nil {
		return err
	}
	request := func(id, kind string) extension.InstanceRequest {
		return extension.InstanceRequest{ID: "oc-conformance-" + id, Kind: kind, Config: f.Config,
			Owner: extension.ResourceOwner{ScopeID: "conformance-scope", WorkID: "conformance-instance", ExecutionID: "conformance-instance-1"}}
	}
	count := func(when string, want int) error {
		n, err := f.Made()
		if err == nil && n != want {
			err = fmt.Errorf("%s: the outside system has %d, want %d", when, n, want)
		}
		return err
	}
	refs := map[string]string{}
	have := 0
	for _, access := range accesses {
		r := request(access.Kind, access.Kind)
		if _, made := refs[access.Kind]; !made {
			have++
			for call := range 2 {
				i, err := f.Provider.MakeInstance(ctx, r)
				if err == nil {
					err = extension.CheckInstance(i)
				}
				if err != nil {
					return fmt.Errorf("making a %s: %w", access.Kind, err)
				}
				if call > 0 && i.Ref != refs[access.Kind] {
					return fmt.Errorf("asked again for one ID it answered %q, and %q before", i.Ref, refs[access.Kind])
				}
				refs[access.Kind] = i.Ref
				if err = count("an ID asked for "+fmt.Sprint(call+1)+" time(s)", have); err != nil {
					return err
				}
			}
		}
		r.Ref = refs[access.Kind]
		reach, err := f.Provider.ReachInstance(ctx, r, access.Name)
		if err == nil {
			err = extension.CheckInstanceReach(reach)
		}
		if err != nil {
			return fmt.Errorf("reaching a %s by %s: %w", access.Kind, access.Name, err)
		}
		if err = count("reaching one", have); err != nil {
			return err
		}
	}

	kind := accesses[0].Kind
	unknown := func(when string, r extension.InstanceRequest) error {
		_, err := f.Provider.MakeInstance(ctx, r)
		if err == nil {
			return fmt.Errorf("%s: it answered that one was made", when)
		}
		if extension.InstanceRefused(err) {
			return fmt.Errorf("%s: it answered that nothing was made, which it can't know: %w", when, err)
		}
		return nil
	}
	lost := request("lost", kind)
	if err := f.LoseAnswer(); err != nil {
		return err
	}
	if err := unknown("the answer was lost", lost); err != nil {
		return err
	}
	have++
	if err := count("the answer was lost", have); err != nil {
		return err
	}
	restore, err := f.Unreachable()
	if err != nil {
		return err
	}
	err = unknown("the outside system can't be reached", lost)
	removed := f.Provider.RemoveInstance(ctx, lost)
	restore()
	if err != nil {
		return err
	}
	if removed == nil {
		return errors.New("it answered that an instance was removed while the outside system couldn't be reached")
	}
	if _, err = f.Provider.MakeInstance(ctx, lost); err != nil {
		return fmt.Errorf("asking again after a lost answer: %w", err)
	}
	if err = count("asked again after a lost answer", have); err != nil {
		return err
	}

	if restore, err = f.Refuse(); err != nil {
		return err
	}
	_, err = f.Provider.MakeInstance(ctx, request("refused", kind))
	found, e := f.Provider.MakeInstance(ctx, lost)
	restore()
	if !extension.InstanceRefused(err) {
		return fmt.Errorf("a refusal has to be an extension.OperationError, so that the host knows that nothing was made: %v", err)
	}
	if e != nil {
		return fmt.Errorf("one that was made can't be had while the outside system refuses to make more (%q): %w", found.Ref, e)
	}
	if err = count("a refusal", have); err != nil {
		return err
	}

	// The host may have heard nothing of what it has removed, its name included.
	if err = f.LoseAnswer(); err != nil {
		return err
	}
	unheard := request("unheard", kind)
	if err = unknown("the answer was lost", unheard); err != nil {
		return err
	}
	for _, r := range []extension.InstanceRequest{unheard, unheard, lost, request("never", kind)} {
		if err = f.Provider.RemoveInstance(ctx, r); err != nil {
			return fmt.Errorf("removing %s: %w", r.ID, err)
		}
	}
	have--
	if err = count("two were removed, one of them twice", have); err != nil {
		return err
	}
	if _, err = f.Provider.ReachInstance(ctx, lost, accesses[0].Name); !errors.Is(err, extension.ErrResourceNotFound) {
		return fmt.Errorf("reaching one that is gone: %v, want extension.ErrResourceNotFound", err)
	}
	for kind := range refs {
		if err = f.Provider.RemoveInstance(ctx, request(kind, kind)); err != nil {
			return fmt.Errorf("removing a %s: %w", kind, err)
		}
	}
	return count("all were removed", 0)
}
