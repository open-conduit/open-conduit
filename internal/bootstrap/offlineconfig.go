package bootstrap

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// The way to read and change the stored config generation when no daemon will
// serve it, behind `config export --offline` and `config apply --offline`. A
// daemon refuses a generation it can't validate, and every other way to change
// one goes through a serving daemon.

// offlineStore is the store of a stopped daemon, named by its state directory
// or by its location alone.
type offlineStore struct {
	coordination
	// owner names this command in the instance lease.
	owner func() (string, error)
	// close gives up the state directory's lock, when there is one.
	close func()
}

// offlineStoreAt finds the store and refuses one that holds no state, so
// naming the wrong place never creates a store there.
func offlineStoreAt(ctx context.Context, stateDir string, at cli.StoreLocation) (offlineStore, error) {
	if at.Location == "" {
		lock, err := locked(stateDir)
		if err != nil {
			return offlineStore{}, err
		}
		s := offlineStore{owner: func() (string, error) { return instanceOwner(stateDir) }, close: func() { _ = lock.Close() }}
		if s.coordination, err = coordinationOf(stateDir); err != nil {
			s.close()
			return offlineStore{}, err
		}
		return s, nil
	}
	backend, err := storeBackend(at)
	if err != nil {
		return offlineStore{}, err
	}
	name := at.Backend
	if name == "" {
		name = sqlite.Name
	}
	if present, err := backend.Present(ctx, at.Location); err != nil {
		return offlineStore{}, err
	} else if !present {
		return offlineStore{}, fmt.Errorf("no Open Conduit database at the location named")
	}
	return offlineStore{coordination: coordination{name: name, backend: backend, location: at.Location}, owner: offlineOwner, close: func() {}}, nil
}

// offlineOwner names one command with no state directory, whose identity it
// could use. It is a new owner each time, so taking the lease fences the last
// holder's Execution leases, as any takeover does.
func offlineOwner() (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("instance identity: %w", err)
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	return host + "/offline-" + hex.EncodeToString(id), nil
}

var errNoStoredConfig = errors.New("the state holds no stored configuration: the daemon stores its config file's when it first starts")

// ExportStoredConfig reads the stored generation's own document, changing
// nothing: every scope is in it, those from included folders and submitted
// includes too, so it can be edited on a host that has none of them.
func ExportStoredConfig(ctx context.Context, stateDir string, at cli.StoreLocation) (cli.StoredConfig, error) {
	s, err := offlineStoreAt(ctx, stateDir, at)
	if err != nil {
		return cli.StoredConfig{}, err
	}
	defer s.close()
	// An inspection reads state an older binary wrote without raising it.
	db, err := s.backend.Inspect(ctx, s.location)
	if err != nil {
		return cli.StoredConfig{}, err
	}
	defer db.Close()
	var generation uint64
	var normalized []byte
	if err := db.View(ctx, func(tx storage.Tx) error {
		var err error
		generation, normalized, err = management.StoredGenerationIn(tx)
		return err
	}); err != nil {
		return cli.StoredConfig{}, err
	}
	if generation == 0 {
		return cli.StoredConfig{}, errNoStoredConfig
	}
	var text bytes.Buffer
	if err := json.Indent(&text, normalized, "", "  "); err != nil {
		return cli.StoredConfig{}, fmt.Errorf("stored generation %d is not JSON: %w", generation, err)
	}
	text.WriteByte('\n')
	return cli.StoredConfig{Generation: strconv.FormatUint(generation, 10), Text: text.Bytes()}, nil
}

// ApplyStoredConfig publishes data over the stored generation, holding the
// state as a daemon would, so it refuses while one has it. It is checked
// against the packages installed beside o.ConfigPath, and a document that
// doesn't validate comes back with its problems and changes nothing. ending is
// told before it publishes of the unfinished Work that it affects, if any.
func ApplyStoredConfig(ctx context.Context, stateDir string, at cli.StoreLocation, data []byte, o cli.OfflineApply, ending func(cli.MovedWork)) (cli.OfflineApplied, error) {
	policy, err := config.LoadPolicy(o.PolicyPath)
	if err != nil {
		return cli.OfflineApplied{}, fmt.Errorf("policy %s: %w", o.PolicyPath, err)
	}
	s, err := offlineStoreAt(ctx, stateDir, at)
	if err != nil {
		return cli.OfflineApplied{}, err
	}
	defer s.close()
	if err := s.refuseOlder(ctx); err != nil {
		return cli.OfflineApplied{}, err
	}
	db, err := s.open(ctx)
	if err != nil {
		return cli.OfflineApplied{}, err
	}
	if db, err = s.hold(ctx, db, s.owner, instanceTTL, nil); err != nil {
		return cli.OfflineApplied{}, err
	}
	defer db.Close()
	now := func() time.Time { return time.Now().UTC() }
	var generation uint64
	var normalized []byte
	if err := storage.View(ctx, db, now(), func(tx storage.Tx) error {
		var err error
		if generation, normalized, err = management.StoredGenerationIn(tx); err != nil || !s.shared() {
			return err
		}
		return sameRecordedPolicy(tx, policy)
	}); err != nil {
		return cli.OfflineApplied{}, err
	}
	replaced := strconv.FormatUint(generation, 10)
	switch {
	case generation == 0:
		return cli.OfflineApplied{}, errNoStoredConfig
	case o.Generation != "" && o.Generation != replaced:
		return cli.OfflineApplied{}, fmt.Errorf("the stored generation is %s, not %s: export it again and make the change to that: %w", replaced, o.Generation, management.ErrGenerationConflict)
	}
	instance := ""
	if held, ok := db.(*heldDatabase); ok {
		instance = held.ref.Owner
	}
	var snapshot *config.Snapshot
	var refused error
	diags, _, err := checkUnderPolicy(policy, o.ConfigPath, "", data, func(reg config.Registry) (*config.Snapshot, error) {
		var err error
		snapshot, err = management.PublishOffline(ctx, db, now, reg, o.ConfigPath, data, generation, normalized, instance, func(ends []runtime.WorkLeftBehind) { ending(movedWork(ends)) })
		var invalid *config.ValidationError
		if err != nil && !errors.As(err, &invalid) {
			refused = err // A refusal, not a diagnostic: say it as it is.
		}
		return snapshot, err
	})
	switch {
	case refused != nil:
		return cli.OfflineApplied{}, fmt.Errorf("the config can't replace stored generation %s: %w", replaced, refused)
	case err != nil:
		return cli.OfflineApplied{}, err
	case len(diags) > 0:
		out := cli.OfflineApplied{}
		for _, d := range diags {
			out.Problems = append(out.Problems, cli.ConfigEntry{Path: d.Path, Code: d.Code, Message: d.Message})
		}
		return out, nil
	}
	return cli.OfflineApplied{Generation: strconv.FormatUint(generation+1, 10), Hash: snapshot.Hash, ReplacedGeneration: replaced}, nil
}

