package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// vault is a writable provider in memory. answer, when set, replaces what
// Store answers; fail makes every write fail with that error.
type vault struct {
	mu     sync.Mutex
	values map[string]string
	answer string
	fail   error
	config json.RawMessage
	owner  string
}

func (v *vault) Serve(_ context.Context, r extension.SecretRequest) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if val, ok := v.values[r.Reference]; ok {
		return val, nil
	}
	return "", &extension.SecretRefusal{Code: "not_found"}
}

func (v *vault) Store(_ context.Context, w extension.SecretWrite) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.fail != nil {
		return "", v.fail
	}
	v.config, v.owner = w.Config, w.Owner
	ref := "kv/" + w.Name
	v.values[ref] = w.Value
	if v.answer != "" {
		return v.answer, nil
	}
	return ref, nil
}

func (v *vault) Delete(_ context.Context, r extension.SecretDelete) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.fail != nil {
		return v.fail
	}
	delete(v.values, r.Reference)
	return nil
}

func (v *vault) set(ref, value string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.values[ref] = value
}

func fixedOwner(context.Context) (string, error) { return "store-0001", nil }

func storeWith(v extension.SecretProvider, policy *Policy, cache *SecretCache) *SecretStore {
	return &SecretStore{Policy: policy, Cache: cache, Owner: fixedOwner, Providers: func(scheme string) (extension.SecretProvider, string, bool) {
		return v, "vault", scheme == "vault"
	}}
}

// Provide stores through the package and answers its reference; every
// failure is a safe code, never the package's text or the value.
func TestSecretStoreProvide(t *testing.T) {
	ctx := context.Background()
	v := &vault{values: map[string]string{}}
	s := storeWith(v, nil, nil)
	ref, err := s.Provide(ctx, "vault", "api", "s3cr3t", json.RawMessage(`{"mount":"kv"}`))
	if err != nil || ref != "vault:kv/api" || v.values["kv/api"] != "s3cr3t" || string(v.config) != `{"mount":"kv"}` || v.owner != "store-0001" {
		t.Fatalf("%q %v %+v", ref, err, v)
	}
	if err = s.Unprovide(ctx, ref); err != nil || len(v.values) != 0 {
		t.Fatalf("unprovide: %v %+v", err, v.values)
	}
	refusal := func(err error) string {
		var r *StoreRefusal
		if errors.As(err, &r) {
			return r.Code
		}
		return ""
	}
	for name, c := range map[string]struct {
		store *SecretStore
		code  string
	}{
		"refused":      {storeWith(&vault{values: map[string]string{}, fail: &extension.SecretRefusal{Code: "denied"}}, nil, nil), "denied"},
		"unsafe code":  {storeWith(&vault{values: map[string]string{}, fail: &extension.SecretRefusal{Code: "denied: s3cr3t"}}, nil, nil), "provider_refused"},
		"failed":       {storeWith(&vault{values: map[string]string{}, fail: errors.New("vault said s3cr3t")}, nil, nil), "provider_failed"},
		"no reference": {storeWith(&vault{values: map[string]string{}, answer: "has space"}, nil, nil), "invalid_reference"},
		"not running":  {&SecretStore{}, "provider_unavailable"},
		"read only":    {storeWith(funcProvider(func(context.Context, extension.SecretRequest) (string, error) { return "", nil }), nil, nil), "provider_read_only"},
	} {
		_, err := c.store.Provide(ctx, "vault", "api", "s3cr3t", nil)
		if got := refusal(err); got != c.code || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: %v, want %s", name, err, c.code)
		}
	}
	if _, err := s.Provide(ctx, "vault", "Bad Name", "v", nil); !errors.Is(err, ErrSecretName) {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := s.Provide(ctx, "vault", "api", "", nil); !errors.Is(err, ErrSecretValue) {
		t.Fatalf("empty value: %v", err)
	}
}

// A provider that hangs is cut off at the store's timeout.
func TestSecretStoreProvideTimesOut(t *testing.T) {
	hang := &hangingWriter{}
	s := &SecretStore{Timeout: time.Millisecond, Owner: fixedOwner, Providers: func(string) (extension.SecretProvider, string, bool) { return hang, "vault", true }}
	_, err := s.Provide(context.Background(), "vault", "api", "v", nil)
	var r *StoreRefusal
	if !errors.As(err, &r) || r.Code != "timeout" {
		t.Fatalf("%v", err)
	}
}

