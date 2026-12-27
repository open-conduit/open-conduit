package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

const policyConfig = `{"version":1,"settings":{"concurrency":8},"connections":[],
 "scopes":[{"id":"root","name":"Root","secret_refs":{"token":"cmd:echo hunter2"}}]}`

func mustPolicy(t *testing.T, text string) *Policy {
	t.Helper()
	p, err := ParsePolicy([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func denied(t *testing.T, err error) map[string]string {
	t.Helper()
	var invalid *ValidationError
	if !errors.As(err, &invalid) {
		t.Fatalf("want diagnostics, got %v", err)
	}
	out := map[string]string{}
	for _, d := range invalid.Diagnostics {
		if d.Code == PolicyDenied {
			out[d.Path] = d.Message
		}
	}
	return out
}

func TestPolicyRefusesASchemeWithAPointerAndNeverEchoesTheReference(t *testing.T) {
	reg := Registry{Policy: mustPolicy(t, `{"version":1,"secret_schemes":["file"]}`)}
	_, err := Validate([]byte(policyConfig), reg)
	msg, ok := denied(t, err)["scopes/0/secret_refs/token"]
	if !ok {
		t.Fatalf("no policy_denied at the reference: %v", err)
	}
	if strings.Contains(err.Error(), "hunter2") || strings.Contains(msg, "echo") {
		t.Fatalf("diagnostic echoes the reference: %v", err)
	}
	// Negative control: without the policy the same document validates.
	if _, err := Validate([]byte(policyConfig), Registry{}); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyRefusesAStoredGenerationButClampsItsCeilings(t *testing.T) {
	scheme := Registry{Policy: mustPolicy(t, `{"version":1,"secret_schemes":["file"]}`)}
	if _, err := ValidateStored([]byte(policyConfig), scheme); len(denied(t, err)) != 1 {
		t.Fatalf("a stored generation with a refused scheme: %v", err)
	}
	ceiling := Registry{Policy: mustPolicy(t, `{"version":1,"limits":{"concurrency":2}}`)}
	if _, err := Validate([]byte(policyConfig), ceiling); denied(t, err)["settings/concurrency"] == "" {
		t.Fatalf("an apply above the ceiling: %v", err)
	}
	s, err := ValidateStored([]byte(policyConfig), ceiling)
	if err != nil {
		t.Fatal(err)
	}
	if s.Settings.Concurrency != 2 || s.Scopes["root"].Concurrency != 2 || len(s.PolicyClamps) != 1 {
		t.Fatalf("clamp: settings %d scope %d, %v", s.Settings.Concurrency, s.Scopes["root"].Concurrency, s.PolicyClamps)
	}
	if plain, _ := Validate([]byte(policyConfig), Registry{}); plain.Hash != s.Hash {
		t.Fatal("clamping changed the stored document's hash")
	}
}

// A ceiling on what a scope runs covers its finishing slots: an apply that
// would go over it is refused, and a stored generation runs within it.
func TestPolicyCeilingCoversFinishingSlots(t *testing.T) {
	config := []byte(`{"version":1,"settings":{"concurrency":8},"connections":[],
 "scopes":[{"id":"root","name":"Root","limits":{"concurrency":2,"finishing_slots":2}},{"id":"child","name":"Child","parent":"root"}]}`)
	for _, tc := range []struct{ ceiling, concurrency, slots, clamps int }{{4, 2, 2, 0}, {3, 2, 1, 1}, {1, 1, 0, 2}} {
		reg := Registry{Policy: mustPolicy(t, fmt.Sprintf(`{"version":1,"limits":{"scope_concurrency":%d}}`, tc.ceiling))}
		if _, err := Validate(config, reg); (err == nil) != (tc.clamps == 0) {
			t.Errorf("an apply under a ceiling of %d: %v", tc.ceiling, err)
		} else if tc.ceiling == 3 && denied(t, err)["scopes/0/limits/finishing_slots"] == "" {
			t.Errorf("an apply over a ceiling of %d doesn't name finishing_slots: %v", tc.ceiling, err)
		}
		s, err := ValidateStored(config, reg)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []domain.ID{"root", "child"} {
			if sc := s.Scopes[id]; sc.Concurrency != tc.concurrency || sc.FinishingSlots != tc.slots {
				t.Errorf("%s under a ceiling of %d runs %d and %d to finish, want %d and %d", id, tc.ceiling, sc.Concurrency, sc.FinishingSlots, tc.concurrency, tc.slots)
			}
		}
		if len(s.PolicyClamps) != tc.clamps {
			t.Errorf("under a ceiling of %d: %q, want %d", tc.ceiling, s.PolicyClamps, tc.clamps)
		}
	}
}

func TestPolicyCeilingLeavesAnUnwrittenDefaultValid(t *testing.T) {
	reg := Registry{Policy: mustPolicy(t, `{"version":1,"limits":{"concurrency":2,"job_concurrency":1}}`)}
	s, err := Validate([]byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"root","name":"Root"}]}`), reg)
	if err != nil {
		t.Fatal(err)
	}
	if s.Settings.Concurrency != 2 || s.Settings.JobConcurrency != 1 {
		t.Fatalf("defaults not held to the ceiling: %+v", s.Settings)
	}
}

func TestPolicyBudgetCantBeRemovedOrRaised(t *testing.T) {
	reg := Registry{Policy: mustPolicy(t, `{"version":1,"budgets":[{"unit":"usd","per":"all","max":10}]}`)}
	s, err := Validate([]byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"root","name":"Root"}]}`), reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Settings.Budgets) != 1 || s.Settings.Budgets[0].PinnedMax != 10 || s.Settings.Budgets[0].Max != 10 {
		t.Fatalf("a config without the budget: %+v", s.Settings.Budgets)
	}
	raised := `{"version":1,"settings":{"budgets":[{"unit":"usd","per":"all","max":50}]},"connections":[],"scopes":[{"id":"root","name":"Root"}]}`
	if _, err := Validate([]byte(raised), reg); denied(t, err)["settings/budgets/0/max"] == "" {
		t.Fatalf("a raised budget: %v", err)
	}
	stored, err := ValidateStored([]byte(raised), reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Settings.Budgets) != 1 || stored.Settings.Budgets[0].Max != 10 || stored.Settings.Budgets[0].PinnedMax != 10 {
		t.Fatalf("a stored raised budget: %+v", stored.Settings.Budgets)
	}
}