// EndsWork lists the unfinished Work that applying data, the config file at
// configPath, would end or leave without news in the state of a daemon that
// isn't running. It changes nothing, and a directory with no state in it has no
// Work.
func EndsWork(ctx context.Context, stateDir, configPath string, data []byte) (cli.MovedWork, error) {
	c, err := coordinationOf(stateDir)
	if err != nil {
		return cli.MovedWork{}, err
	}
	if present, err := c.backend.Present(ctx, c.location); err != nil || !present {
		return cli.MovedWork{}, err
	}
	s, err := offlineStoreAt(ctx, stateDir, cli.StoreLocation{})
	if err != nil {
		return cli.MovedWork{}, err
	}
	defer s.close()
	db, err := s.backend.Inspect(ctx, s.location)
	if err != nil {
		return cli.MovedWork{}, err
	}
	defer db.Close()
	var ends []runtime.WorkLeftBehind
	diags, _, err := checkAgainstPackages(configPath, "", data, func(reg config.Registry) (*config.Snapshot, error) {
		snapshot, left, err := management.EndsOffline(ctx, db, func() time.Time { return time.Now().UTC() }, reg, configPath, data)
		ends = left
		return snapshot, err
	})
	if err != nil {
		return cli.MovedWork{}, err
	}
	if len(diags) > 0 {
		return cli.MovedWork{}, &config.ValidationError{Diagnostics: diags}
	}
	return movedWork(ends), nil
}

func movedWork(left []runtime.WorkLeftBehind) (out cli.MovedWork) {
	for _, w := range left {
		if w.GoesOn {
			out.Unheard = append(out.Unheard, client.UnheardWork{WorkID: string(w.WorkID), ScopeID: string(w.ScopeID), Source: w.Source})
		} else {
			out.Ends = append(out.Ends, client.EndedWork{WorkID: string(w.WorkID), ScopeID: string(w.ScopeID), Source: w.Source})
		}
	}
	return out
}

// refuseOlder refuses state an older binary wrote, which opening would raise
// without the bundle a daemon's first start takes. Telling the operator to
// start the daemon would be no help here, since it refuses this config before
// it raises anything, but the binary that stored the config still serves it.
func (c coordination) refuseOlder(ctx context.Context) error {
	prior, err := c.backend.OpenPrior(ctx, c.location)
	if err != nil || prior == nil {
		return err
	}
	stored := prior.Stored()
	if err := prior.Close(); err != nil {
		return err
	}
	return fmt.Errorf("this database is at record format %d, schema %d, from an older binary, and changing it with this one would leave no way back: change the config with the older binary (config apply while its daemon runs), then start this one", stored.Records, stored.Schema)
}

// sameRecordedPolicy refuses to check a config under a policy other than the
// one shared state last ran under. An operator's shell seldom has the policy
// the service is started with, and a config checked without it could be one
// the daemon then refuses. State with no record, or recorded as having no
// policy, is held to nothing a policy here could loosen.
func sameRecordedPolicy(tx storage.Tx, policy *config.Policy) error {
	raw, err := tx.Get(policyNamespace, policyKey)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var recorded enforcedPolicy
	if err := json.Unmarshal(raw, &recorded); err != nil {
		return fmt.Errorf("the recorded policy is unreadable: %w", err)
	}
	have := heldPolicy(policy)
	if recorded.Digest == "" || recorded.Digest == have.Digest {
		return nil
	}
	return fmt.Errorf("the config must be checked under the policy the daemon runs with: this state last ran under %s and this command has %s; set OPEN_CONDUIT_POLICY to that policy's file", recorded, have)
}