type hangingWriter struct{}

func (hangingWriter) Serve(context.Context, extension.SecretRequest) (string, error) { return "", nil }
func (hangingWriter) Store(ctx context.Context, _ extension.SecretWrite) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}
func (hangingWriter) Delete(ctx context.Context, _ extension.SecretDelete) error {
	<-ctx.Done()
	return ctx.Err()
}

// The daemon policy's schemes hold for writes: one that allows only a
// provider refuses a write to the keyring or the file, explicit or by
// default, and one that doesn't allow the provider refuses it.
func TestSecretStorePolicy(t *testing.T) {
	ctx := context.Background()
	only := mustPolicy(t, `{"version":1,"secret_schemes":["vault"]}`)
	v := &vault{values: map[string]string{}}
	s := storeWith(v, only, nil)
	s.File, s.Keyring = filepath.Join(t.TempDir(), "secrets.json"), recordingKeyring{}
	for _, store := range []string{"", StoreKeyring, StoreFile} {
		if _, _, err := s.Set(ctx, "api", "v", store); !errors.Is(err, ErrStorePolicy) {
			t.Errorf("store %q: %v", store, err)
		}
	}
	if _, err := s.Provide(ctx, "vault", "api", "v", nil); err != nil {
		t.Fatal(err)
	}
	s.Policy = mustPolicy(t, `{"version":1,"secret_schemes":["keyring"]}`)
	if _, err := s.Provide(ctx, "vault", "api", "v", nil); !errors.Is(err, ErrStorePolicy) {
		t.Fatalf("provider the policy doesn't allow: %v", err)
	}
	if err := s.Unprovide(ctx, "vault:kv/api"); !errors.Is(err, ErrStorePolicy) {
		t.Fatalf("removal the policy doesn't allow: %v", err)
	}
	// A default write goes to the one local store the policy allows.
	s.Policy = mustPolicy(t, `{"version":1,"secret_schemes":["file"]}`)
	if ref, fellBack, err := s.Set(ctx, "api", "v", ""); err != nil || ref != "file:api" || fellBack {
		t.Fatalf("file only: %s %v %v", ref, fellBack, err)
	}
	// A file the policy leaves out isn't read, so a name it holds doesn't
	// keep a default write there or shadow an explicit one.
	s.Policy = mustPolicy(t, `{"version":1,"secret_schemes":["keyring"]}`)
	for _, store := range []string{"", StoreKeyring} {
		if ref, _, err := s.Set(ctx, "api", "v", store); err != nil || ref != "keyring:api" {
			t.Fatalf("store %q, a name the file holds, with the file not allowed: %s %v", store, ref, err)
		}
	}
	if ref, _, err := s.Set(ctx, "other", "v", ""); err != nil || ref != "keyring:other" {
		t.Fatalf("keyring only: %s %v", ref, err)
	}
}

// A write drops what the cache holds for the reference, for every
// consumer, so the next resolution asks the provider again.
func TestSecretStoreWriteInvalidatesCache(t *testing.T) {
	ctx := context.Background()
	v := &vault{values: map[string]string{"kv/api": "old"}}
	cache := &SecretCache{}
	providers := func(scheme string) (extension.SecretProvider, string, bool) { return v, "vault", scheme == "vault" }
	r := &Resolver{Providers: providers, Cache: cache}
	for _, consumer := range []string{"github", "slack"} {
		if got, err := r.For(consumer).Resolve(ctx, "vault:kv/api"); err != nil || got != "old" {
			t.Fatalf("%s: %q %v", consumer, got, err)
		}
	}
	v.set("kv/api", "changed-elsewhere")
	if got, _ := r.For("github").Resolve(ctx, "vault:kv/api"); got != "old" {
		t.Fatalf("cache not in use: %q", got)
	}
	s := &SecretStore{Providers: providers, Cache: cache, Owner: fixedOwner}
	if _, err := s.Provide(ctx, "vault", "api", "new", nil); err != nil {
		t.Fatal(err)
	}
	for _, consumer := range []string{"github", "slack"} {
		if got, _ := r.For(consumer).Resolve(ctx, "vault:kv/api"); got != "new" {
			t.Fatalf("%s resolved %q after the write", consumer, got)
		}
	}
}

