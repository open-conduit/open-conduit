package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

type addressBook struct {
	list   []Address
	scopes []domain.ID
	err    error
}

func (b addressBook) AddressScopes() []domain.ID {
	out := slices.Clone(b.scopes)
	for _, a := range b.list {
		out = append(out, a.ScopeID)
	}
	return out
}
func (b addressBook) Addresses(context.Context) ([]Address, error) { return b.list, b.err }
func (b addressBook) RevealAddress(_ context.Context, source, name string) (Address, error) {
	for _, a := range b.list {
		if a.Source == source && a.Name == name {
			return a, b.err
		}
	}
	return Address{}, storage.ErrNotFound
}

// hungBook never answers. Asking it twice would panic on entered.
type hungBook struct {
	AddressProvider
	entered chan struct{}
}

func (hungBook) AddressScopes() []domain.ID { return []domain.ID{"b"} }
func (b hungBook) Addresses(ctx context.Context) ([]Address, error) {
	close(b.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func address(source, name, scope string, secret bool) Address {
	path := "/" + source + "/" + name
	return Address{DeliveryAddress: extension.DeliveryAddress{Source: source, Name: name, Path: path, Secret: secret}, ScopeID: domain.ID(scope), URL: "https://hooks.example.test" + path}
}

// noLedger is a store whose transactions fail.
type noLedger struct{ storage.Store }

func (noLedger) Transact(context.Context, storage.Guard, func(storage.Tx) error) error {
	return storage.ErrTransient
}

func addressServer(books map[string]AddressProvider) *Server {
	return &Server{o: Options{Now: time.Now, Store: noLedger{}, CursorKey: []byte("k"), ProviderTimeout: func(string) <-chan time.Time { return nil }, ViewDeadline: func() <-chan time.Time { return nil },
		Addresses: func() map[string]AddressProvider { return books }}, failing: newProviderHealth()}
}

// The list has every entry a caller's grants cover, by extension and source
// in the extension's own order; never a secret address, even from a provider
// that gives one; and names an extension it couldn't ask.
func TestListAddresses(t *testing.T) {
	known := address("sns/a/alarms", "", "a", true)
	known.Senders = []extension.AddressSender{{ID: "arn:topic", Since: time.Unix(1_000, 0)}, {ID: "arn:undated"}}
	nobody := address("webhook/b/in", "forms", "b", true)
	nobody.Senders = []extension.AddressSender{}
	s := addressServer(map[string]AddressProvider{
		"webhook": addressBook{list: []Address{address("webhook/b/in", "tickets", "b", true), nobody}},
		"sns":     addressBook{list: []Address{known}},
		"desk":    addressBook{list: []Address{address("desk/a/main", "", "a", false)}},
		"broken":  addressBook{err: errors.New("down"), scopes: []domain.ID{"b"}},
	})
	list := func(query string, reach map[domain.ID]bool) (*wireAddresses, string) {
		t.Helper()
		_, out, err := s.listAddresses(&call{ctx: context.Background(), r: httptest.NewRequest("GET", "/v1/addresses"+query, nil), reach: reach})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, a := range out.Items {
			got = append(got, strings.TrimSuffix(a.Source+" "+a.Name, " "))
		}
		return out, strings.Join(got, ", ")
	}

	out, got := list("", nil)
	if got != "desk/a/main, sns/a/alarms, webhook/b/in tickets, webhook/b/in forms" || len(out.Unavailable) != 1 || out.Unavailable[0] != "broken" {
		t.Fatalf("listed %s, unavailable %v", got, out.Unavailable)
	}
	raw, _ := json.Marshal(out.Items)
	want := `[{"extension":"desk","source":"desk/a/main","scope_id":"a","url":"https://hooks.example.test/desk/a/main/","path":"/desk/a/main/","secret":false},` +
		`{"extension":"sns","source":"sns/a/alarms","scope_id":"a","secret":true,"senders":[{"id":"arn:topic","since":"1970-01-01T00:16:40Z"},{"id":"arn:undated"}]},` +
		`{"extension":"webhook","source":"webhook/b/in","scope_id":"b","name":"tickets","secret":true},` +
		`{"extension":"webhook","source":"webhook/b/in","scope_id":"b","name":"forms","secret":true,"senders":[]}]`
	if string(raw) != want {
		t.Errorf("the list is\n%s\nwant\n%s", raw, want)
	}
	if _, got := list("?scope_id=b", nil); got != "webhook/b/in tickets, webhook/b/in forms" {
		t.Errorf("scope b: %s", got)
	}
	// Someone granted only a isn't told about an extension that is only in b.
	if out, got := list("", map[domain.ID]bool{"a": true}); got != "desk/a/main, sns/a/alarms" || len(out.Unavailable) != 0 {
		t.Errorf("granted a: %s, unavailable %v", got, out.Unavailable)
	}
	if _, got := list("?scope_id=b", map[domain.ID]bool{"a": true}); got != "" {
		t.Errorf("a filter widened the grant: %s", got)
	}
	first, _ := list("?limit=3", nil)
	if len(first.Items) != 3 || first.NextCursor == "" {
		t.Fatalf("a page of 3: %+v", first)
	}
	if _, got := list("?limit=3&cursor="+first.NextCursor, nil); got != "webhook/b/in forms" {
		t.Errorf("the next page: %s", got)
	}
}

// An extension that hangs costs the list its timeout once: it is named as
// unavailable, doctor and telemetry say so, and the others' are listed.
func TestListAddressesWithoutAHungExtension(t *testing.T) {
	entered := make(chan struct{})
	s := addressServer(map[string]AddressProvider{"desk": addressBook{list: []Address{address("desk/a/main", "", "a", false)}}, "slow": hungBook{entered: entered}})
	rec := &recorder{}
	s.o.Observer = rec
	s.o.ProviderTimeout = func(name string) <-chan time.Time {
		if name != "slow" {
			return nil
		}
		c := make(chan time.Time)
		go func() { <-entered; close(c) }()
		return c
	}
	for range 2 {
		_, out, err := s.listAddresses(&call{ctx: context.Background(), r: httptest.NewRequest("GET", "/v1/addresses", nil)})
		if err != nil || len(out.Items) != 1 || len(out.Unavailable) != 1 || out.Unavailable[0] != "slow" {
			t.Fatalf("listed %+v %v", out, err)
		}
	}
	if got := rec.names(); len(got) != 1 || got[0] != "provider.timing_out" {
		t.Errorf("records: %v", got)
	}
	if check := s.providerCheck(); len(check.Items) != 1 || !strings.HasPrefix(check.Items[0], "slow addresses: timing out since ") || !strings.Contains(check.Items[0], "last on scope b") {
		t.Errorf("doctor: %+v", check)
	}
}

// An address the audit ledger can't record as shown is not shown.
func TestRevealAddressNeedsItsAuditRecord(t *testing.T) {
	s := addressServer(map[string]AddressProvider{"sns": addressBook{list: []Address{address("sns/a/alarms", "", "a", true)}}})
	rt := find(t, "POST", "/v1/addresses/{id}/reveal")
	reveal := func(source, body string) (*wireAddress, error) {
		in := &wireRevealAddressRequest{}
		_, out, err := s.revealAddress(&call{ctx: context.Background(), w: httptest.NewRecorder(), rt: rt, params: []string{source}, body: []byte(body), in: in}, in)
		return out, err
	}
	if out, err := reveal("sns/a/alarms", `{}`); out != nil || !errors.Is(err, storage.ErrTransient) {
		t.Fatalf("shown without a record: %+v %v", out, err)
	}
	for source, body := range map[string]string{"sns/a/other": `{}`, "sns/a/alarms": `{"name": "other"}`, "nobody/a/alarms": `{}`} {
		if out, err := reveal(source, body); out != nil || mapError(err).status != 404 {
			t.Errorf("%s %s: %+v %v", source, body, out, err)
		}
	}
}
