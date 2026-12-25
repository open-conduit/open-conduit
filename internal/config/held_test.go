package config

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// countingKeyring is a keyring in memory that counts its reads. With gate
// set, a read takes its value and then waits for gate to be closed.
type countingKeyring struct {
	mu     sync.Mutex
	values map[string]string
	gets   int
	gate   chan struct{}
}

func (k *countingKeyring) Get(_, name string) (string, error) {
	k.mu.Lock()
	k.gets++
	v, ok := k.values[name]
	gate := k.gate
	k.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if !ok {
		return "", errors.New("no such item")
	}
	return v, nil
}

func (k *countingKeyring) Set(_ context.Context, _, name, value string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.values[name] = value
	return nil
}

func (k *countingKeyring) Remove(_ context.Context, _, name string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.values, name)
	return nil
}

func (k *countingKeyring) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.gets
}

func heldFixture(t *testing.T) (*Resolver, *SecretStore, *countingKeyring, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	k := &countingKeyring{values: map[string]string{"hook": "one"}}
	cache := &SecretCache{Now: func() time.Time { return now }}
	file := filepath.Join(t.TempDir(), "secrets.json")
	return &Resolver{Keyring: k, SecretsFile: file, Cache: cache}, &SecretStore{Keyring: k, File: file, Cache: cache}, k, &now
}

func resolves(t *testing.T, r *Resolver, ref, want string) {
	t.Helper()
	if v, err := r.Resolve(context.Background(), ref); err != nil || v != want {
		t.Fatalf("%s: %q, %v, want %q", ref, v, err, want)
	}
}

// A thousand checks of a delivery's signature read the keyring once, and
// again once the answer is a minute old. A missing secret is asked for again
// after ten seconds.
func TestHeldResolverAsksTheKeyringOnceAMinute(t *testing.T) {
	r, _, k, now := heldFixture(t)
	held := r.For("github").Held()
	for range 1000 {
		resolves(t, held, "keyring:hook", "one")
	}
	if k.count() != 1 {
		t.Fatalf("%d keyring reads for 1000 checks, want 1", k.count())
	}
	k.values["hook"] = "changed outside"
	*now = now.Add(DefaultSecretTTL - time.Second)
	resolves(t, held, "keyring:hook", "one")
	*now = now.Add(time.Second)
	resolves(t, held, "keyring:hook", "changed outside")
	if k.count() != 2 {
		t.Fatalf("%d keyring reads, want 2", k.count())
	}
	for range 20 {
		if _, err := held.Resolve(context.Background(), "keyring:gone"); SecretCode(err) != "keyring_unavailable" {
			t.Fatalf("a missing secret: %v", err)
		}
	}
	if k.count() != 3 {
		t.Fatalf("%d keyring reads after 20 failures, want 3", k.count())
	}
	*now = now.Add(DefaultSecretFailureTTL)
	_, _ = held.Resolve(context.Background(), "keyring:gone")
	if k.count() != 4 {
		t.Fatal("a failure outlived its lifetime")
	}
}

// Only a check of a delivery is answered from what is held: a cmd: reference
// that mints a token still mints one for each run, and doctor asks afresh.
func TestOnlyAHeldResolverIsAnsweredFromTheCache(t *testing.T) {
	r, _, _, _ := heldFixture(t)
	minted := filepath.Join(t.TempDir(), "minted")
	ref := "cmd:echo x >> '" + minted + "'; wc -l < '" + minted + "' | tr -d ' '"
	resolves(t, r.For("github").Held(), ref, "1")
	resolves(t, r.For("github").Held(), ref, "1")
	resolves(t, r.For("github"), ref, "2")
	resolves(t, r, ref, "3")
	resolves(t, r.For("github").Held().Fresh(), ref, "4")
	resolves(t, r.For("github").Held(), ref, "1")
	// A policy that refuses the scheme refuses it whatever is held.
	refused := r.For("github").Held()
	refused.Policy = &Policy{SecretSchemes: []string{"env"}}
	if _, err := refused.Resolve(context.Background(), ref); SecretCode(err) != PolicyDenied {
		t.Fatalf("a refused scheme was answered from the cache: %v", err)
	}
}

