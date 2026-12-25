package conformance_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/extension"
)

type accountExecutor struct {
	reference.Executor
	account func(extension.AccountRequest) extension.Account
}

func (e *accountExecutor) Account(_ context.Context, r extension.AccountRequest) (extension.Account, error) {
	return e.account(r), nil
}

func accountFixture(account func(extension.AccountRequest) extension.Account) conformance.AccountFixture {
	return conformance.AccountFixture{
		Executor:    &accountExecutor{account: account},
		Binding:     extension.AccountRequest{Secrets: map[string]string{"KEY": "sk-first-credential"}},
		Replaced:    extension.AccountRequest{Secrets: map[string]string{"KEY": "sk-second-credential"}},
		Credentials: []string{"sk-first-credential", "sk-second-credential"},
	}
}

func TestAccountReference(t *testing.T) {
	conformance.RunAccount(t, accountFixture(func(r extension.AccountRequest) extension.Account {
		return extension.Account{ID: r.ID(r.Secrets["KEY"]), Name: "KEY"}
	}))
}

func TestAccountNegativeControls(t *testing.T) {
	calls := 0
	for name, account := range map[string]func(extension.AccountRequest) extension.Account{
		"gives a plain hash": func(r extension.AccountRequest) extension.Account {
			h := sha256.Sum256([]byte(r.Secrets["KEY"]))
			return extension.Account{ID: hex.EncodeToString(h[:])}
		},
		"names the credential": func(r extension.AccountRequest) extension.Account {
			return extension.Account{ID: r.ID(r.Secrets["KEY"]), Name: "key …" + r.Secrets["KEY"][8:]}
		},
		"misses a replaced credential": func(r extension.AccountRequest) extension.Account {
			return extension.Account{ID: r.ID("KEY"), Name: "KEY"}
		},
		"changes its answer": func(r extension.AccountRequest) extension.Account {
			calls++
			return extension.Account{ID: r.ID(r.Secrets["KEY"], string(rune('a'+calls)))}
		},
		"gives no ID": func(extension.AccountRequest) extension.Account { return extension.Account{Name: "KEY"} },
	} {
		if err := conformance.CheckAccount(accountFixture(account)); err == nil {
			t.Errorf("an executor that %s passed", name)
		}
	}
	if err := conformance.CheckAccount(conformance.AccountFixture{Executor: &reference.Executor{}}); err == nil {
		t.Error("an executor that tells no account passed")
	}
}