// stored: reads the secrets file, then the provider reference the store
// wrote the name to, then the keyring.
func TestStoredReadsAProviderStore(t *testing.T) {
	ctx := context.Background()
	v := &vault{values: map[string]string{"kv/api": "from-vault"}}
	file := filepath.Join(t.TempDir(), "secrets.json")
	kr := recordingKeyring{KeyringService + "/api": "from-keyring"}
	stored := map[string]string{"api": "vault:kv/api"}
	r := &Resolver{SecretsFile: file, Keyring: kr, Providers: func(scheme string) (extension.SecretProvider, string, bool) { return v, "vault", scheme == "vault" },
		Stored: func(_ context.Context, name string) (string, error) { return stored[name], nil }}
	if got, err := r.Resolve(ctx, "stored:api"); err != nil || got != "from-vault" {
		t.Fatalf("%q %v", got, err)
	}
	delete(stored, "api")
	if got, err := r.Resolve(ctx, "stored:api"); err != nil || got != "from-keyring" {
		t.Fatalf("without a provider record: %q %v", got, err)
	}
	stored["api"] = "vault:kv/api"
	if _, _, err := (&SecretStore{File: file}).Set(ctx, "api", "from-file", StoreFile); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Resolve(ctx, "stored:api"); err != nil || got != "from-file" {
		t.Fatalf("the file first: %q %v", got, err)
	}
	// A provider the policy doesn't allow is refused through stored: too,
	// rather than falling through to the keyring.
	r.SecretsFile = ""
	r.Policy = mustPolicy(t, `{"version":1,"secret_schemes":["keyring"]}`)
	if _, err := r.Resolve(ctx, "stored:api"); SecretCode(err) != PolicyDenied {
		t.Fatalf("policy: %v", err)
	}
	r.Policy = nil
	r.Stored = func(context.Context, string) (string, error) { return "", errors.New("store down") }
	if _, err := r.Resolve(ctx, "stored:api"); SecretCode(err) != "stored_unavailable" {
		t.Fatalf("record unreadable: %v", err)
	}
}

// ProviderOf names the scheme whose package a reference's value would be asked
// of, reading a stored: name's as Resolve does, and "" for one the host reads
// itself. It asks no package.
func TestProviderOf(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "secrets.json")
	if _, _, err := (&SecretStore{File: file}).Set(ctx, "both", "from-file", StoreFile); err != nil {
		t.Fatal(err)
	}
	stored := map[string]string{"api": "vault:kv/api", "both": "vault:kv/both"}
	r := &Resolver{SecretsFile: file, Providers: func(string) (extension.SecretProvider, string, bool) {
		t.Fatal("asked for the provider")
		return nil, "", false
	}, Stored: func(_ context.Context, name string) (string, error) { return stored[name], nil }}
	for ref, want := range map[string]string{
		"vault:kv/x": "vault", "env:KEY": "", "keyring:api": "", "file:api": "", "": "", "not a reference": "",
		"stored:api": "vault", "stored:both": "", "stored:other": "",
	} {
		if got := r.ProviderOf(ctx, ref); got != want {
			t.Errorf("%q: %q, want %q", ref, got, want)
		}
	}
	// Without a secrets file, only the store's record says.
	r.SecretsFile = filepath.Join(t.TempDir(), "none.json")
	if got := r.ProviderOf(ctx, "stored:both"); got != "vault" {
		t.Errorf("with no secrets file: %q", got)
	}
}

