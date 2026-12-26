package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

func utcNow() time.Time { return time.Now().UTC() }

// strandedState is state whose stored generation (2) was applied through a
// daemon and uses "notes", an extension type no package here provides: an
// entry of the scope ops and one of the submitted include web. The scopes eng
// and web have open Work. ownConfig is this host's config file, which has none
// of those scopes.
func strandedState(t *testing.T, stateDir string) (ownConfig string) {
	t.Helper()
	ctx := context.Background()
	_, db, err := openState(ctx, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	applied := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(applied, []byte(`{"version":1,"settings":{},"connections":[],
		"includes":[{"name":"web","parent":"eng","extension_types":["notes"]}],
		"scopes":[{"id":"eng","name":"eng"},
			{"id":"ops","name":"ops","extensions":[{"name":"n","type":"notes","config":{}}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := config.Registry{Extensions: map[string]config.ExtensionType{"notes": {}}}
	c, err := management.OpenConfig(ctx, db, utcNow, reg, applied, nil)
	if err != nil {
		t.Fatal(err)
	}
	fragment, _, err := c.Fragment("web")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ApplyFragment(ctx, "web", []byte(`{"version":1,"scopes":[{"id":"web","name":"web","extensions":[{"name":"n","type":"notes","config":{}}]}]}`), fragment.Hash, func(string) bool { return true }, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Transact(ctx, storage.Guard{Now: utcNow()}, func(tx storage.Tx) error {
		for _, scope := range []domain.ID{"eng", "web"} {
			key := domain.CorrelationKey{Source: "fixture/account", ExternalID: string(scope)}
			if err := tx.PutWork(domain.Work{ID: "open-" + scope, Kind: "fixture.work", State: domain.WorkReady, ScopeID: scope, CorrelationKeys: []domain.CorrelationKey{key}}, 0); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return writeStart(t, `{"version":1,"settings":{},"connections":[],"scopes":[{"id":"local-only","name":"local"}]}`)
}

// withoutNotes is an exported document less every notes entry.
func withoutNotes(t *testing.T, text []byte) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(text, &doc); err != nil {
		t.Fatal(err)
	}
	for _, sc := range doc["scopes"].([]any) {
		delete(sc.(map[string]any), "extensions")
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func storedNumber(t *testing.T, path string) uint64 {
	t.Helper()
	var generation uint64
	if err := sqlite.ViewUnowned(context.Background(), path, func(tx storage.Tx) error {
		var err error
		generation, _, err = management.StoredGenerationIn(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return generation
}

// A daemon refuses a stored generation applied over the API, and this host's
// file can't replace it, because it lacks a scope with open Work. The stored
// document, read and published with no daemon serving, gets every scope and its
// Work running again, whether the state is named by its directory or by its
// location alone, and whether it is shared or not.
func TestOfflineConfigReplacesWhatTheDaemonRefuses(t *testing.T) {
	ctx := context.Background()
	for _, shared := range []bool{true, false} {
		for _, byLocation := range []bool{true, false} {
			name := map[bool]string{true: "shared", false: "sqlite"}[shared] + map[bool]string{true: " by location", false: " by directory"}[byLocation]
			t.Run(name, func(t *testing.T) {
				state := filepath.Join(t.TempDir(), "state")
				if shared {
					state, _ = sharedState(t)
				} else if err := os.Mkdir(state, 0o700); err != nil {
					t.Fatal(err)
				}
				own := strandedState(t, state)
				path := filepath.Join(state, "conduit.db")
				dir, at := state, cli.StoreLocation{}
				if byLocation {
					dir, at = filepath.Join(t.TempDir(), "absent"), cli.StoreLocation{Location: path}
					if shared {
						at.Backend = sharedTestBackend
					}
				}
				open := func(accept uint64) (*management.ConfigService, func(), error) {
					_, db, err := openState(ctx, state)
					if err != nil {
						t.Fatal(err)
					}
					c, err := management.OpenHeldConfig(ctx, db, utcNow, registry(nil), own, nil, accept, nil)
					return c, func() { _ = db.Close() }, err
				}

				// The trap: refused as it is, and with the file the flag names.
				_, done, err := open(0)
				done()
				if !errors.Is(err, management.ErrStoredConfigRefused) || !strings.Contains(err.Error(), "config export --offline FILE") || !strings.Contains(err.Error(), "config apply --offline FILE --generation 2") || !strings.Contains(err.Error(), "--adopt-config 2") {
					t.Fatalf("the refusal doesn't name the ways out: %v", err)
				}
				_, done, err = open(2)
				done()
				if err == nil || !strings.Contains(err.Error(), "scope in use") || !strings.Contains(err.Error(), "config export --offline FILE") {
					t.Fatalf("adopting a file without the scopes: %v", err)
				}

				stored, err := ExportStoredConfig(ctx, dir, at)
				if err != nil {
					t.Fatal(err)
				}
				if text := string(stored.Text); stored.Generation != "2" || strings.Count(text, `"type": "notes"`) != 2 || !strings.Contains(text, `"source": "submitted:web"`) {
					t.Fatalf("exported generation %s:\n%s", stored.Generation, text)
				}
				o := cli.OfflineApply{ConfigPath: own, Generation: "2"}
				// Unedited, it is refused as the daemon refuses it.
				got, err := ApplyStoredConfig(ctx, dir, at, stored.Text, o, nil)
				if err != nil || len(got.Problems) != 2 || got.Problems[0].Path != "scopes/1/extensions/0/type" {
					t.Fatalf("the unedited document: %+v %v", got, err)
				}
				// As with any apply, a scope with open Work can't be dropped.
				if _, err = ApplyStoredConfig(ctx, dir, at, []byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"eng","name":"eng"}]}`), o, nil); !errors.Is(err, management.ErrScopeInUse) || !strings.Contains(err.Error(), "open-web") {
					t.Fatalf("dropping a scope with open Work: %v", err)
				}
				edited := withoutNotes(t, stored.Text)
				if _, err = ApplyStoredConfig(ctx, dir, at, edited, cli.OfflineApply{ConfigPath: own, Generation: "1"}, nil); !errors.Is(err, management.ErrGenerationConflict) {
					t.Fatalf("naming another generation: %v", err)
				}
				if n := storedNumber(t, path); n != 2 {
					t.Fatalf("a refused apply left generation %d", n)
				}
				if got, err = ApplyStoredConfig(ctx, dir, at, edited, o, nil); err != nil || got.Generation != "3" || got.ReplacedGeneration != "2" || got.Hash == "" {
					t.Fatalf("published %+v %v", got, err)
				}

				// The same host now serves it.
				c, done, err := open(0)
				defer done()
				if err != nil {
					t.Fatalf("the published generation is refused: %v", err)
				}
				snapshot, generation := c.Current()
				if generation != 3 || c.Adopted != nil || !slices.Equal(snapshot.Order, []domain.ID{"eng", "ops", "web"}) {
					t.Fatalf("generation %d has scopes %v", generation, snapshot.Order)
				}
				if web, _ := snapshot.Scope("web"); !web.Enabled || web.Source != config.SubmittedSource("web") {
					t.Fatalf("web %+v", web)
				}
				if err := sqlite.ViewUnowned(ctx, path, func(tx storage.Tx) error {
					for _, id := range []domain.ID{"open-eng", "open-web"} {
						if w, err := tx.Work(id); err != nil || w.State != domain.WorkReady {
							t.Errorf("Work %s: %+v %v", id, w, err)
						}
					}
					records, err := tx.AuditRecords(0, 100)
					if err != nil {
						return err
					}
					i := slices.IndexFunc(records, func(r domain.AuditRecord) bool { return r.Action == management.AuditActionConfigOffline })
					if i < 0 {
						t.Errorf("no record of the publish in %+v", records)
					} else if d := records[i].Detail; d["replaced_generation"] != "2" || d["generation"] != "3" || d["hash"] != got.Hash || (d["instance"] != "") != shared {
						t.Errorf("the record is %+v", records[i])
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// Only a live holder keeps the state. One that crashed leaves its tenure
// recorded, and refuses nothing once that has expired.
func TestOfflineConfigRefusesALiveHolder(t *testing.T) {
	ctx := context.Background()
	state, path := sharedState(t)
	own := strandedState(t, state)
	at := cli.StoreLocation{Backend: sharedTestBackend, Location: path}
	crash(t, path, "another-host/daemon")
	for name, from := range map[string]cli.StoreLocation{"by directory": {}, "by location": at} {
		stored, err := ExportStoredConfig(ctx, state, from)
		if err != nil {
			t.Fatalf("%s: reading beside a holder: %v", name, err)
		}
		if _, err := ApplyStoredConfig(ctx, state, from, withoutNotes(t, stored.Text), cli.OfflineApply{ConfigPath: own}, nil); !errors.Is(err, storage.ErrInstanceHeld) {
			t.Fatalf("%s: publishing under a live holder: %v", name, err)
		}
	}
	db, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AcquireInstance(ctx, "another-host/daemon", time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	stored, err := ExportStoredConfig(ctx, state, at)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ApplyStoredConfig(ctx, state, at, withoutNotes(t, stored.Text), cli.OfflineApply{ConfigPath: own}, nil); err != nil || got.Generation != "3" {
		t.Fatalf("after a crashed holder's lease expired: %+v %v", got, err)
	}
	// A directory a daemon owns is refused whatever its store says.
	lock, err := management.AcquireLock(state)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := ExportStoredConfig(ctx, state, cli.StoreLocation{}); err == nil || !strings.Contains(err.Error(), "stop the daemon first") {
		t.Fatalf("a directory in use: %v", err)
	}
}

// Shared state records the policy it ran under, so a config isn't published
// unchecked against it by an operator whose shell doesn't name it.
func TestOfflineConfigIsCheckedUnderTheRecordedPolicy(t *testing.T) {
	ctx := context.Background()
	state, path := sharedState(t)
	own := strandedState(t, state)
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policyPath, []byte(`{"version":1,"secret_schemes":["file"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	policy, err := config.LoadPolicy(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	_, db, err := openState(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	if err := admitPolicy(ctx, db, utcNow, policy, "sha256:"+policy.Digest, "a", upgradeDaemon(state, utcNow()).log); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	stored, err := ExportStoredConfig(ctx, state, cli.StoreLocation{})
	if err != nil {
		t.Fatal(err)
	}
	edited := withoutNotes(t, stored.Text)
	if _, err := ApplyStoredConfig(ctx, state, cli.StoreLocation{}, edited, cli.OfflineApply{ConfigPath: own}, nil); err == nil || !strings.Contains(err.Error(), "OPEN_CONDUIT_POLICY") || !strings.Contains(err.Error(), policyPath) {
		t.Fatalf("without the policy: %v", err)
	}
	o := cli.OfflineApply{ConfigPath: own, PolicyPath: policyPath}
	denied := []byte(strings.Replace(string(edited), `"id":"ops"`, `"id":"ops","secret_refs":{"key":"env:KEY"}`, 1))
	if got, err := ApplyStoredConfig(ctx, state, cli.StoreLocation{}, denied, o, nil); err != nil || len(got.Problems) != 1 || got.Problems[0].Code != config.PolicyDenied {
		t.Fatalf("what the policy denies: %+v %v", got, err)
	}
	if n := storedNumber(t, path); n != 2 {
		t.Fatalf("a refused apply left generation %d", n)
	}
	if got, err := ApplyStoredConfig(ctx, state, cli.StoreLocation{}, edited, o, nil); err != nil || got.Generation != "3" {
		t.Fatalf("under the recorded policy: %+v %v", got, err)
	}
}

// State an older binary wrote can be read, but publishing would raise it with
// no bundle to go back to, so that is left to the binary that still serves it.
func TestOfflineConfigLeavesOlderStateAtItsFormat(t *testing.T) {
	ctx := context.Background()
	var state, path, own string
	func() {
		defer sqlite.SimulateRecordFormat(olderFormat)()
		state, path = sharedState(t)
		own = strandedState(t, state)
	}()
	before := storedFormat(t, path)
	stored, err := ExportStoredConfig(ctx, state, cli.StoreLocation{})
	if err != nil || stored.Generation != "2" {
		t.Fatalf("reading older state: %+v %v", stored, err)
	}
	if _, err := ApplyStoredConfig(ctx, state, cli.StoreLocation{}, withoutNotes(t, stored.Text), cli.OfflineApply{ConfigPath: own}, nil); err == nil || !strings.Contains(err.Error(), "older binary") {
		t.Fatalf("publishing over older state: %v", err)
	}
	if after := storedFormat(t, path); after != before || storedNumber(t, path) != 2 {
		t.Fatalf("record format %s became %s, generation %d", before, after, storedNumber(t, path))
	}
}

// Naming the wrong place is an error, and creates nothing there.
func TestOfflineConfigCreatesNoState(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "conduit.db")
	doc := []byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"s","name":"s"}]}`)
	at := cli.StoreLocation{Location: path}
	if _, err := ExportStoredConfig(ctx, "", at); err == nil {
		t.Fatal("exported from no state")
	}
	if _, err := ApplyStoredConfig(ctx, "", at, doc, cli.OfflineApply{}, nil); err == nil {
		t.Fatal("published to no state")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a database was created: %v", err)
	}
	// State that has never had a config takes its first from the config file.
	state, _ := sharedState(t)
	if _, err := ExportStoredConfig(ctx, state, cli.StoreLocation{}); !errors.Is(err, errNoStoredConfig) {
		t.Fatalf("exporting before the first start: %v", err)
	}
	if _, err := ApplyStoredConfig(ctx, state, cli.StoreLocation{}, doc, cli.OfflineApply{}, nil); !errors.Is(err, errNoStoredConfig) {
		t.Fatalf("publishing before the first start: %v", err)
	}
}

// A daemon that refuses its config has started packages to validate it. A
// service manager starts it again and again, so each start must take its
// validation processes and their directories with it.
func TestStoppingRemovesValidationProcesses(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	configPath := filepath.Join(t.TempDir(), "config.json")
	installPackage(t, configPath, "alpha", "alpha-x")
	dir := filepath.Join(extensionsRoot(configPath), "alpha")
	raw, err := os.ReadFile(filepath.Join(dir, protocol.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	var m protocol.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	left := func() int {
		t.Helper()
		entries, err := os.ReadDir(tmp)
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	d := upgradeDaemon(t.TempDir(), utcNow())
	v := &offlinePackage{f: extproc.Found{Dir: dir, Manifest: m}}
	d.external.catalogue = []*installed{{m: m, d: d, dir: dir, offline: v}}
	if _, err := v.remote(); err == nil || left() != 1 {
		t.Fatalf("the package was not started to validate: %v, %d left", err, left())
	}
	d.stopRunning(func(context.Context) {})
	if n := left(); n != 0 {
		t.Fatalf("stopping left %d validation directories", n)
	}
	// A request the daemon is still answering can't start it again.
	if _, err := v.remote(); !errors.Is(err, errNoPackage) || left() != 0 {
		t.Fatalf("started again after stopping: %v, %d left", err, left())
	}
}
