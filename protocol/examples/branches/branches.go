// Package branches is the example provider of resources a run has made while it
// keeps going (B12): branches of a database, which a run reaches at an address it
// is told, so nothing about how it was started has to change.
//
// The outside system it makes them in is a toy (Service), but has the one thing
// that makes this hard: each call to create makes another branch, and the answer
// may never arrive. So the provider tags each branch with the ID the host gives
// it, and looks for the tag before it makes one and when it removes one.
package branches

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

const (
	Name = "branches"
	// Type is the resource provider's.
	Type = "branches"
	// KindBranch and KindReport are what it makes. Two accesses need a
	// branch, so a run that uses both has one, and a report is a copy of its own.
	KindBranch = "branch"
	KindReport = "report"
)

func accesses() []extension.ResourceAccess {
	return []extension.ResourceAccess{
		{Name: "connect", Kind: KindBranch, Summary: "Read and write a copy of the database of your own."},
		{Name: "browse", Kind: KindBranch, Summary: "Read the same copy, without being able to change it."},
		{Name: "report", Kind: KindReport, Summary: "Read a copy made for long queries."},
	}
}

// Manifest is the package's.
func Manifest() protocol.Manifest {
	return protocol.Manifest{Protocol: []int{protocol.Version}, Name: Name, Version: "0.1.0", Summary: "Example resource provider: branches of a database, made while a run keeps going.",
		Command: []string{"branches-extension"}, Provides: protocol.Provides{Resources: []protocol.ResourceDecl{{Type: Type, Accesses: accesses()}}}}
}

// Build is the served extension.
func Build() *sdk.Extension {
	return &sdk.Extension{Manifest: Manifest(), Providers: map[string]extension.ResourceProvider{Type: &Provider{}},
		Validate: func(_ context.Context, p protocol.ValidateParams) error {
			_, err := service(p.Config)
			return err
		}}
}

// config is a grant's: where the toy service is.
type config struct {
	Service string `json:"service"`
}

func service(raw json.RawMessage) (Service, error) {
	var c config
	if err := json.Unmarshal(raw, &c); err != nil || c.Service == "" {
		return Service{}, errors.New("service names the directory of the database service")
	}
	return Service{Dir: c.Service}, nil
}

// Provider makes branches.
type Provider struct {
	extension.InstancesOnly
	// making is held while one is looked for and made, so that a call the host
	// gave up on and the one that follows it don't both find nothing.
	making sync.Mutex
}

func (*Provider) Accesses() []extension.ResourceAccess { return accesses() }

// MakeInstance finds the branch with the ID's tag, and makes one only when the
// service has said that there is none.
func (p *Provider) MakeInstance(_ context.Context, r extension.InstanceRequest) (extension.Instance, error) {
	s, err := service(r.Config.Data)
	if err != nil {
		return extension.Instance{}, err
	}
	p.making.Lock()
	defer p.making.Unlock()
	tagged, err := find(s, r.ID)
	if err != nil {
		return extension.Instance{}, err // whether there is one isn't known
	}
	if len(tagged) > 0 {
		return extension.Instance{Ref: tagged[0].Name}, nil
	}
	b, err := s.Create(r.ID, r.Kind)
	if errors.Is(err, errFull) {
		// The service said no, so there is nothing to look for later.
		return extension.Instance{}, &extension.OperationError{Code: "branch_limit", Message: errFull.Error()}
	}
	return extension.Instance{Ref: b.Name}, err
}

// ReachInstance asks the service for the sign-in each time. The host keeps none.
func (*Provider) ReachInstance(_ context.Context, r extension.InstanceRequest, access string) (extension.InstanceReach, error) {
	s, err := service(r.Config.Data)
	if err != nil {
		return extension.InstanceReach{}, err
	}
	tagged, err := find(s, r.ID)
	if err != nil {
		return extension.InstanceReach{}, err
	}
	if len(tagged) == 0 {
		return extension.InstanceReach{}, extension.ErrResourceNotFound
	}
	b := tagged[0]
	user := "writer"
	if access != "connect" {
		user = "reader"
	}
	return extension.InstanceReach{Handle: map[string]string{"branch": b.Name, "user": user}, Secrets: map[string]string{"url": "toy://" + user + ":" + b.Password + "@" + b.Name},
		Note: "Connect with `url`."}, nil
}

// RemoveInstance removes every branch with the ID's tag.
func (p *Provider) RemoveInstance(_ context.Context, r extension.InstanceRequest) error {
	s, err := service(r.Config.Data)
	if err != nil {
		return err
	}
	p.making.Lock()
	defer p.making.Unlock()
	tagged, err := find(s, r.ID)
	if err != nil {
		return err
	}
	for _, b := range tagged {
		if err = s.Delete(b.Name); err != nil {
			return err
		}
	}
	return nil
}

func find(s Service, tag string) ([]Branch, error) {
	if _, err := os.Stat(s.Dir); err != nil {
		return nil, err // a service that isn't there says nothing of what it holds
	}
	all, err := s.List()
	var out []Branch
	for _, b := range all {
		if b.Tag == tag {
			out = append(out, b)
		}
	}
	return out, err
}
