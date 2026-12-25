package branches_test

import (
	"encoding/json"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/protocol/examples/branches"
)

// The example keeps the contract of a provider of instances, though the service
// it makes them in makes another each time it is asked.
func TestProviderKeepsTheInstanceContract(t *testing.T) {
	if err := branches.Manifest().Validate(); err != nil {
		t.Fatal(err)
	}
	s := branches.Service{Dir: t.TempDir()}
	config, _ := json.Marshal(map[string]string{"service": s.Dir})
	until := func(fault string) func() (func(), error) {
		return func() (func(), error) {
			return func() {
				if err := s.SetFault(""); err != nil {
					t.Error(err)
				}
			}, s.SetFault(fault)
		}
	}
	if err := conformance.CheckResourceInstances(conformance.ResourceInstanceFixture{Provider: &branches.Provider{}, Config: domain.Payload{Data: config},
		Made: s.Count, LoseAnswer: func() error { return s.SetFault(branches.FaultLose) }, Unreachable: until(branches.FaultDown), Refuse: until(branches.FaultFull)}); err != nil {
		t.Error(err)
	}
}
