package conformance

import (
	"context"
	"fmt"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// memVersioned is a provider of one resource that isn't Git's: a copy of a
// numbered document its owner can edit. The fields that aren't state each
// break one rule.
type memVersioned struct {
	extension.ResourceProvider
	made              bool
	published, holds  int
	edits, madeAtWhen int

	namesNothing, namesEdits, namesLatest, namesWhenMade, lookupForgets bool

	// looks names the newest edition too, and the rest break its rules.
	looks, looksOnce, looksAhead, looksAtEdits bool
}

func (m *memVersioned) resource() extension.Resource {
	res := extension.Resource{Kind: "document", Ref: "doc-1", Snapshot: fmt.Sprintf("edition %d", m.holds)}
	switch {
	case m.namesNothing:
		res.Snapshot = ""
	case m.namesEdits:
		res.Snapshot += fmt.Sprintf(" with %d edits", m.edits)
	case m.namesLatest:
		res.Snapshot = fmt.Sprintf("edition %d", m.published)
	case m.namesWhenMade:
		res.Snapshot = fmt.Sprintf("edition %d", m.madeAtWhen)
	}
	switch {
	case m.looksOnce:
		res.Latest = res.Snapshot
	case m.looksAhead:
		res.Latest = fmt.Sprintf("edition %d", m.published+1)
	case m.looksAtEdits && m.published > m.holds:
		res.Latest = fmt.Sprintf("edition %d with %d edits", m.published, m.edits)
	case m.looks, m.looksAtEdits:
		res.Latest = fmt.Sprintf("edition %d", m.published)
	}
	return res
}

func (m *memVersioned) Acquire(context.Context, extension.ResourceAcquisition) (extension.Resource, error) {
	if !m.made {
		m.made, m.holds, m.madeAtWhen = true, m.published, m.published
	}
	return m.resource(), nil
}

func (m *memVersioned) Lookup(context.Context, extension.ResourceOwner, string) (extension.Resource, error) {
	res := m.resource()
	res.Latest = ""
	if m.lookupForgets {
		res.Snapshot = ""
	}
	return res, nil
}

func TestCheckResourceSnapshot(t *testing.T) {
	check := func(m *memVersioned) error {
		m.published = 1
		return CheckResourceSnapshot(ResourceSnapshotFixture{Provider: m, Config: domain.Payload{},
			Change:  func(extension.Resource) error { m.edits++; return nil },
			Publish: func() error { m.published++; return nil },
			BringIn: func(extension.Resource) error { m.holds = m.published; return nil }})
	}
	for _, looks := range []bool{false, true} {
		if err := check(&memVersioned{looks: looks}); err != nil {
			t.Fatalf("a provider that keeps the contract fails (looks %v): %v", looks, err)
		}
	}
	// Negative controls: each breaks one rule and must fail.
	for name, broken := range map[string]*memVersioned{
		"no version is named":                             {namesNothing: true},
		"the owner's changes move the version":            {namesEdits: true},
		"a version the resource doesn't hold is named":    {namesLatest: true},
		"the version stays the one it was made at":        {namesWhenMade: true},
		"a resource that is looked up says nothing of it": {lookupForgets: true},
		"a newer version isn't noticed":                   {looksOnce: true},
		"a version is said to be newer than the newest":   {looksAhead: true},
		"the newest version is named as something else":   {looksAtEdits: true},
	} {
		if err := check(broken); err == nil {
			t.Errorf("%s: the suite passed a provider that breaks the contract", name)
		}
	}
}