// stored: reads only the stores the policy allows: one allowing only a
// provider reads neither the secrets file nor the keyring, whatever they
// hold.
func TestStoredSkipsStoresThePolicyLeavesOut(t *testing.T) {
	ctx := context.Background()
	v := &vault{values: map[string]string{"kv/api": "from-vault"}}
	file := filepath.Join(t.TempDir(), "secrets.json")
	if _, _, err := (&SecretStore{File: file}).Set(ctx, "api", "from-file", StoreFile); err != nil {
		t.Fatal(err)
	}
	kr := recordingKeyring{KeyringService + "/api": "from-keyring", KeyringService + "/other": "from-keyring"}
	stored := map[string]string{"api": "vault:kv/api"}
	r := &Resolver{SecretsFile: file, Keyring: kr, Providers: func(scheme string) (extension.SecretProvider, string, bool) { return v, "vault", scheme == "vault" },
		Stored: func(_ context.Context, name string) (string, error) { return stored[name], nil }}
	resolve := func(policy, ref string) (string, string) {
		t.Helper()
		r.Policy = mustPolicy(t, policy)
		got, err := r.Resolve(ctx, ref)
		return got, SecretCode(err)
	}
	// Negative control: allowing every store, the file comes first.
	if got, code := resolve(`{"version":1,"secret_schemes":["file","keyring","vault"]}`, "stored:api"); got != "from-file" {
		t.Fatalf("every store allowed: %q %s", got, code)
	}
	if got, code := resolve(`{"version":1,"secret_schemes":["vault"]}`, "stored:api"); got != "from-vault" {
		t.Fatalf("only the provider: %q %s", got, code)
	}
	if got, code := resolve(`{"version":1,"secret_schemes":["vault"]}`, "stored:other"); code != "stored_missing" {
		t.Fatalf("only the provider read the keyring: %q %s", got, code)
	}
	if got, code := resolve(`{"version":1,"secret_schemes":["keyring"]}`, "stored:other"); got != "from-keyring" {
		t.Fatalf("the keyring allowed: %q %s", got, code)
	}
	// Listing stored grants both local stores to stored:, as it always has.
	if got, code := resolve(`{"version":1,"secret_schemes":["stored"]}`, "stored:other"); got != "from-keyring" {
		t.Fatalf("stored listed, the keyring: %q %s", got, code)
	}
	if got, code := resolve(`{"version":1,"secret_schemes":["stored","vault"]}`, "stored:api"); got != "from-file" {
		t.Fatalf("stored listed, the file: %q %s", got, code)
	}
	// A secrets file the policy leaves out isn't even opened.
	if err := os.WriteFile(file, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, code := resolve(`{"version":1,"secret_schemes":["vault"]}`, "stored:api"); got != "from-vault" {
		t.Fatalf("an unreadable file the policy leaves out: %q %s", got, code)
	}
	if _, code := resolve(`{"version":1,"secret_schemes":["file","vault"]}`, "stored:api"); code != "file_invalid" {
		t.Fatalf("an unreadable file the policy allows: %s", code)
	}
}

// A policy listing stored lets a write that names no store go to the
// keyring or the file, as stored: reads them, while a write naming one
// still needs its scheme.
func TestSecretStoreStoredGrant(t *testing.T) {
	ctx := context.Background()
	s := &SecretStore{File: filepath.Join(t.TempDir(), "secrets.json"), Keyring: recordingKeyring{}, Policy: mustPolicy(t, `{"version":1,"secret_schemes":["env","stored"]}`)}
	if ref, _, err := s.Set(ctx, "api", "v", ""); err != nil || ref != "keyring:api" {
		t.Fatalf("default write: %s %v", ref, err)
	}
	for _, store := range []string{StoreKeyring, StoreFile} {
		if _, _, err := s.Set(ctx, "api", "v", store); !errors.Is(err, ErrStorePolicy) {
			t.Fatalf("write naming %s: %v", store, err)
		}
	}
}

// A provider's store checks its config when the configuration is validated,
// not when the first secret is written. A stored generation is left as it is.
func TestSecretStoreConfigIsChecked(t *testing.T) {
	reg := Registry{SecretSchemes: map[string]string{"vault": "vault"}, WritableSecretSchemes: map[string]bool{"vault": true},
		SecretStoreConfig: map[string]func(json.RawMessage) error{"vault": func(raw json.RawMessage) error {
			if strings.Contains(string(raw), "prefx") {
				return extension.Invalid("/prefx", "unknown_field", "unknown field")
			}
			return nil
		}}}
	doc := func(field string) []byte {
		return []byte(`{"version":1,"settings":{"secret_store":{"scheme":"vault","config":{"` + field + `":"prod/"}}},"connections":[],"scopes":[{"id":"root","name":"Root"}]}`)
	}
	if _, err := Validate(doc("prefix"), reg); err != nil {
		t.Fatal(err)
	}
	_, err := Validate(doc("prefx"), reg)
	if d := diagnostics(t, err); len(d) != 1 || d[0].Path != "settings/secret_store/config/prefx" {
		t.Fatalf("%+v", d)
	}
	if _, err = ValidateStored(doc("prefx"), reg); err != nil {
		t.Fatalf("a stored generation: %v", err)
	}
}