func TestPolicyKeepsAStricterConfigBudgetApartFromItsCeiling(t *testing.T) {
	reg := Registry{Policy: mustPolicy(t, `{"version":1,"budgets":[{"unit":"usd","per":"all","max":200}]}`)}
	s, err := Validate([]byte(`{"version":1,"settings":{"budgets":[{"unit":"usd","per":"all","max":10}]},"connections":[],"scopes":[{"id":"root","name":"Root"}]}`), reg)
	if err != nil {
		t.Fatal(err)
	}
	if b := s.Settings.Budgets; len(b) != 1 || b[0].Max != 10 || b[0].PinnedMax != 200 {
		t.Fatalf("budgets: %+v", b)
	}
}

// A policy's budget on each person is a ceiling on everyone's, whoever the config
// gives one of their own, and the policy can't be for one person alone.
func TestPolicyBudgetOnEachPersonIsEveryonesCeiling(t *testing.T) {
	reg := Registry{Policy: mustPolicy(t, `{"version":1,"budgets":[{"unit":"usd","per":"person","max":20}]}`)}
	doc := func(budgets string) []byte {
		return []byte(`{"version":1,"settings":{"budgets":[` + budgets + `]},"connections":[],"scopes":[{"id":"root","name":"Root"}]}`)
	}
	const alice, bob = `{"unit":"usd","per":"person","person":"github:alice","max":50}`, `{"unit":"usd","per":"person","person":"github:bob","max":5}`
	if _, err := Validate(doc(bob+","+alice), reg); denied(t, err)["settings/budgets/1/max"] == "" {
		t.Fatalf("one person's raised past it: %v", err)
	}
	s, err := ValidateStored(doc(bob+","+alice), reg)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range s.Settings.Budgets {
		got = append(got, fmt.Sprintf("%s %g/%g", b.Person, b.Max, b.PinnedMax))
	}
	if want := []string{"github:bob 5/20", "github:alice 20/20", " 20/20"}; !slices.Equal(got, want) {
		t.Fatalf("budgets %q, want %q", got, want)
	}
	if _, err := ParsePolicy([]byte(`{"version":1,"budgets":[` + bob + `]}`)); err == nil || !strings.Contains(err.Error(), "ceiling for everyone") {
		t.Fatalf("a policy for one person: %v", err)
	}
}

func TestPolicyFileReplaceableThroughItsDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(path, []byte(`{"version":1}`), 0o444); err != nil {
		t.Fatal(err)
	}
	if p, err := LoadPolicy(path); err != nil || !p.WritableByDaemon {
		t.Fatalf("a read-only file in a writable directory: %+v %v", p, err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if p, err := LoadPolicy(link); err != nil || !p.WritableByDaemon {
		t.Fatalf("a symlink in a writable directory: %+v %v", p, err)
	}
	for _, c := range []struct {
		sticky          bool
		dir, entry, uid uint32
		want            bool
	}{
		{true, 0, 0, 501, true},    // /tmp, someone else's file
		{true, 0, 501, 501, false}, // /tmp, our own file
		{true, 501, 0, 501, false}, // our sticky directory
		{true, 0, 7, 0, false},     // root ignores the sticky bit
		{false, 0, 0, 501, false},  // not sticky
	} {
		if got := stickyProtects(c.sticky, c.dir, c.entry, c.uid); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}

func TestPolicyExecutorsEntryTypesAndPassEnv(t *testing.T) {
	doc := `{"version":1,"settings":{},"connections":[],"scopes":[{"id":"root","name":"Root",
	 "bindings":[{"name":"b","executor":"shell","pass_env":["HOME"]}],
	 "extensions":[{"name":"e","type":"thing"}]}]}`
	reg := Registry{Executors: map[string]extension.Executor{}, Extensions: map[string]ExtensionType{},
		Policy: mustPolicy(t, `{"version":1,"executors":[],"entry_types":[],"pass_env":[]}`)}
	got := denied(t, func() error { _, err := Validate([]byte(doc), reg); return err }())
	for _, p := range []string{"scopes/0/bindings/0/executor", "scopes/0/bindings/0/pass_env/0", "scopes/0/extensions/0/type"} {
		if got[p] == "" {
			t.Errorf("no policy_denied at %s: %v", p, got)
		}
	}
}

func TestPolicyRefusesAnIncludedFolderWithoutReadingIt(t *testing.T) {
	doc := `{"version":1,"settings":{},"connections":[],"includes":[{"path":"/nonexistent/team","parent":"root"}],"scopes":[{"id":"root","name":"Root"}]}`
	reg := Registry{Policy: mustPolicy(t, `{"version":1,"included_folders":false}`)}
	if _, err := ValidateFile([]byte(doc), reg, Includes{Base: t.TempDir()}); denied(t, err)["includes/0/path"] == "" {
		t.Fatalf("an included folder: %v", err)
	}
}

func TestPolicyHoldsIsolationAtTheRootAndAChildCantDropIt(t *testing.T) {
	doc := `{"version":1,"settings":{},"connections":[],"scopes":[{"id":"root","name":"Root","authorization":{"connections":[],"operations":[],"read_scopes":[],"file_scopes":[]}},
	 {"id":"kid","name":"Kid","parent":"root","authorization":{"connections":[],"operations":[],"read_scopes":[],"file_scopes":[]},
	  "bindings":[{"name":"b","executor":"shell"}]}]}`
	reg := Registry{Policy: mustPolicy(t, `{"version":1,"isolation":"required"}`)}
	if _, err := Validate([]byte(doc), reg); denied(t, err)["scopes/1/bindings/0"] == "" {
		t.Fatalf("an unconfined binding: %v", err)
	}
}

func TestResolverRefusesADisallowedSchemeOnEveryPath(t *testing.T) {
	r := &Resolver{Policy: mustPolicy(t, `{"version":1,"secret_schemes":["file"]}`), LookupEnv: func(string) (string, bool) { return "v", true }}
	ctx := context.Background()
	if _, err := r.Resolve(ctx, "env:TOKEN"); SecretCode(err) != PolicyDenied {
		t.Fatalf("Resolve: %v", err)
	}
	if _, err := r.For("pkg").Fresh().ResolveNamed(ctx, "t", "cmd:echo x"); SecretCode(err) != PolicyDenied {
		t.Fatalf("ResolveNamed: %v", err)
	}
	scope := &EffectiveScope{ID: domain.ID("s"), SecretRefs: map[string]string{"t": "env:TOKEN"}}
	if _, err := r.ResolveNames(ctx, scope, []string{"t"}); SecretCode(err) != PolicyDenied {
		t.Fatalf("ResolveNames: %v", err)
	}
	// Negative control: an allowed policy resolves it.
	open := &Resolver{Policy: mustPolicy(t, `{"version":1,"secret_schemes":["env"]}`), LookupEnv: r.LookupEnv}
	if v, err := open.Resolve(ctx, "env:TOKEN"); err != nil || v != "v" {
		t.Fatalf("allowed scheme: %q %v", v, err)
	}
}

func TestLoadPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(path, []byte(`{"version":1}`), 0o444); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPolicy(path)
	if err != nil || len(p.Digest) != 64 || p.Path != path {
		t.Fatalf("a read-only policy: %+v %v", p, err)
	}
	loose := filepath.Join(dir, "loose.json")
	if err := os.WriteFile(loose, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicy(loose); !errors.Is(err, ErrUnsafePolicy) {
		t.Fatalf("a world-writable policy: %v", err)
	}
	if p, err := LoadPolicy(""); p != nil || err != nil {
		t.Fatalf("no path: %v %v", p, err)
	}
	if _, err := LoadPolicy(filepath.Join(dir, "gone.json")); err == nil {
		t.Fatal("a missing policy file must fail, not mean no policy")
	}
	for _, bad := range []string{`{"version":1,"secret_scheme":["file"]}`, `{"version":2}`, `{}`, `{"version":1,"limits":{"concurrency":0}}`} {
		if _, err := ParsePolicy([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	var nilPolicy *Policy
	if !nilPolicy.AllowsScheme("cmd") || !nilPolicy.AllowsPassEnv("X") || nilPolicy.RequiresIsolation() {
		t.Fatal("no policy must allow everything")
	}
}

// Only a registration's name is reported as missing: a secret reference with
// an unknown scheme is a value that must never be echoed.
func TestUnregisteredNames(t *testing.T) {
	doc := []byte(`{"scopes":[{"extensions":[{"type":"notes"}],"secret_refs":{"token":"vault:do-not-echo"}}]}`)
	err := &ValidationError{Diagnostics: []Diagnostic{
		{"scopes/0/extensions/0/type", "unknown_registration", "not registered"},
		{"scopes/0/secret_refs/token", "unknown_registration", "no scheme"},
	}}
	if got := UnregisteredNames(doc, err); len(got) != 1 || got[0] != "notes" {
		t.Fatalf("names: %v", got)
	}
	if got := UnregisteredNames(doc, errors.New("other")); got != nil {
		t.Fatalf("an unrelated error named %v", got)
	}
}

// A stored: reference is allowed when the policy allows the store it
// resolves to: settings.secret_store's scheme, or the keyring or the file
// when there is none, which listing stored grants as well.
func TestPolicyJudgesStoredReferencesByTheirStore(t *testing.T) {
	reg := func(policy string) Registry {
		return Registry{Policy: mustPolicy(t, policy), SecretSchemes: map[string]string{"vault": "vault"}, WritableSecretSchemes: map[string]bool{"vault": true}}
	}
	doc := func(store string) []byte {
		settings := `{}`
		if store != "" {
			settings = `{"secret_store":{"scheme":"` + store + `"}}`
		}
		return []byte(`{"version":1,"settings":` + settings + `,"connections":[],
 "scopes":[{"id":"root","name":"Root","secret_refs":{"token":"stored:model-key"}}]}`)
	}
	const ref = "scopes/0/secret_refs/token"
	only := `{"version":1,"secret_schemes":["vault"]}`
	if _, err := Validate(doc("vault"), reg(only)); err != nil {
		t.Fatalf("stored: resolving to the allowed provider: %v", err)
	}
	// Negative controls: the same reference resolving to the keyring or the
	// file is refused, and naming stored doesn't allow it.
	for _, store := range []string{"", StoreKeyring, StoreFile} {
		if _, err := Validate(doc(store), reg(only)); denied(t, err)[ref] == "" {
			t.Fatalf("store %q: stored: allowed: %v", store, err)
		}
	}
	// Listing stored grants the keyring and the file to stored:
	// references, as it always has, so a policy written for it still holds.
	if _, err := Validate(doc(""), reg(`{"version":1,"secret_schemes":["env","stored"]}`)); err != nil {
		t.Fatalf("a policy listing stored: %v", err)
	}
	if _, err := Validate(doc("vault"), reg(`{"version":1,"secret_schemes":["stored"]}`)); denied(t, err)[ref] == "" {
		t.Fatalf("listing stored allowed a provider store: %v", err)
	}
	for _, c := range []struct{ policy, store string }{
		{`{"version":1,"secret_schemes":["file"]}`, ""},
		{`{"version":1,"secret_schemes":["keyring"]}`, ""},
		{`{"version":1,"secret_schemes":["keyring"]}`, StoreKeyring},
		{`{"version":1,"secret_schemes":["vault","file"]}`, "vault"},
	} {
		if _, err := Validate(doc(c.store), reg(c.policy)); err != nil {
			t.Fatalf("%s with store %q: %v", c.policy, c.store, err)
		}
	}
}
