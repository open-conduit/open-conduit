package conformance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode"

	"github.com/open-conduit/open-conduit/extension"
)

// WritableSecretProvider is a secret provider with its write side
// (extension.SecretWriter), as the host reaches it: in process, or over
// the wire through sdktest.Host.SecretProvider.
type WritableSecretProvider interface {
	extension.SecretProvider
	extension.SecretWriter
}

// SecretWriterFactory returns a fresh provider serving scheme, holding
// nothing yet, for one case.
type SecretWriterFactory func(t testing.TB) (p WritableSecretProvider, scheme string)

// SecretWriterCase is one case of a writable secret provider: what it
// stores, it serves back through the reference it returned, and only that,
// and it never replaces or deletes what another store owner stored.
type SecretWriterCase struct {
	Name  string
	Check func(testing.TB, SecretWriterFactory) error
}

// SecretWriterCases are the shared cases a writable secret provider must
// pass, whatever it stores into.
func SecretWriterCases() []SecretWriterCase {
	ctx := context.Background()
	// owner is the store identity every case writes as, unless it says.
	const owner, other = "store-0001", "store-0002"
	storeAs := func(p WritableSecretProvider, who, scheme, name, value string) (string, error) {
		ref, err := p.Store(ctx, extension.SecretWrite{Scheme: scheme, Name: name, Value: value, Owner: who})
		switch {
		case err != nil:
			return "", fmt.Errorf("store %s: %v", name, err)
		case ref == "":
			return "", fmt.Errorf("store %s answered no reference", name)
		case len(ref) > 1024 || strings.IndexFunc(ref, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0:
			return "", fmt.Errorf("store %s answered a reference that is not one token of at most 1024 bytes", name)
		case strings.Contains(ref, value):
			return "", fmt.Errorf("store %s answered a reference that carries the value", name)
		}
		return ref, nil
	}
	store := func(p WritableSecretProvider, scheme, name, value string) (string, error) {
		return storeAs(p, owner, scheme, name, value)
	}
	unowned := func(err error) bool {
		var refused *extension.SecretRefusal
		return errors.As(err, &refused) && refused.Code == extension.SecretUnowned
	}
	serves := func(p WritableSecretProvider, scheme, ref, want string) error {
		v, err := p.Serve(ctx, extension.SecretRequest{Scheme: scheme, Reference: ref})
		if err != nil || v != want {
			return fmt.Errorf("serving the stored reference answered %q, %v; want the stored value", v, err)
		}
		return nil
	}
	return []SecretWriterCase{
		{"stored_is_served", func(t testing.TB, f SecretWriterFactory) error {
			p, scheme := f(t)
			ref, err := store(p, scheme, "app-token", "s3cr3t-one")
			if err != nil {
				return err
			}
			return serves(p, scheme, ref, "s3cr3t-one")
		}},
		{"replaced_is_served", func(t testing.TB, f SecretWriterFactory) error {
			p, scheme := f(t)
			if _, err := store(p, scheme, "app-token", "s3cr3t-one"); err != nil {
				return err
			}
			ref, err := store(p, scheme, "app-token", "s3cr3t-two")
			if err != nil {
				return err
			}
			return serves(p, scheme, ref, "s3cr3t-two")
		}},
		{"names_kept_apart", func(t testing.TB, f SecretWriterFactory) error {
			p, scheme := f(t)
			a, err := store(p, scheme, "first", "value-a")
			if err != nil {
				return err
			}
			b, err := store(p, scheme, "second", "value-b")
			if err != nil {
				return err
			}
			if a == b {
				return fmt.Errorf("two names were stored under one reference")
			}
			if err := serves(p, scheme, a, "value-a"); err != nil {
				return err
			}
			return serves(p, scheme, b, "value-b")
		}},
		{"deleted_is_refused", func(t testing.TB, f SecretWriterFactory) error {
			p, scheme := f(t)
			ref, err := store(p, scheme, "app-token", "s3cr3t-one")
			if err != nil {
				return err
			}
			if err := p.Delete(ctx, extension.SecretDelete{Scheme: scheme, Reference: ref, Owner: owner}); err != nil {
				return fmt.Errorf("delete: %v", err)
			}
			v, err := p.Serve(ctx, extension.SecretRequest{Scheme: scheme, Reference: ref})
			var refused *extension.SecretRefusal
			if v != "" || !errors.As(err, &refused) || !extension.ValidSecretCode(refused.Code) {
				return fmt.Errorf("a deleted reference answered %q, %v; want a refusal with a safe code", v, err)
			}
			if err := p.Delete(ctx, extension.SecretDelete{Scheme: scheme, Reference: ref, Owner: owner}); err != nil {
				return fmt.Errorf("deleting what is already gone: %v", err)
			}
			return nil
		}},
		{"other_owner_refused", func(t testing.TB, f SecretWriterFactory) error {
			p, scheme := f(t)
			ref, err := store(p, scheme, "app-token", "s3cr3t-one")
			if err != nil {
				return err
			}
			if _, err := p.Store(ctx, extension.SecretWrite{Scheme: scheme, Name: "app-token", Value: "s3cr3t-two", Owner: other}); !unowned(err) {
				return fmt.Errorf("another owner's write of the same name answered %v; want a refusal %s", err, extension.SecretUnowned)
			}
			if err := p.Delete(ctx, extension.SecretDelete{Scheme: scheme, Reference: ref, Owner: other}); !unowned(err) {
				return fmt.Errorf("another owner's delete answered %v; want a refusal %s", err, extension.SecretUnowned)
			}
			return serves(p, scheme, ref, "s3cr3t-one")
		}},
	}
}

// RunSecretWriter runs SecretWriterCases against providers factory makes.
func RunSecretWriter(t *testing.T, factory SecretWriterFactory) {
	t.Helper()
	for _, c := range SecretWriterCases() {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Check(t, factory); err != nil {
				t.Fatal(err)
			}
		})
	}
}
