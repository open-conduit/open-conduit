package conformance

import (
	"context"
	"errors"
	"fmt"

	"github.com/open-conduit/open-conduit/extension"
)

// ResourceRefreshFixture is a resource provider that finds out the newest
// version of its resource (extension.ResourceRefresher) to check. BringIn, of
// the embedded fixture, does what the refresh's Next tells the owner to and no
// more.
type ResourceRefreshFixture struct {
	ResourceSnapshotFixture
	// State is all of the resource that a refresh must leave alone, in any
	// form that differs when it does: its files, and where its owner is in it.
	State func(extension.Resource) (string, error)
	// Blind says the provider can't look upstream from where the resource is
	// made, so it names no latest version and says how its owner can look.
	Blind bool
}

// CheckResourceRefresh checks that a refresh finds the newest version
// published and leaves the resource alone. With no resource made, it names the
// newest version and makes nothing. With one, it goes on naming the version
// the resource holds, says what the newest is and how to bring it in, and
// names that one once the owner has. A look, which a host makes as it launches
// a run, names the same versions and leaves the resource alone too. Another
// Work can't refresh by a lease that isn't its own. A host relies on it to keep
// what a run reads elsewhere at the version its files have, and to tell a run
// that there is a newer one.
func CheckResourceRefresh(f ResourceRefreshFixture) error {
	ctx := context.Background()
	provider, ok := f.Provider.(extension.ResourceRefresher)
	if !ok {
		return errors.New("the provider isn't an extension.ResourceRefresher")
	}
	owner := extension.ResourceOwner{ScopeID: "conformance-scope", WorkID: "conformance-refresh", ExecutionID: "conformance-refresh-1"}
	broker := extension.BindResourcesAt(f.Provider, owner, f.Config, nil, f.Site)
	ask := func(r extension.ResourceRefresh) (extension.ResourceVersion, error) {
		r.Owner, r.Config = owner, f.Config
		v, err := provider.Refresh(ctx, r)
		if err != nil {
			return v, err
		}
		if err := errors.Join(extension.CheckSnapshot(v.Snapshot), extension.CheckSnapshot(v.Latest)); err != nil {
			return v, err
		}
		if len(v.Next) > extension.MaxResourceNext {
			return v, fmt.Errorf("next is %d bytes, over %d", len(v.Next), extension.MaxResourceNext)
		}
		return v, nil
	}

	refresh := func(ref string) (extension.ResourceVersion, error) {
		return ask(extension.ResourceRefresh{Ref: ref})
	}

	// Nothing made yet.
	none, err := refresh("")
	switch {
	case f.Blind && err == nil:
		return fmt.Errorf("with no resource made, a provider that can't look upstream answered %+v", none)
	case !f.Blind && err != nil:
		return fmt.Errorf("refresh with no resource made: %v", err)
	case !f.Blind && (none.Latest == "" || none.Snapshot != none.Latest):
		return fmt.Errorf("with no resource made, the version is %q and the latest %q: they must be the same", none.Snapshot, none.Latest)
	}
	res, err := broker.Acquire(ctx, f.Request)
	if err != nil {
		return fmt.Errorf("acquire: %v", err)
	}
	if !res.Created {
		return errors.New("refreshing with no resource made one")
	}

	// expect refreshes and checks what the resource is said to hold, and that
	// nothing in it changed.
	expect := func(after, holds string, behind bool) (extension.ResourceVersion, error) {
		before, err := f.State(res)
		if err != nil {
			return extension.ResourceVersion{}, err
		}
		// Before the refresh, which may make the newest version known where
		// the look has to find it out.
		looked, lookErr := ask(extension.ResourceRefresh{Ref: res.Ref, Look: true, Site: f.Site})
		if now, err := f.State(res); err != nil {
			return looked, err
		} else if now != before {
			return looked, fmt.Errorf("the look after %s changed the resource from %q to %q", after, before, now)
		}
		v, err := refresh(res.Ref)
		if err != nil {
			return v, fmt.Errorf("refresh after %s: %v", after, err)
		}
		if now, err := f.State(res); err != nil {
			return v, err
		} else if now != before {
			return v, fmt.Errorf("the refresh after %s changed the resource from %q to %q", after, before, now)
		}
		switch {
		case lookErr != nil && !f.Blind:
			return v, fmt.Errorf("a look after %s: %v", after, lookErr)
		case lookErr == nil && looked.Snapshot != "" && looked.Snapshot != v.Snapshot:
			return v, fmt.Errorf("after %s, a look says the resource holds %q and refresh %q", after, looked.Snapshot, v.Snapshot)
		case !f.Blind && looked.Latest != v.Latest:
			return v, fmt.Errorf("after %s, a look says the latest is %q and refresh %q", after, looked.Latest, v.Latest)
		case looked.Latest != "" && behind != (looked.Latest != v.Snapshot):
			return v, fmt.Errorf("after %s, the resource holds %q and a look says the latest is %q", after, v.Snapshot, looked.Latest)
		}
		found, err := broker.Lookup(ctx, res.Ref)
		if err != nil {
			return v, fmt.Errorf("lookup after %s: %v", after, err)
		}
		switch {
		case v.Snapshot != found.Snapshot:
			return v, fmt.Errorf("after %s, refresh says the resource holds %q and lookup %q", after, v.Snapshot, found.Snapshot)
		case holds != "" && v.Snapshot != holds:
			return v, fmt.Errorf("after %s, the resource is said to hold %q, not %q", after, v.Snapshot, holds)
		case f.Blind && v.Latest != "":
			return v, fmt.Errorf("after %s, a provider that can't look upstream named a latest version, %q", after, v.Latest)
		case !f.Blind && v.Latest == "":
			return v, fmt.Errorf("after %s, no latest version is named: %s", after, v.Next)
		case !f.Blind && behind != (v.Latest != v.Snapshot):
			return v, fmt.Errorf("after %s, the resource holds %q and the latest is %q", after, v.Snapshot, v.Latest)
		case (behind || f.Blind) && v.Next == "":
			return v, fmt.Errorf("after %s, nothing says how to bring a newer version in", after)
		case !behind && !f.Blind && v.Next != "":
			return v, fmt.Errorf("after %s, the resource is up to date and there is still something to do: %s", after, v.Next)
		}
		return v, nil
	}
	first, err := expect("it was made", res.Snapshot, false)
	if err != nil {
		return err
	}
	if err := f.Change(res); err != nil {
		return err
	}
	if err := f.Publish(); err != nil {
		return err
	}
	// Twice: asking again before anything is brought in changes nothing.
	var newer extension.ResourceVersion
	for _, after := range []string{"a newer version was published", "a refresh nothing was done about"} {
		if newer, err = expect(after, first.Snapshot, true); err != nil {
			return err
		}
	}
	if err := f.BringIn(res); err != nil {
		return fmt.Errorf("bringing the newer version in, as the refresh said to: %v", err)
	}
	now, err := expect("the owner brought it in", newer.Latest, false)
	if err != nil {
		return err
	}
	if now.Snapshot == first.Snapshot {
		return fmt.Errorf("after the owner brought the newer version in, the resource is still said to hold %q", now.Snapshot)
	}

	other := owner
	other.WorkID, other.ExecutionID = "conformance-refresh-other", "conformance-refresh-2"
	if v, err := provider.Refresh(ctx, extension.ResourceRefresh{Owner: other, Config: f.Config, Ref: res.Ref}); !errors.Is(err, extension.ErrResourceNotFound) {
		return fmt.Errorf("another Work refreshed by a lease it doesn't hold: %+v, %v", v, err)
	}
	return nil
}
