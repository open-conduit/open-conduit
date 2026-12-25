package conformance

import (
	"context"
	"errors"
	"fmt"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// ResourceSnapshotFixture is a resource provider whose resources have
// versions (extension.Resource.Snapshot) to check, with a config and
// request it makes one from that it doesn't bring up to date by itself when
// it hands it out again.
type ResourceSnapshotFixture struct {
	Provider extension.ResourceProvider
	Config   domain.Payload
	Request  extension.ResourceRequest
	// Site is where the resource is made, nil for the host.
	Site extension.Site
	// Change makes a change of the owner's own in the resource, kept as
	// the resource keeps such changes (a commit, say).
	Change func(extension.Resource) error
	// Publish makes a newer version available outside the resource.
	Publish func() error
	// BringIn brings the newest published version into the resource, as its
	// owner would.
	BringIn func(extension.Resource) error
}

// CheckResourceSnapshot checks that a provider names the version a resource
// holds, and nothing else: the same one each time the resource is acquired
// or looked up, whatever its owner changes in it and whatever is published
// outside it, until the owner brings a newer version in. Then it names that
// one. The newest version upstream, whenever it names that too, is the
// resource's own until a newer one is published and once that is brought in. A
// host relies on both to tell a run that what it read earlier may no longer
// hold, or that there is something newer, and to read other files at the
// version the run has.
func CheckResourceSnapshot(f ResourceSnapshotFixture) error {
	ctx := context.Background()
	owner := extension.ResourceOwner{ScopeID: "conformance-scope", WorkID: "conformance-snapshot", ExecutionID: "conformance-snapshot-1"}
	broker := extension.BindResourcesAt(f.Provider, owner, f.Config, nil, f.Site)
	res, err := broker.Acquire(ctx, f.Request)
	if err != nil {
		return fmt.Errorf("acquire: %v", err)
	}
	first := res.Snapshot
	if first == "" {
		return errors.New("the acquired resource names no snapshot")
	}
	if err := extension.CheckSnapshot(first); err != nil {
		return err
	}
	// latest checks the newest version, if one is named with the resource: its
	// own unless behind says that a newer one is out.
	latest := func(r extension.Resource, behind bool) error {
		switch {
		case r.Latest == "":
			return nil
		case behind && r.Latest == r.Snapshot:
			return fmt.Errorf("it names %q as the newest version, and a newer one is out", r.Latest)
		case !behind && r.Latest != r.Snapshot:
			return fmt.Errorf("it names %q as the newest version, and holds the newest, %q", r.Latest, r.Snapshot)
		}
		return extension.CheckSnapshot(r.Latest)
	}
	if err := latest(res, false); err != nil {
		return fmt.Errorf("when it was made: %w", err)
	}
	// handed is the resource as it is now, handed out both ways a launch gets
	// it.
	handed := func() (extension.Resource, error) {
		again, err := broker.Acquire(ctx, f.Request)
		if err != nil {
			return again, fmt.Errorf("acquire again: %v", err)
		}
		if again.Ref != res.Ref {
			return again, fmt.Errorf("acquiring again made another resource, %s and not %s", again.Ref, res.Ref)
		}
		found, err := broker.Lookup(ctx, res.Ref)
		if err != nil {
			return again, fmt.Errorf("lookup: %v", err)
		}
		if found.Snapshot != again.Snapshot {
			return again, fmt.Errorf("lookup names the snapshot %q and acquire %q", found.Snapshot, again.Snapshot)
		}
		if found.Latest != "" && again.Latest != "" && found.Latest != again.Latest {
			return again, fmt.Errorf("lookup names %q as the newest version and acquire %q", found.Latest, again.Latest)
		}
		return again, nil
	}
	// newest is the version the provider last said was out and not held.
	want, newest := first, ""
	for _, step := range []struct {
		name          string
		do            func() error
		moves, behind bool
	}{
		{"handing it out again", func() error { return nil }, false, false},
		{"the owner's own change", func() error { return f.Change(res) }, false, false},
		{"a newer version published outside it", f.Publish, false, true},
		{"the owner bringing the newer version in", func() error { return f.BringIn(res) }, true, false},
		{"the owner's own change on the newer version", func() error { return f.Change(res) }, false, false},
	} {
		if err := step.do(); err != nil {
			return fmt.Errorf("%s: %v", step.name, err)
		}
		got, err := handed()
		if err != nil {
			return fmt.Errorf("after %s: %w", step.name, err)
		}
		switch {
		case got.Snapshot == "":
			return fmt.Errorf("after %s, it names no snapshot", step.name)
		case step.moves && got.Snapshot == want:
			return fmt.Errorf("after %s, it still names %q", step.name, want)
		case !step.moves && got.Snapshot != want:
			return fmt.Errorf("%s moved the snapshot from %q to %q", step.name, want, got.Snapshot)
		case step.moves && newest != "" && got.Snapshot != newest:
			return fmt.Errorf("after %s, it holds %q, and %q was named as the newest version", step.name, got.Snapshot, newest)
		}
		if err := latest(got, step.behind); err != nil {
			return fmt.Errorf("after %s: %w", step.name, err)
		}
		want = got.Snapshot
		if step.behind {
			newest = got.Latest
		}
	}
	return nil
}
