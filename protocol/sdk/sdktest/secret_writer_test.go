package sdktest_test

import (
	"context"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// memoryVault is a writable secret provider holding values in memory, the
// fake a package author starts from. ignoring answers every write with a
// reference but keeps nothing, and careless replaces and deletes whoever
// stored a value: the negative controls.
type memoryVault struct {
	mu       sync.Mutex
	values   map[string]string
	owners   map[string]string
	ignoring bool
	careless bool
}

func (v *memoryVault) Serve(_ context.Context, r extension.SecretRequest) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	val, ok := v.values[r.Reference]
	if !ok {
		return "", &extension.SecretRefusal{Code: "not_found"}
	}
	return val, nil
}

func (v *memoryVault) Store(_ context.Context, w extension.SecretWrite) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	ref := "kv/open-conduit/" + w.Name
	if o, ok := v.owners[ref]; ok && o != w.Owner && !v.careless {
		return "", &extension.SecretRefusal{Code: extension.SecretUnowned}
	}
	if !v.ignoring {
		v.values[ref], v.owners[ref] = w.Value, w.Owner
	}
	return ref, nil
}

func (v *memoryVault) Delete(_ context.Context, d extension.SecretDelete) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if o, ok := v.owners[d.Reference]; ok && o != d.Owner && !v.careless {
		return &extension.SecretRefusal{Code: extension.SecretUnowned}
	}
	delete(v.values, d.Reference)
	delete(v.owners, d.Reference)
	return nil
}

func vaultHost(t testing.TB, v *memoryVault) (conformance.WritableSecretProvider, string) {
	ext := &sdk.Extension{Manifest: manifest(), Secrets: map[string]extension.SecretProvider{"acme-vault": v}}
	ext.Manifest.Provides.SecretSchemes = []protocol.SecretSchemeDecl{{Scheme: "acme-vault", Writable: true}}
	return sdktest.New(t, ext).SecretProvider("acme-vault"), "acme-vault"
}

// A writable provider served over the wire passes the shared write cases.
func TestSecretWriterOverTheWire(t *testing.T) {
	conformance.RunSecretWriter(t, func(t testing.TB) (conformance.WritableSecretProvider, string) {
		return vaultHost(t, &memoryVault{values: map[string]string{}, owners: map[string]string{}})
	})
}

// A provider that answers a write without keeping it, or that replaces and
// deletes another owner's value, fails the shared cases.
func TestWeakenedSecretWritersFail(t *testing.T) {
	for name, v := range map[string]func() *memoryVault{
		"ignoring": func() *memoryVault {
			return &memoryVault{values: map[string]string{}, owners: map[string]string{}, ignoring: true}
		},
		"careless": func() *memoryVault {
			return &memoryVault{values: map[string]string{}, owners: map[string]string{}, careless: true}
		},
	} {
		failed := false
		for _, c := range conformance.SecretWriterCases() {
			if c.Check(t, func(t testing.TB) (conformance.WritableSecretProvider, string) { return vaultHost(t, v()) }) != nil {
				failed = true
			}
		}
		if !failed {
			t.Errorf("a %s provider passed the secret writer suite", name)
		}
	}
}

// A provider that only reads answers secret.store as not found.
func TestReadOnlySecretProviderRefusesStore(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest(), Secrets: map[string]extension.SecretProvider{"acme-vault": readOnly{}}}
	ext.Manifest.Provides.SecretSchemes = []protocol.SecretSchemeDecl{{Scheme: "acme-vault"}}
	h := sdktest.New(t, ext)
	if _, err := h.StoreSecret(context.Background(), protocol.SecretStoreParams{Scheme: "acme-vault", Name: "x", Value: "y", Owner: "o"}); err == nil {
		t.Fatal("a provider with no write side stored a value")
	}
}

type readOnly struct{}

func (readOnly) Serve(context.Context, extension.SecretRequest) (string, error) { return "v", nil }
