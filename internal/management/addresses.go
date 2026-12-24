package management

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Delivery addresses (issue #1307): GET /addresses lists where an outside
// service sends what each configured entry takes, and who is connected,
// from the extensions that say so (extension.AddressProvider). An address
// that is a secret is listed as one, without it. POST
// /addresses/{source}/reveal answers with that one address, to an admin,
// and records in the audit ledger that it did before it answers.

// Address is one delivery address as the host knows it: the extension's,
// with the scope its entry is in and the whole URL.
type Address struct {
	extension.DeliveryAddress
	ScopeID domain.ID
	// URL is the path under the webhook listener's public address, ""
	// while the host knows none and for a secret address not revealed.
	URL string
}

// AddressProvider is one extension that reports delivery addresses.
type AddressProvider interface {
	// AddressScopes are the scopes its entries are in, known without
	// asking it.
	AddressScopes() []domain.ID
	Addresses(ctx context.Context) ([]Address, error)
	// RevealAddress is the address with its path and URL, whether or not
	// it is secret; storage.ErrNotFound when the extension has none of that
	// source and name.
	RevealAddress(ctx context.Context, source, name string) (Address, error)
}

// wireAddress is one delivery address. url is absent while the daemon knows
// no public address for its webhook listener; path is then what a proxy of
// the operator's own forwards to it. Both are absent from the list when
// secret is true. senders is absent when the extension can't tell who is
// connected, and empty when nobody is.
type wireAddress struct {
	Extension string               `json:"extension"`
	Source    string               `json:"source"`
	ScopeID   string               `json:"scope_id"`
	Name      string               `json:"name,omitempty"`
	URL       string               `json:"url,omitempty"`
	Path      string               `json:"path,omitempty"`
	Secret    bool                 `json:"secret"`
	Senders   *[]wireAddressSender `json:"senders,omitempty"`
}

type wireAddressSender struct {
	ID    string    `json:"id"`
	Since time.Time `json:"since,omitzero"`
}

// wireAddresses is a page of delivery addresses. unavailable names the
// extensions that report addresses and couldn't be asked just now, so a
// view doesn't take their silence for having none.
type wireAddresses struct {
	Items       []wireAddress `json:"items"`
	NextCursor  string        `json:"next_cursor"`
	Unavailable []string      `json:"unavailable"`
}

func toAddress(provider string, a Address) wireAddress {
	out := wireAddress{Extension: provider, Source: a.Source, ScopeID: string(a.ScopeID), Name: a.Name, URL: a.URL, Path: a.Path, Secret: a.Secret}
	if a.Senders != nil {
		senders := make([]wireAddressSender, 0, len(a.Senders))
		for _, s := range a.Senders {
			senders = append(senders, wireAddressSender{ID: s.ID, Since: s.Since.UTC()})
		}
		out.Senders = &senders
	}
	return out
}

func (s *Server) addressProviders() map[string]AddressProvider {
	if s.o.Addresses == nil {
		return nil
	}
	return s.o.Addresses()
}

// listAddresses is GET /addresses: every entry's, by extension and source,
// each extension asked at once within the provider timeout. One with no
// entry in a scope the caller sees and asked for is not asked, or named as
// unavailable.
func (s *Server) listAddresses(c *call) (int, *wireAddresses, error) {
	q, err := s.query(c, "addresses", listFilters["addresses"]...)
	if err != nil {
		return 0, nil, err
	}
	providers := s.addressProviders()
	v, cancel := s.viewer(c.ctx)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	items := []keyed[wireAddress]{}
	unavailable := []string{}
	slots := make(chan struct{}, viewWorkers)
	shows := func(scope domain.ID) bool { return c.sees(scope) && match(q, "scope_id", string(scope)) }
	for name, p := range providers {
		scopes := p.AddressScopes()
		i := slices.IndexFunc(scopes, shows)
		if i < 0 {
			continue
		}
		// The call is for all of them; its health is recorded on one.
		target := extension.ActionTarget{Scope: domain.Scope{ID: scopes[i]}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			as, ok := providerCall(v, target, name, "addresses", p.Addresses)
			mu.Lock()
			defer mu.Unlock()
			if !ok {
				unavailable = append(unavailable, name)
				return
			}
			for i, a := range as {
				if a.Secret {
					// Whatever a provider answers, the list never has it.
					a.URL, a.Path = "", ""
				}
				if shows(a.ScopeID) {
					// An entry's addresses keep the extension's order.
					items = append(items, keyed[wireAddress]{fmt.Sprintf("%s\x00%s\x00%06d", name, a.Source, i), toAddress(name, a)})
				}
			}
		}()
	}
	wg.Wait()
	slices.Sort(unavailable)
	list := page(s, "addresses", q, "\xff", items)
	return 200, &wireAddresses{Items: list.Items, NextCursor: list.NextCursor, Unavailable: unavailable}, nil
}

// wireRevealAddressRequest is the body of POST /v1/addresses/{id}/reveal.
type wireRevealAddressRequest struct {
	// Name picks one of an entry's several addresses.
	Name string `json:"name"`
}

// revealAddress answers with one address whole. The audit record comes
// first: an address the ledger can't say was shown is not shown. Nothing
// keeps the answer (it takes no Idempotency-Key, whose response is stored),
// and the client is told not to either.
func (s *Server) revealAddress(c *call, in *wireRevealAddressRequest) (int, *wireAddress, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	if len(in.Name) > extension.MaxAddressName {
		return 0, nil, fail(400, "malformed", "name is too long")
	}
	c.note("name", in.Name)
	source := c.params[0]
	owner, _, _ := strings.Cut(source, "/")
	p, ok := s.addressProviders()[owner]
	if !ok {
		return 0, nil, fail(404, "not_found", "no entry of that source reports an address")
	}
	a, err := p.RevealAddress(c.ctx, source, in.Name)
	if err != nil {
		return 0, nil, err
	}
	if err := s.o.Store.Transact(c.ctx, storage.Guard{Now: s.o.Now()}, func(tx storage.Tx) error { return s.auditInTx(tx, c) }); err != nil {
		return 0, nil, err
	}
	c.w.Header().Set("Cache-Control", "no-store")
	out := toAddress(owner, a)
	return 200, &out, nil
}
