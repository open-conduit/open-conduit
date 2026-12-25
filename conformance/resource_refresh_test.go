package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// memRefresher is memVersioned with a refresh: a draft of the newest edition
// is left beside the document for its owner to bring in. Each field breaks one
// rule.
type memRefresher struct {
	memVersioned
	owner domain.ID
	draft int

	bringsIn, makesOne, namesLatestAsHeld, neverLooks, saysNothing, anyones, leavesNoDraft bool

	// Of a look: it answers from the last draft, brings the edition in, or is
	// refused.
	looksAtDraft, lookBringsIn, noLook bool
}

func (m *memRefresher) Acquire(ctx context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	made := m.made
	m.owner = a.Owner.WorkID
	res, err := m.memVersioned.Acquire(ctx, a)
	res.Created = !made
	return res, err
}

func (m *memRefresher) Refresh(_ context.Context, r extension.ResourceRefresh) (extension.ResourceVersion, error) {
	name := func(edition int) string { return fmt.Sprintf("edition %d", edition) }
	latest := name(m.published)
	if r.Ref == "" {
		if m.makesOne {
			m.made, m.holds = true, m.published
		}
		return extension.ResourceVersion{Snapshot: latest, Latest: latest}, nil
	}
	if r.Owner.WorkID != m.owner && !m.anyones {
		return extension.ResourceVersion{}, extension.ErrResourceNotFound
	}
	if r.Look {
		latest := m.published
		switch {
		case m.noLook:
			return extension.ResourceVersion{}, extension.ErrUnsupported
		case m.looksAtDraft:
			latest = max(m.draft, m.holds)
		}
		v := extension.ResourceVersion{Snapshot: name(m.holds), Latest: name(latest)}
		if m.lookBringsIn {
			m.holds = m.published
		}
		return v, nil
	}
	if !m.leavesNoDraft {
		m.draft = m.published
	}
	if m.bringsIn {
		m.holds = m.published
	}
	v := extension.ResourceVersion{Snapshot: name(m.holds), Latest: latest}
	if m.neverLooks {
		v.Latest = v.Snapshot
	}
	if v.Snapshot != v.Latest && !m.saysNothing {
		v.Next = "Copy the draft over the document."
	}
	if m.namesLatestAsHeld {
		v.Snapshot = latest
	}
	return v, nil
}

func TestCheckResourceRefresh(t *testing.T) {
	check := func(m *memRefresher) error {
		m.published = 1
		return CheckResourceRefresh(ResourceRefreshFixture{ResourceSnapshotFixture: ResourceSnapshotFixture{Provider: m, Config: domain.Payload{},
			Change:  func(extension.Resource) error { m.edits++; return nil },
			Publish: func() error { m.published++; return nil },
			BringIn: func(extension.Resource) error {
				if m.draft <= m.holds {
					return errors.New("there is no newer draft")
				}
				m.holds = m.draft
				return nil
			}},
			State: func(extension.Resource) (string, error) { return fmt.Sprint(m.holds, m.edits), nil }})
	}
	if err := check(&memRefresher{}); err != nil {
		t.Fatalf("a provider that keeps the contract fails: %v", err)
	}
	// Negative controls: each breaks one rule and must fail.
	for name, broken := range map[string]*memRefresher{
		"a refresh changes the resource":                     {bringsIn: true},
		"a refresh with none made makes one":                 {makesOne: true},
		"a version the resource doesn't hold is named":       {namesLatestAsHeld: true},
		"a newer version isn't found":                        {neverLooks: true},
		"nothing says how to bring it in":                    {saysNothing: true},
		"another Work's lease will do":                       {anyones: true},
		"the newer version isn't where the owner can get it": {leavesNoDraft: true},
		"a look answers from what was fetched before":        {looksAtDraft: true},
		"a look changes the resource":                        {lookBringsIn: true},
		"a look is refused":                                  {noLook: true},
	} {
		if err := check(broken); err == nil {
			t.Errorf("%s: the suite passed a provider that breaks the contract", name)
		}
	}
	if err := CheckResourceRefresh(ResourceRefreshFixture{ResourceSnapshotFixture: ResourceSnapshotFixture{Provider: &memVersioned{}}}); err == nil {
		t.Error("the suite passed a provider that has no refresh")
	}
}
