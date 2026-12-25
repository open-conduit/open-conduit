package conformance

import (
	"context"
	"fmt"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// memEditions is a provider that isn't Git's: each Work's copy of a numbered
// document, at the edition it asks for. The fields that aren't state each
// break one rule.
type memEditions struct {
	extension.ResourceProvider
	published int
	holds     map[domain.ID]int

	ignores, alwaysFirst, moves, replaces, leaves bool
}

func (m *memEditions) Acquire(_ context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	named := 0
	if v := a.Request.Version; v != "" && !m.ignores {
		if _, err := fmt.Sscanf(v, "edition %d", &named); err != nil || named > m.published {
			if m.leaves {
				m.holds[a.Owner.WorkID] = m.published
			}
			if !m.replaces {
				return extension.Resource{}, extension.ErrResourceVersion
			}
			named = m.published
		}
	}
	held, had := m.holds[a.Owner.WorkID]
	switch {
	case had && m.moves && named > 0:
		held = named
	case !had && named > 0:
		held = named
	case !had && m.alwaysFirst:
		held = 1
	case !had:
		held = m.published
	}
	m.holds[a.Owner.WorkID] = held
	return extension.Resource{Kind: "document", Ref: "doc-" + string(a.Owner.WorkID), Snapshot: fmt.Sprintf("edition %d", held), Created: !had}, nil
}

func TestCheckResourceVersion(t *testing.T) {
	check := func(m *memEditions) error {
		m.published, m.holds = 1, map[domain.ID]int{}
		return CheckResourceVersion(ResourceVersionFixture{Provider: m, Gone: "edition 99", Publish: func() error { m.published++; return nil }})
	}
	if err := check(&memEditions{}); err != nil {
		t.Fatalf("a provider that keeps the contract fails: %v", err)
	}
	// Negative controls: each breaks one rule and must fail.
	for name, broken := range map[string]*memEditions{
		"the version is ignored":                   {ignores: true},
		"no version means the first":               {alwaysFirst: true},
		"a resource its owner has is moved":        {moves: true},
		"a version that is gone is replaced":       {replaces: true},
		"something is left of one that is refused": {leaves: true},
	} {
		if err := check(broken); err == nil {
			t.Errorf("%s: the suite passed a provider that breaks the contract", name)
		}
	}
}
