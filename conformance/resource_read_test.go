package conformance

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// memLibrary is a provider that isn't Git's: shelves of notes, a whole set at
// each edition. The fields that aren't state each break one rule.
type memLibrary struct {
	extension.ResourceProvider
	editions map[string]map[string]string
	newest   string
	made     bool

	newestOnly, refusesMissing, skipsShelves, replaces, makes, shelfIsNote bool
}

func (m *memLibrary) Acquire(context.Context, extension.ResourceAcquisition) (extension.Resource, error) {
	had := m.made
	m.made = true
	return extension.Resource{Kind: "library", Ref: "library", Snapshot: m.newest, Created: !had}, nil
}

func (m *memLibrary) ReadResource(_ context.Context, r extension.ResourceRead) (map[string]string, error) {
	m.made = m.made || m.makes
	notes, ok := m.editions[r.Version]
	if !ok && !m.replaces {
		return nil, extension.ErrResourceVersion
	}
	if !ok || m.newestOnly {
		notes = m.editions[m.newest]
	}
	out := map[string]string{}
	for _, f := range r.Files {
		found := false
		for name, text := range notes {
			switch {
			case name == f, strings.HasSuffix(f, "/") && strings.HasPrefix(name, f) && !m.skipsShelves:
				out[name], found = text, true
			case m.shelfIsNote && strings.HasPrefix(name, f+"/"):
				out[f], found = "a shelf", true
			}
		}
		if !found && m.refusesMissing {
			return nil, errors.New("no such note")
		}
	}
	return out, nil
}

func TestCheckResourceRead(t *testing.T) {
	first := map[string]string{"index": "one", "a/x": "x1", "a/b/y": "y1"}
	check := func(m *memLibrary) error {
		m.editions, m.newest = map[string]map[string]string{"1": first}, "1"
		return CheckResourceRead(ResourceReadFixture{Provider: m, Version: "1", Files: first, Gone: "99", Publish: func() error {
			m.editions["2"], m.newest = map[string]string{"index": "two"}, "2"
			return nil
		}})
	}
	if err := check(&memLibrary{}); err != nil {
		t.Fatalf("a provider that keeps the contract fails: %v", err)
	}
	// Negative controls: each breaks one rule and must fail.
	for name, broken := range map[string]*memLibrary{
		"it reads the newest whatever is asked": {newestOnly: true},
		"a name that isn't there is an error":   {refusesMissing: true},
		"a directory's files are left out":      {skipsShelves: true},
		"a directory is read as a file":         {shelfIsNote: true},
		"a version that is gone is replaced":    {replaces: true},
		"reading makes the resource":            {makes: true},
	} {
		if err := check(broken); err == nil {
			t.Errorf("%s: the suite passed a provider that breaks the contract", name)
		}
	}
}
