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
// one. A host relies on it to tell a run that what it read earlier may no
// longer hold, and to read other files at the version the run has.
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
	// named is the snapshot the resource has now, both ways a launch gets it.
	named := func() (string, error) {
		again, err := broker.Acquire(ctx, f.Request)
		if err != nil {
			return "", fmt.Errorf("acquire again: %v", err)
		}
		if again.Ref != res.Ref {
			return "", fmt.Errorf("acquiring again made another resource, %s and not %s", again.Ref, res.Ref)
		}
		found, err := broker.Lookup(ctx, res.Ref)
		if err != nil {
			return "", fmt.Errorf("lookup: %v", err)
		}
		if found.Snapshot != again.Snapshot {
			return "", fmt.Errorf("lookup names the snapshot %q and acquire %q", found.Snapshot, again.Snapshot)
		}
		return again.Snapshot, nil
	}
	want := first
	for _, step := range []struct {
		name  string
		do    func() error
		moves bool
	}{
		{"handing it out again", func() error { return nil }, false},
		{"the owner's own change", func() error { return f.Change(res) }, false},
		{"a newer version published outside it", f.Publish, false},
		{"the owner bringing the newer version in", func() error { return f.BringIn(res) }, true},
		{"the owner's own change on the newer version", func() error { return f.Change(res) }, false},
	} {
		if err := step.do(); err != nil {
			return fmt.Errorf("%s: %v", step.name, err)
		}
		got, err := named()
		if err != nil {
			return fmt.Errorf("after %s: %w", step.name, err)
		}
		switch {
		case got == "":
			return fmt.Errorf("after %s, it names no snapshot", step.name)
		case step.moves && got == want:
			return fmt.Errorf("after %s, it still names %q", step.name, got)
		case !step.moves && got != want:
			return fmt.Errorf("%s moved the snapshot from %q to %q", step.name, want, got)
		}
		want = got
	}
	return nil
}