// A stored: reference that reads a provider is never older than one
// lifetime: the provider's own entry isn't read beneath it.
func TestHeldStoredReferenceIsNoOlderThanOneLifetime(t *testing.T) {
	p := &countingProvider{}
	now, records := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC), 0
	r := cachedResolver(p, &now, &records)
	r.Stored = func(context.Context, string) (string, error) { return "vault:kv/hook", nil }
	resolves(t, r.For("github"), "vault:kv/hook", "v-kv/hook")
	now = now.Add(DefaultSecretTTL - time.Second)
	resolves(t, r.For("github").Held(), "stored:hook", "v-kv/hook")
	if p.count() != 2 {
		t.Fatalf("%d provider calls, want 2: the held answer was made from one %s old", p.count(), DefaultSecretTTL-time.Second)
	}
}

// Every write through the store drops what is held for the name, by each
// reference that reads it.
func TestAStoreWriteTakesEffectAtOnce(t *testing.T) {
	ctx := context.Background()
	r, store, k, _ := heldFixture(t)
	held := r.For("github").Held()
	resolves(t, held, "keyring:hook", "one")
	resolves(t, held, "stored:hook", "one")
	if _, _, err := store.Set(ctx, "hook", "two", StoreKeyring); err != nil {
		t.Fatal(err)
	}
	resolves(t, held, "keyring:hook", "two")
	resolves(t, held, "stored:hook", "two")
	if _, _, err := store.Set(ctx, "hook", "three", StoreFile); err != nil {
		t.Fatal(err)
	}
	resolves(t, held, "file:hook", "three")
	resolves(t, held, "stored:hook", "three")
	if err := store.Remove(ctx, "hook", StoreFile); err != nil {
		t.Fatal(err)
	}
	resolves(t, held, "stored:hook", "two")
	if _, err := held.Resolve(ctx, "file:hook"); err == nil {
		t.Fatal("a removed secret still resolves")
	}
	if err := store.Remove(ctx, "hook", StoreKeyring); err != nil {
		t.Fatal(err)
	}
	if _, err := held.Resolve(ctx, "keyring:hook"); err == nil {
		t.Fatal("a removed secret still resolves")
	}
	// One written by another process, such as the CLI, is dropped once the
	// daemon is told.
	k.values["hook"] = "four"
	store.Forget("hook")
	resolves(t, held, "keyring:hook", "four")
}

// A read that began before a write answers whoever already waits for it, and
// nobody who asks after the write.
func TestAReadFromBeforeAWriteAnswersNoLaterCheck(t *testing.T) {
	for name, change := range map[string]func(*SecretStore){
		"a write":  func(s *SecretStore) { _, _, _ = s.Set(context.Background(), "hook", "two", StoreKeyring) },
		"an apply": func(s *SecretStore) { _ = s.Keyring.Set(context.Background(), "", "hook", "two"); s.Cache.Reset() },
	} {
		r, store, k, _ := heldFixture(t)
		held := r.For("github").Held()
		gate := make(chan struct{})
		k.gate = gate
		before := make(chan string)
		go func() {
			v, _ := held.Resolve(context.Background(), "keyring:hook")
			before <- v
		}()
		for k.count() == 0 {
			time.Sleep(time.Microsecond)
		}
		k.mu.Lock()
		k.gate = nil
		k.mu.Unlock()
		change(store)
		resolves(t, held, "keyring:hook", "two")
		close(gate)
		if v := <-before; v != "one" {
			t.Fatalf("%s: the earlier check got %q", name, v)
		}
		resolves(t, held, "keyring:hook", "two")
	}
}
