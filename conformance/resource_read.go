package conformance

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// ResourceReadFixture is a resource provider that reads files of its resource
// without making one (extension.ResourceReader) to check.
type ResourceReadFixture struct {
	Provider extension.ResourceProvider
	Config   domain.Payload
	Request  extension.ResourceRequest
	// Site is where a launch would have the resource made, nil for the host.
	Site extension.Site
	// Version is a version by the provider's naming, and Files some of the
	// files of text it holds, at least one of them in a directory.
	Version string
	Files   map[string]string
	// Publish makes a newer version available, in which each of Files is gone
	// or holds something else.
	Publish func() error
	// Gone is a version that no longer exists.
	Gone string
}

// CheckResourceRead checks that a provider answers with the files of the
// version it is asked for, though a newer is out: by name, or by the directory
// they are beneath. It leaves out what isn't there without an error, refuses a
// version that no longer exists with extension.ErrResourceVersion, and makes
// nothing. A host relies on it to give a run that has no workspace the
// project's instructions, as they are at the version it reads.
func CheckResourceRead(f ResourceReadFixture) error {
	ctx := context.Background()
	reader, ok := f.Provider.(extension.ResourceReader)
	if !ok {
		return errors.New("the provider isn't an extension.ResourceReader")
	}
	owner := extension.ResourceOwner{ScopeID: "conformance-scope", WorkID: "conformance-read", ExecutionID: "conformance-read-1"}
	read := func(version string, files ...string) (map[string]string, error) {
		got, err := reader.ReadResource(ctx, extension.ResourceRead{Owner: owner, Config: f.Config, Version: version, Files: files, Site: f.Site})
		if err == nil {
			err = extension.CheckResourceFiles(files, got)
		}
		return got, err
	}
	names := slices.Sorted(maps.Keys(f.Files))
	at := slices.IndexFunc(names, func(name string) bool { return strings.Contains(name, "/") })
	if at < 0 {
		return errors.New("the fixture has no file in a directory")
	}
	dir := path.Dir(names[at]) + "/"
	check := func(when string) error {
		got, err := read(f.Version, names...)
		if err != nil {
			return fmt.Errorf("%s, reading %q: %v", when, names, err)
		}
		if !maps.Equal(got, f.Files) {
			return fmt.Errorf("%s, the files at %q read %q, not %q", when, f.Version, got, f.Files)
		}
		return nil
	}
	if err := check("at first"); err != nil {
		return err
	}
	got, err := read(f.Version, names[at], "conformance/not/there", strings.TrimSuffix(dir, "/"))
	if err != nil {
		return fmt.Errorf("a name that isn't there: %v", err)
	}
	if len(got) != 1 || got[names[at]] != f.Files[names[at]] {
		return fmt.Errorf("asked for %q, a name that isn't there and a directory without its /, the provider answered %q", names[at], got)
	}
	if got, err = read(f.Version, dir, "conformance/nowhere/"); err != nil {
		return fmt.Errorf("the files beneath %q: %v", dir, err)
	}
	for _, name := range names {
		if strings.HasPrefix(name, dir) && got[name] != f.Files[name] {
			return fmt.Errorf("the files beneath %q have %q for %q, not %q", dir, got[name], name, f.Files[name])
		}
	}
	if err := f.Publish(); err != nil {
		return err
	}
	if err := check("with a newer version out"); err != nil {
		return err
	}
	if got, err := read(f.Gone, names...); !errors.Is(err, extension.ErrResourceVersion) {
		return fmt.Errorf("a version that no longer exists gave %q and the error %v, not ErrResourceVersion", got, err)
	}
	res, err := extension.BindResourcesAt(f.Provider, owner, f.Config, nil, f.Site).Acquire(ctx, f.Request)
	if err != nil {
		return fmt.Errorf("acquiring after the reads: %v", err)
	}
	if !res.Created {
		return errors.New("reading files made the resource")
	}
	return nil
}
