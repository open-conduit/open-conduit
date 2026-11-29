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
// reference but keeps nothing: the negative control.
type memoryVault struct {
	mu       sync.Mutex
	values   map[string]string
	ignoring bool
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
	if !v.ignoring {
		v.values[ref] = w.Value
	}
	return ref, nil
}

func (v *memoryVault) Delete(_ context.Context, r extension.SecretRequest) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.values, r.Reference)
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
		return vaultHost(t, &memoryVault{values: map[string]string{}})
	})
}

// A provider that answers a write without keeping it fails the shared
// cases.
func TestIgnoringSecretWriterFails(t *testing.T) {
	failed := false
	for _, c := range conformance.SecretWriterCases() {
		if c.Check(t, func(t testing.TB) (conformance.WritableSecretProvider, string) {
			return vaultHost(t, &memoryVault{values: map[string]string{}, ignoring: true})
		}) != nil {
			failed = true
		}
	}
	if !failed {
		t.Fatal("a provider that ignores writes passed the secret writer suite")
	}
}

// A provider that only reads answers secret.store as not found.
func TestReadOnlySecretProviderRefusesStore(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest(), Secrets: map[string]extension.SecretProvider{"acme-vault": readOnly{}}}
	ext.Manifest.Provides.SecretSchemes = []protocol.SecretSchemeDecl{{Scheme: "acme-vault"}}
	h := sdktest.New(t, ext)
	if _, err := h.StoreSecret(context.Background(), "acme-vault", "x", "y", nil); err == nil {
		t.Fatal("a provider with no write side stored a value")
	}
}

type readOnly struct{}

func (readOnly) Serve(context.Context, extension.SecretRequest) (string, error) { return "v", nil }
