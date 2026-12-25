package conformance

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// memTickets is a provider that isn't Git's: tickets sold by a box office that
// can be searched by who asked. The fields that aren't state each break one rule.
type memTickets struct {
	extension.InstancesOnly
	sold                   map[string][]string // tickets by the ID they are for
	next                   int
	loses, down, full      bool
	neverLooks, guesses    bool
	forgets, claimsRemoval bool
	refusesPlainly, reuses bool
	reachesGhost           bool
	refusesHeld            bool
}

var errOffice = errors.New("the box office doesn't answer")

func (*memTickets) Accesses() []extension.ResourceAccess {
	return []extension.ResourceAccess{{Name: "enter", Kind: "ticket"}, {Name: "resell", Kind: "ticket"}, {Name: "park", Kind: "permit"}}
}

func (m *memTickets) MakeInstance(_ context.Context, r extension.InstanceRequest) (extension.Instance, error) {
	id := r.ID
	if m.reuses {
		id = "everyone"
	}
	if m.down {
		if m.guesses {
			return extension.Instance{}, &extension.OperationError{Code: "not_sold", Message: "none was sold"}
		}
		return extension.Instance{}, errOffice
	}
	full := &extension.OperationError{Code: "sold_out", Message: "there are none left"}
	if m.full && m.refusesHeld {
		return extension.Instance{}, full
	}
	if had := m.sold[id]; len(had) > 0 && !m.neverLooks {
		return extension.Instance{Ref: had[0]}, nil
	}
	if m.full {
		if m.refusesPlainly {
			return extension.Instance{}, errors.New("there are none left")
		}
		return extension.Instance{}, full
	}
	m.next++
	ref := strconv.Itoa(m.next)
	m.sold[id] = append(m.sold[id], ref)
	if m.loses {
		m.loses = false
		if m.guesses {
			return extension.Instance{}, &extension.OperationError{Code: "not_sold", Message: "none was sold"}
		}
		return extension.Instance{}, errOffice
	}
	return extension.Instance{Ref: ref}, nil
}

func (m *memTickets) ReachInstance(_ context.Context, r extension.InstanceRequest, access string) (extension.InstanceReach, error) {
	if len(m.sold[r.ID]) == 0 && !m.reachesGhost && !m.reuses {
		return extension.InstanceReach{}, extension.ErrResourceNotFound
	}
	return extension.InstanceReach{Handle: map[string]string{"gate": access}, Secrets: map[string]string{"code": r.ID}}, nil
}

func (m *memTickets) RemoveInstance(_ context.Context, r extension.InstanceRequest) error {
	switch {
	case m.claimsRemoval && m.down:
		return nil
	case m.down:
		return errOffice
	case m.forgets && r.Ref == "":
		return nil // it was never told the name of what it is to remove
	}
	delete(m.sold, r.ID)
	return nil
}

func TestCheckResourceInstances(t *testing.T) {
	check := func(m *memTickets) error {
		m.sold = map[string][]string{}
		return CheckResourceInstances(ResourceInstanceFixture{Provider: m,
			Made: func() (n int, _ error) {
				for _, tickets := range m.sold {
					n += len(tickets)
				}
				return n, nil
			},
			LoseAnswer:  func() error { m.loses = true; return nil },
			Unreachable: func() (func(), error) { m.down = true; return func() { m.down = false }, nil },
			Refuse:      func() (func(), error) { m.full = true; return func() { m.full = false }, nil },
		})
	}
	if err := check(&memTickets{}); err != nil {
		t.Fatalf("a provider that keeps the contract fails: %v", err)
	}
	// Negative controls: each breaks one rule and must fail.
	for name, broken := range map[string]*memTickets{
		"it makes another when asked again":             {neverLooks: true},
		"it says that nothing was made and can't know":  {guesses: true},
		"it says one was removed and can't know":        {claimsRemoval: true},
		"it removes only what it was told the name of":  {forgets: true},
		"its refusal isn't told from an unknown":        {refusesPlainly: true},
		"it refuses one that was made, as if it wasn't": {refusesHeld: true},
		"one ID gets another's":                         {reuses: true},
		"it reaches what is gone":                       {reachesGhost: true},
	} {
		if err := check(broken); err == nil {
			t.Errorf("%s: the suite passed a provider that breaks the contract", name)
		}
	}
}
