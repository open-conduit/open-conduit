package conformance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// AccountFixture is an executor that tells which account a binding signs in
// with (extension.AccountExecutor).
type AccountFixture struct {
	Executor extension.Executor
	// Binding is a binding with a credential, and Replaced the same one with
	// that credential replaced by another account's.
	Binding, Replaced extension.AccountRequest
	// Credentials are the values in either request that are secret.
	Credentials []string
}

// CheckAccount verifies, for an executor that tells its bindings' accounts:
//
//   - the same binding has the same ID each time, and one whose credential was
//     replaced has another;
//   - an ID depends on the host's key, so it can't be checked against a guess
//     at the credential, as a plain hash of one could;
//   - nothing it gives holds a credential or part of one;
//   - what it gives may be recorded and shown (extension.Account.Valid).
func CheckAccount(f AccountFixture) error {
	x, ok := f.Executor.(extension.AccountExecutor)
	if !ok {
		return errors.New("the executor doesn't tell its bindings' accounts")
	}
	ask := func(r extension.AccountRequest, key string) (extension.Account, error) {
		r.Key = []byte(key)
		a, err := x.Account(context.Background(), r)
		if err != nil {
			return a, err
		}
		if !a.Valid() {
			return a, fmt.Errorf("account %+v can't be recorded and shown", a)
		}
		for _, c := range f.Credentials {
			for _, field := range []string{a.ID, a.Name, a.Agent, a.Class} {
				if leaks(field, c) {
					return a, errors.New("an account holds a credential, or part of one")
				}
			}
		}
		return a, nil
	}
	first, err := ask(f.Binding, "one host's key")
	if err != nil {
		return err
	}
	again, err := ask(f.Binding, "one host's key")
	if err != nil {
		return err
	}
	if again != first {
		return fmt.Errorf("the same binding's account is %+v, then %+v", first, again)
	}
	other, err := ask(f.Binding, "another host's key")
	if err != nil {
		return err
	}
	if other.ID == first.ID {
		return errors.New("the ID doesn't depend on the host's key")
	}
	replaced, err := ask(f.Replaced, "one host's key")
	if err != nil {
		return err
	}
	if replaced.ID == first.ID {
		return errors.New("the ID is the same once the credential is replaced")
	}
	return nil
}

// leaks reports whether s holds eight characters of credential in a row.
func leaks(s, credential string) bool {
	const part = 8
	if len(credential) < part {
		return credential != "" && strings.Contains(s, credential)
	}
	for i := 0; i+part <= len(credential); i++ {
		if strings.Contains(s, credential[i:i+part]) {
			return true
		}
	}
	return false
}

// RunAccount runs CheckAccount as a test.
func RunAccount(t *testing.T, f AccountFixture) {
	t.Helper()
	if err := CheckAccount(f); err != nil {
		t.Fatal(err)
	}
}
