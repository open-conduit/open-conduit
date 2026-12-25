package conformance

import (
	"context"
	"errors"
	"fmt"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// ResourceVersionFixture is a resource provider that makes a resource at a
// version the host names (extension.ResourceRequest.Version) to check.
type ResourceVersionFixture struct {
	Provider extension.ResourceProvider
	Config   domain.Payload
	Request  extension.ResourceRequest
	// Site is where the resources are made, nil for the host.
	Site extension.Site
	// Publish makes a newer version available.
	Publish func() error
	// Gone is a version by the provider's naming that no longer exists.
	Gone string
}

// CheckResourceVersion checks that a provider makes a resource at the version
// it is asked for: at an earlier one though a newer is out, at the newest when
// it is asked for none, and at none when that version no longer exists, which
// it refuses with extension.ErrResourceVersion and leaves nothing of. A
// resource its owner has stays as it is, whatever version is named. A host
// relies on it when it has a resource made for a Work that has been reading a
// version of it, so that what the Work's agent worked out still holds.
func CheckResourceVersion(f ResourceVersionFixture) error {
	ctx := context.Background()
	owner := func(work string) extension.ResourceOwner {
		return extension.ResourceOwner{ScopeID: "conformance-scope", WorkID: domain.ID("conformance-version-" + work), ExecutionID: domain.ID("conformance-version-" + work + "-1")}
	}
	acquire := func(work, version string) (extension.Resource, error) {
		r := f.Request
		r.Version = version
		return extension.BindResourcesAt(f.Provider, owner(work), f.Config, nil, f.Site).Acquire(ctx, r)
	}
	made := func(what, work, version string) (extension.Resource, error) {
		res, err := acquire(work, version)
		switch {
		case err != nil:
			return res, fmt.Errorf("%s: %v", what, err)
		case !res.Created:
			return res, fmt.Errorf("%s: it was there already", what)
		case res.Snapshot == "":
			return res, fmt.Errorf("%s: it names no snapshot", what)
		}
		return res, nil
	}
	first, err := made("a resource made at no version", "first", "")
	if err != nil {
		return err
	}
	old := first.Snapshot
	if err := f.Publish(); err != nil {
		return err
	}
	early, err := made("a resource made at an earlier version", "early", old)
	if err != nil {
		return err
	}
	if early.Snapshot != old {
		return fmt.Errorf("asked for %q, the provider made %q", old, early.Snapshot)
	}
	latest, err := made("a resource made at no version, with a newer one out", "latest", "")
	if err != nil {
		return err
	}
	if latest.Snapshot == old {
		return fmt.Errorf("asked for no version, the provider made %q, and a newer one is out", old)
	}
	again, err := acquire("early", latest.Snapshot)
	if err != nil {
		return fmt.Errorf("acquiring a resource again, naming another version: %v", err)
	}
	if again.Ref != early.Ref || again.Created || again.Snapshot != old {
		return fmt.Errorf("naming %q changed a resource its owner had, from %q to %q", latest.Snapshot, old, again.Snapshot)
	}
	if res, err := acquire("gone", f.Gone); !errors.Is(err, extension.ErrResourceVersion) {
		return fmt.Errorf("a version that no longer exists gave %q and the error %v, not ErrResourceVersion", res.Snapshot, err)
	}
	// Nothing was left of it, so the owner's next is new.
	if _, err := made("a resource made after a refused one", "gone", ""); err != nil {
		return err
	}
	return nil
}
