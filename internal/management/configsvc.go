package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

const configNamespace = "core.config"

var (
	ErrGenerationConflict = errors.New("config generation conflict")
	ErrHashMismatch       = errors.New("candidate hash does not match")
	// ErrScopeInUse is a publish that would remove or reparent a scope with
	// open Work. It arrives as a *ScopeInUseError naming them.
	ErrScopeInUse = errors.New("scope in use")
	// ErrFragmentConflict is a fragment apply naming a fragment hash that
	// is no longer the include's: someone else applied to it first.
	ErrFragmentConflict = errors.New("fragment hash conflict")
	// ErrIncludeMoved is a fragment apply whose include the config file
	// has since moved under a parent the caller isn't granted.
	ErrIncludeMoved = errors.New("include moved")
)

// fragmentRetries bounds how often a fragment apply composes again because
// another apply committed while it validated.
const fragmentRetries = 5

type activation struct {
	Generation  uint64
	Hash        string
	ActivatedAt time.Time
}

// ConfigService owns validation, atomic file save and durable generation
// activation. One generation is published with its scope records in a single
// coordination transaction; a crash before that commit retains the old one.
type ConfigService struct {
	mu         sync.RWMutex
	store      storage.Store
	now        func() time.Time
	registry   config.Registry
	path       string
	current    *config.Snapshot
	generation uint64
	// fileGeneration is the last generation a config file published (at
	// start, the restored one). A config file apply based on it or later
	// was staled by fragment applies alone.
	fileGeneration uint64
	history        map[uint64]*config.Snapshot
	// defaultHash is the default configuration's hash, when OpenConfig was
	// given one that validates.
	defaultHash string
	// Adopted is set when OpenConfig replaced a stored generation that no
	// longer validates with the config file, so the host can log it.
	Adopted *Adoption
	// adoptEnding is TellEnding's.
	adoptEnding func([]runtime.WorkLeftBehind)
	// DiskRegistry are the registrations DiskStatus validates the file with,
	// which answer at once: an extension that is down is said to be
	// (config.UnaskedError), not waited for. OpenConfig sets those it was
	// given.
	DiskRegistry config.Registry
	// OnApply lets the host rebuild generation-pinned components after commit.
	OnApply func(context.Context, *config.Snapshot, uint64)
}

// Adoption records a stored generation that failed validation (typically
// after an upgrade stopped registering something it names) and was replaced
// by the config file.
type Adoption struct {
	Stored uint64
	Cause  error
}

// ErrStoredConfigRefused is a daemon on shared state refusing a stored
// generation it can't validate. It leaves that generation in place.
var ErrStoredConfigRefused = errors.New("this daemon can't serve the shared state's stored configuration")

// RefuseStoredConfig is the refusal of a stored generation on shared state,
// because of cause. refused describes packages installed on this host that it
// won't run. With any, the fix is on this host, so the refusal says why and
// doesn't suggest --adopt-config, which would change the config for every host
// because one host has a broken package. Which package a broken manifest would
// have provided can't be known, so any refusal counts. The flag still works for
// an operator who means it.
func RefuseStoredConfig(generation uint64, normalized []byte, cause error, refused []string) error {
	if config.PolicyRefused(cause) {
		return policyRefusal(generation, cause)
	}
	names := config.UnregisteredNames(normalized, cause)
	if len(refused) > 0 {
		needs := ""
		if len(names) > 0 {
			needs = "; it uses " + strings.Join(names, ", ")
		}
		return fmt.Errorf("%w: generation %d doesn't validate here%s: %w; this host refused installed packages, so repair them here: %s", ErrStoredConfigRefused, generation, needs, cause, strings.Join(refused, "; "))
	}
	needs := ""
	if len(names) > 0 {
		needs = "; it uses " + strings.Join(names, ", ") + ", which this host doesn't have"
	}
	return fmt.Errorf("%w: generation %d doesn't validate here%s: %w; install what it needs on this host, or change it for every host: %s, or start with --adopt-config %d to replace it with this host's config file", ErrStoredConfigRefused, generation, needs, cause, editStored(generation), generation)
}

// editStored tells an operator how to change a stored generation no daemon
// will serve.
func editStored(generation uint64) string {
	return fmt.Sprintf("write it out with open-conduit config export --offline FILE, edit it and publish it with open-conduit config apply --offline FILE --generation %d", generation)
}

// policyRefusal is a stored generation the daemon's policy doesn't allow.
func policyRefusal(generation uint64, cause error) error {
	return fmt.Errorf("stored generation %d breaks the daemon's policy, so it doesn't start: %w; to replace it, start once under a policy that allows it, apply a config that fits, then put the policy back", generation, cause)
}

// AuditActionConfigAdopted is the audit Action of an operator replacing shared
// state's stored generation with one host's config file.
const AuditActionConfigAdopted = "core.config.adopted"

// OpenHeldConfig is OpenConfig for shared state. A generation that doesn't
// validate may mean only that this host lacks something the others have, so it
// is never replaced from this host's file unless accept names that generation.
// refused describes installed packages this host won't run (RefuseStoredConfig).
func OpenHeldConfig(ctx context.Context, store storage.Store, now func() time.Time, registry config.Registry, path string, def []byte, accept uint64, refused []string, opts ...OpenOption) (*ConfigService, error) {
	return openConfigChecked(ctx, store, now, registry, path, def, &heldConfig{accept: accept, refused: refused}, opts)
}

// OpenOption is a choice OpenConfig and OpenHeldConfig take.
type OpenOption func(*ConfigService)

// TellEnding has ending told, before the config file replaces a stored
// generation that no longer validates, of the unfinished Work that will end
// because of it, if any (ConfigService.Ends).
func TellEnding(ending func([]runtime.WorkLeftBehind)) OpenOption {
	return func(c *ConfigService) { c.adoptEnding = ending }
}

// heldConfig is how a daemon on shared state opens the stored generation.
type heldConfig struct {
	// accept is the generation an operator accepts replacing, 0 for none.
	accept  uint64
	refused []string
}

// OpenConfig restores the committed generation. With no activation record it
// validates the config file and activates it as generation 1; with no config
// file either, it activates def instead when given (the default
// configuration), writing no file: the first apply writes it. Disk edits alone
// never change an already committed generation that still validates; one that
// no longer does is replaced by the config file when the file validates, so
// the daemon can always start once the file is fixed. The exceptions are a
// generation the daemon's policy refuses, which doesn't start at all, and
// shared state (OpenHeldConfig).
func OpenConfig(ctx context.Context, store storage.Store, now func() time.Time, registry config.Registry, path string, def []byte, opts ...OpenOption) (*ConfigService, error) {
	return openConfigChecked(ctx, store, now, registry, path, def, nil, opts)
}

func openConfigChecked(ctx context.Context, store storage.Store, now func() time.Time, registry config.Registry, path string, def []byte, held *heldConfig, opts []OpenOption) (*ConfigService, error) {
	c, err := openConfig(ctx, store, now, registry, path, def, held, opts)
	if err != nil {
		return nil, err
	}
	if err = c.dropImplicitDefaults(ctx); err != nil {
		return nil, err
	}
	// A store last written by a version that kept no scope states gets them
	// here, so a scope removed back then is refused from this start on.
	current, _ := c.Current()
	if err = store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
		return runtime.SyncScopeStatesInTx(tx, scopesEnabled(current))
	}); err != nil {
		return nil, err
	}
	return c, nil
}

// openConfig opens the committed generation. held is set on shared state.
func openConfig(ctx context.Context, store storage.Store, now func() time.Time, registry config.Registry, path string, def []byte, held *heldConfig, opts []OpenOption) (*ConfigService, error) {
	c := &ConfigService{store: store, now: now, registry: registry, DiskRegistry: registry, path: path, history: map[uint64]*config.Snapshot{}}
	for _, opt := range opts {
		opt(c)
	}
	if def != nil {
		if s, err := config.Validate(def, registry); err == nil {
			c.defaultHash = s.Hash
		}
	}
	generation, normalized, err := StoredGeneration(ctx, store, now)
	if err != nil {
		return nil, err
	}
	active := activation{Generation: generation}
	if active.Generation == 0 {
		data, err := config.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) && def != nil {
			data, err = def, nil
		}
		if err != nil {
			return nil, err
		}
		snapshot, err := config.ValidateFile(data, registry, c.includes(nil))
		if err != nil {
			return nil, err
		}
		if err = c.publish(ctx, snapshot, 0); err != nil {
			return nil, err
		}
		c.fileGeneration = c.generation
		return c, nil
	}
	snapshot, err := config.ValidateStored(normalized, registry)
	if config.PolicyRefused(err) {
		// Not adoption's case: this generation is what the daemon last ran,
		// and the policy says it doesn't start. Replacing it from a file on
		// disk would decide that for the operator.
		return nil, policyRefusal(active.Generation, err)
	}
	if err != nil {
		if held == nil {
			return c.adopt(ctx, active.Generation, normalized, err, nil)
		}
		if held.accept != active.Generation {
			return nil, RefuseStoredConfig(active.Generation, normalized, err, held.refused)
		}
		stored := active.Generation
		return c.adopt(ctx, stored, normalized, err, func(tx storage.Tx, generation uint64, hash string) error {
			_, err := tx.AppendAudit(domain.AuditRecord{Actor: "system:serve", Action: AuditActionConfigAdopted, Target: "config/generation", Outcome: domain.AuditOK, Detail: map[string]string{"replaced_generation": u64(stored), "generation": u64(generation), "hash": hash}})
			return err
		})
	}
	c.current, c.generation, c.fileGeneration = snapshot, active.Generation, active.Generation
	c.history[active.Generation] = snapshot
	return c, nil
}

// HasStoredGeneration reports whether a config generation was ever committed,
// so tx is state that has run rather than state just created.
func HasStoredGeneration(tx storage.Tx) (bool, error) {
	_, err := tx.Get(configNamespace, "active")
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// StoredGeneration reads the committed generation's number and normalized
// document without validating it: 0 and nil when none is committed. The
// daemon reads the operator's package grants from it (settings.extensions)
// to start the packages, which run before the configuration opens.
func StoredGeneration(ctx context.Context, store storage.Store, now func() time.Time) (uint64, []byte, error) {
	var generation uint64
	var normalized []byte
	err := storage.View(ctx, store, now(), func(tx storage.Tx) error {
		var err error
		generation, normalized, err = StoredGenerationIn(tx)
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	return generation, normalized, nil
}

// StoredGenerationIn is StoredGeneration within a transaction or view.
func StoredGenerationIn(tx storage.Tx) (uint64, []byte, error) {
	var active activation
	b, err := tx.Get(configNamespace, "active")
	if errors.Is(err, storage.ErrNotFound) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, err
	}
	if err = json.Unmarshal(b, &active); err != nil {
		return 0, nil, err
	}
	normalized, err := tx.Get(configNamespace, "generation/"+u64(active.Generation))
	if err != nil {
		return 0, nil, err
	}
	return active.Generation, normalized, nil
}

// adopt publishes the config file over a stored generation that failed
// validation with cause. Its scopes still stand in for a folder that has gone.
// record, when given, writes an audit record in the publishing transaction.
func (c *ConfigService) adopt(ctx context.Context, stored uint64, normalized []byte, cause error, record Recorder) (*ConfigService, error) {
	fail := func(err error) (*ConfigService, error) {
		return nil, fmt.Errorf("stored generation %d no longer validates (%w); fix %s and restart to adopt it instead (%v), or change the stored one: %s", stored, cause, c.path, err, editStored(stored))
	}
	data, err := config.ReadFile(c.path)
	if err != nil {
		return fail(err)
	}
	snapshot, err := config.ValidateFile(data, c.registry, c.includes(normalized))
	if err != nil {
		return fail(err)
	}
	if err = c.tellEnding(ctx, snapshot, c.adoptEnding); err != nil {
		return fail(err)
	}
	c.mu.Lock()
	err = c.publishLocked(ctx, snapshot, stored, record)
	c.mu.Unlock()
	if err != nil {
		return fail(err)
	}
	c.fileGeneration = c.generation
	c.Adopted = &Adoption{Stored: stored, Cause: cause}
	return c, nil
}

// PublishStartConfig makes the config file at path the active generation of
// a stopped, just-restored store, in place of the generation the bundle was
// taken on, whose paths may belong to another machine. The file is validated
// as a config file (its includes must exist here), and publishing it follows
// the rules of any apply, so one that drops a scope with open Work is
// refused. The ledger records it. ending is told before it publishes of the
// Work the next daemon will end because of it, if any (ConfigService.Ends).
func PublishStartConfig(ctx context.Context, store storage.Store, now func() time.Time, registry config.Registry, path string, ending func([]runtime.WorkLeftBehind)) (*config.Snapshot, error) {
	data, err := config.ReadFile(path)
	if err != nil {
		return nil, err
	}
	stored, _, err := StoredGeneration(ctx, store, now)
	if err != nil {
		return nil, err
	}
	c := &ConfigService{store: store, now: now, registry: registry, path: path, history: map[uint64]*config.Snapshot{}}
	return c.publishStopped(ctx, data, c.includes(nil), stored, domain.AuditRecord{Actor: "system:restore", Action: "core.config.start_config"}, ending)
}

// AuditActionConfigOffline is the audit Action of an operator replacing the
// stored generation with no daemon serving it.
const AuditActionConfigOffline = "core.config.applied_offline"

// PublishOffline makes data the next generation of a store no daemon serves,
// in place of stored, whose document is normalized. It follows the rules of
// any apply: the whole of it validates or nothing changes, a scope with open
// Work can't be dropped, and the ledger records it. A generation published
// since stored was read is ErrGenerationConflict.
//
// data is a config file, or the stored document as an operator edited it
// (config.Includes.Sourced), which needs none of the folders its scopes came
// from. path is the daemon's config file: relative includes resolve beside it,
// and it is neither read nor written. instance names who holds the store.
// ending is told before it publishes of the Work the next daemon will end
// because of it, if any (ConfigService.Ends).
func PublishOffline(ctx context.Context, store storage.Store, now func() time.Time, registry config.Registry, path string, data []byte, stored uint64, normalized []byte, instance string, ending func([]runtime.WorkLeftBehind)) (*config.Snapshot, error) {
	c := &ConfigService{store: store, now: now, registry: registry, path: path, history: map[uint64]*config.Snapshot{}}
	inc := c.includes(normalized)
	inc.Sourced = true
	record := domain.AuditRecord{Actor: "system:offline", Action: AuditActionConfigOffline, Target: "config/generation"}
	if instance != "" {
		record.Detail = map[string]string{"instance": instance}
	}
	return c.publishStopped(ctx, data, inc, stored, record, ending)
}

// EndsOffline is Ends for a daemon that isn't running: what publishing data
// over the generation in store would end. store is only read. data and path are
// as PublishOffline takes them.
func EndsOffline(ctx context.Context, store storage.Viewer, now func() time.Time, registry config.Registry, path string, data []byte) (*config.Snapshot, []runtime.WorkLeftBehind, error) {
	var normalized []byte
	if err := store.View(ctx, func(tx storage.Tx) error {
		var err error
		_, normalized, err = StoredGenerationIn(tx)
		return err
	}); err != nil {
		return nil, nil, err
	}
	c := &ConfigService{store: readStore{store}, now: now, registry: registry, path: path}
	inc := c.includes(normalized)
	inc.Sourced = true
	snapshot, err := config.ValidateFile(data, registry, inc)
	if err != nil {
		return nil, nil, err
	}
	ends, err := c.Ends(ctx, snapshot)
	return snapshot, ends, err
}

// readStore is a store opened only to be read.
type readStore struct{ storage.Viewer }

func (readStore) Transact(context.Context, storage.Guard, func(storage.Tx) error) error {
	return storage.ErrReadOnly
}

// publishStopped validates data and publishes it over stored, with record in
// the same transaction naming both generations. ending, when given, is told
// first of the Work it will end, if any (Ends).
func (c *ConfigService) publishStopped(ctx context.Context, data []byte, inc config.Includes, stored uint64, record domain.AuditRecord, ending func([]runtime.WorkLeftBehind)) (*config.Snapshot, error) {
	snapshot, err := config.ValidateFile(data, c.registry, inc)
	if err != nil {
		return nil, err
	}
	if err = c.tellEnding(ctx, snapshot, ending); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	err = c.publishLocked(ctx, snapshot, stored, func(tx storage.Tx, generation uint64, hash string) error {
		r := record
		r.Outcome = domain.AuditOK
		r.Detail = map[string]string{"replaced_generation": u64(stored), "generation": u64(generation), "hash": hash}
		maps.Copy(r.Detail, record.Detail)
		_, err := tx.AppendAudit(r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

func (c *ConfigService) Current() (*config.Snapshot, uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.current, c.generation
}

// Holding runs fn with the current generation while no apply can commit,
// so what fn checks against it stays true until fn returns.
func (c *ConfigService) Holding(fn func(*config.Snapshot) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fn(c.current)
}

// Path is the config file the daemon saves applied generations to.
func (c *ConfigService) Path() string { return c.path }

// Registry returns the in-process registrations used for validation.
func (c *ConfigService) Registry() config.Registry { return c.registry }

// DiskStatus compares the config file with the committed generation without
// applying it: "current", "pending_edit" (valid but not applied), "invalid",
// "default" (no file, and the active generation is the default
// configuration), "missing" (no file, and a generation whose file has gone),
// "unreadable" or "unchecked": it can't be told whether the file is valid,
// because the extensions named couldn't be asked about what it gives them. It
// never returns file content or diagnostics text.
func (c *ConfigService) DiskStatus() (status string, unasked []string) {
	data, err := config.ReadFile(c.path)
	if errors.Is(err, fs.ErrNotExist) {
		if current, _ := c.Current(); current != nil && c.defaultHash != "" && current.Hash == c.defaultHash {
			return "default", nil
		}
		return "missing", nil
	}
	if err != nil {
		return "unreadable", nil
	}
	snapshot, err := config.ValidateFile(data, c.DiskRegistry, c.composing())
	var invalid *config.ValidationError
	if errors.As(err, &invalid) && len(invalid.Unasked) > 0 {
		return "unchecked", invalid.Unasked
	}
	if err != nil {
		return "invalid", nil
	}
	current, _ := c.Current()
	if current == nil || snapshot.Hash != current.Hash {
		return "pending_edit", nil
	}
	return "current", nil
}

// Validate is side-effect free. It composes the config file's includes from
// their folders; a folder that has gone keeps the committed generation's
// scopes, disabled.
func (c *ConfigService) Validate(data []byte) (*config.Snapshot, error) {
	return config.ValidateFile(data, c.registry, c.composing())
}

// ValidateCommitted is Validate for a caller who may not apply the config
// file (every role but admin): it reads no included folder but those the
// committed generation has scopes from.
func (c *ConfigService) ValidateCommitted(data []byte) (*config.Snapshot, error) {
	inc := c.composing()
	inc.CommittedOnly = true
	return config.ValidateFile(data, c.registry, inc)
}

// ValidateProposed is ValidateCommitted for a config an admin has yet to
// see, which may include a new folder: that include is left out rather than
// refused, and its folder is in skipped. The snapshot and its hash are then
// of the config without the folder, so only Validate's hash applies it.
func (c *ConfigService) ValidateProposed(data []byte) (s *config.Snapshot, skipped []string, err error) {
	inc := c.composing()
	inc.CommittedOnly, inc.Skipped = true, &skipped
	s, err = config.ValidateFile(data, c.registry, inc)
	return s, skipped, err
}

// Ends lists the unfinished Work that applying s would end, because s moves
// the entry it came from to another scope, or leave without news it follows,
// because s moves the entry that gives it (runtime.WouldLeaveBehind). Which
// sources s's entries read is for the extensions that own them to say
// (config.Snapshot.EntrySources).
func (c *ConfigService) Ends(ctx context.Context, s *config.Snapshot) ([]runtime.WorkLeftBehind, error) {
	declared, err := s.EntrySources(c.registry)
	if err != nil {
		return nil, err
	}
	// A namespace two entries declare stays with the one that has it.
	times := map[string]int{}
	for _, source := range declared {
		times[source.Namespace]++
	}
	sources := slices.DeleteFunc(declared, func(source extension.Source) bool { return times[source.Namespace] > 1 })
	slices.SortFunc(sources, func(a, b extension.Source) int { return strings.Compare(a.Namespace, b.Namespace) })
	return runtime.WouldLeaveBehind(ctx, c.store, c.now(), sources)
}

// tellEnding tells ending, when given, of the Work that publishing s will end,
// if any.
func (c *ConfigService) tellEnding(ctx context.Context, s *config.Snapshot, ending func([]runtime.WorkLeftBehind)) error {
	if ending == nil {
		return nil
	}
	ends, err := c.Ends(ctx, s)
	if err != nil {
		return err
	}
	if len(ends) > 0 {
		ending(ends)
	}
	return nil
}

// composing is includes over the committed generation.
func (c *ConfigService) composing() config.Includes {
	var previous []byte
	if current, _ := c.Current(); current != nil {
		previous = current.Normalized
	}
	return c.includes(previous)
}

// includes resolves include paths against the config file's directory, as
// the file applied through the API is saved there.
func (c *ConfigService) includes(previous []byte) config.Includes {
	return config.Includes{Base: filepath.Dir(c.path), Previous: previous}
}

// Apply fully revalidates, checks hash and generation, saves the file
// atomically (keeping last-good), then publishes the generation durably. A
// publish that is refused or fails puts both files back as they were.
//
// hash is the candidate's FileHash and expected the generation it was
// based on. Fragment applies to submitted includes don't stale either: a
// generation published since expected by fragment applies alone still
// counts as expected (only a config file apply since then conflicts), and
// the candidate is composed again over the latest fragments before it is
// published, so it never undoes a team's apply.
//
// record, when given, writes the apply's audit record in the transaction
// that publishes the generation, given its number and hash.
func (c *ConfigService) Apply(ctx context.Context, data []byte, hash string, expected uint64, record Recorder) (uint64, string, error) {
	for range fragmentRetries {
		_, generation := c.Current()
		snapshot, err := c.Validate(data)
		if err != nil {
			return 0, "", err
		}
		if snapshot.FileHash != hash {
			return 0, "", ErrHashMismatch
		}
		c.mu.Lock()
		if expected < c.fileGeneration || expected > c.generation {
			c.mu.Unlock()
			return 0, "", ErrGenerationConflict
		}
		if c.generation != generation {
			// A fragment apply committed while this one validated: compose
			// again over it.
			c.mu.Unlock()
			continue
		}
		undo, err := config.SaveUndoable(c.path, data)
		if err == nil {
			if err = c.publishLocked(ctx, snapshot, c.generation, record); err != nil && !c.committed(ctx, c.generation+1, snapshot) {
				if uerr := undo(); uerr != nil {
					err = errors.Join(err, fmt.Errorf("put the config file back: %w", uerr))
				}
			}
		}
		if err == nil {
			c.fileGeneration = c.generation
			if c.OnApply != nil {
				c.OnApply(ctx, snapshot, c.generation)
			}
		}
		next := c.generation
		c.mu.Unlock()
		if err != nil {
			return 0, "", err
		}
		return next, snapshot.Hash, nil
	}
	return 0, "", ErrGenerationConflict
}

// committed reports whether a publish that returned an error may have taken
// effect all the same (a connection lost during the commit): the store holds
// s as generation, or can't say. The saved file then stays, as it does after
// a crash.
func (c *ConfigService) committed(ctx context.Context, generation uint64, s *config.Snapshot) bool {
	// A canceled request is no reason to leave a refused file behind.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	stored, normalized, err := StoredGeneration(ctx, c.store, c.now)
	return err != nil || stored == generation && bytes.Equal(normalized, s.Normalized)
}

// Fragment reads the submitted include name from the committed generation.
func (c *ConfigService) Fragment(name string) (config.Fragment, uint64, error) {
	current, generation := c.Current()
	if current == nil {
		return config.Fragment{}, 0, config.ErrUnknownInclude
	}
	f, err := config.FragmentOf(current.Normalized, name)
	return f, generation, err
}

// ValidateFragment is the configuration that applying fragment to the submitted
// include name would publish now. It changes nothing. allowed is as for
// ApplyFragment.
func (c *ConfigService) ValidateFragment(name string, fragment []byte, allowed func(parent string) bool) (*config.Snapshot, error) {
	current, _ := c.Current()
	if current == nil {
		return nil, config.ErrUnknownInclude
	}
	before, err := config.FragmentOf(current.Normalized, name)
	if err != nil {
		return nil, err
	}
	if !allowed(before.Parent) {
		return nil, ErrIncludeMoved
	}
	return config.ApplyFragment(current.Normalized, name, fragment, c.registry)
}

// ApplyFragment replaces the submitted include name's scopes with fragment
// and publishes the result as the next generation. It is checked against
// the include's own hash, not the generation, so applies to two includes
// never conflict: it composes against the committed generation (config.
// ApplyFragment), and if another apply commits meanwhile, composes again
// against that one. allowed is asked about the include's parent each time,
// since a config file apply may have moved it; the config file on disk is
// neither read nor written. record is as for Apply.
func (c *ConfigService) ApplyFragment(ctx context.Context, name string, fragment []byte, expectedHash string, allowed func(parent string) bool, record Recorder) (uint64, string, error) {
	for range fragmentRetries {
		current, generation := c.Current()
		if current == nil {
			return 0, "", config.ErrUnknownInclude
		}
		before, err := config.FragmentOf(current.Normalized, name)
		if err != nil {
			return 0, "", err
		}
		if !allowed(before.Parent) {
			return 0, "", ErrIncludeMoved
		}
		if before.Hash != expectedHash {
			return 0, "", ErrFragmentConflict
		}
		snapshot, err := config.ApplyFragment(current.Normalized, name, fragment, c.registry)
		if err != nil {
			return 0, "", err
		}
		after, err := config.FragmentOf(snapshot.Normalized, name)
		if err != nil {
			return 0, "", err
		}
		c.mu.Lock()
		if c.generation != generation {
			c.mu.Unlock()
			continue
		}
		if snapshot.Hash == current.Hash {
			// Nothing changed: no new generation.
			c.mu.Unlock()
			return generation, after.Hash, nil
		}
		err = c.publishLocked(ctx, snapshot, generation, record)
		if err == nil && c.OnApply != nil {
			c.OnApply(ctx, snapshot, c.generation)
		}
		next := c.generation
		c.mu.Unlock()
		if err != nil {
			return 0, "", err
		}
		return next, after.Hash, nil
	}
	return 0, "", ErrGenerationConflict
}

func (c *ConfigService) publish(ctx context.Context, s *config.Snapshot, expected uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.publishLocked(ctx, s, expected, nil)
}

// Recorder writes an apply's audit record in the transaction that
// publishes its generation, given the generation's number and hash.
type Recorder func(tx storage.Tx, generation uint64, hash string) error

func (c *ConfigService) publishLocked(ctx context.Context, s *config.Snapshot, expected uint64, record Recorder) error {
	next := expected + 1
	err := c.store.Transact(ctx, storage.Guard{Now: c.now()}, func(tx storage.Tx) error {
		var active activation
		if b, err := tx.Get(configNamespace, "active"); err == nil {
			if err = json.Unmarshal(b, &active); err != nil {
				return err
			}
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if active.Generation != expected {
			return ErrGenerationConflict
		}
		wanted := map[domain.ID]bool{}
		for _, scope := range s.DomainScopes() {
			wanted[scope.ID] = true
			old, err := tx.Scope(scope.ID)
			if err == nil {
				if old.Name == scope.Name && old.ParentID == scope.ParentID && reflect.DeepEqual(old.Bindings, scope.Bindings) && reflect.DeepEqual(old.Routes, scope.Routes) && reflect.DeepEqual(old.Config, scope.Config) && reflect.DeepEqual(old.SecretRefs, scope.SecretRefs) {
					continue
				}
				if old.ParentID != scope.ParentID {
					if err = scopeIdle(tx, scope.ID); err != nil {
						return err
					}
				}
				err = tx.PutScope(scope, old.Revision)
			} else if errors.Is(err, storage.ErrNotFound) {
				err = tx.PutScope(scope, 0)
			}
			if err != nil {
				return err
			}
		}
		existing, err := tx.ListScopes()
		if err != nil {
			return err
		}
		committed, err := committedScopes(tx, active.Generation)
		if err != nil {
			return err
		}
		for _, scope := range existing {
			// Removal requires drained nonterminal Work; history keeps its
			// record. A stored scope the committed generation already lacks
			// isn't being removed by this publish, so its Work doesn't block
			// it: the operator resolves that Work through the usual controls.
			if !wanted[scope.ID] && (committed == nil || committed[scope.ID]) {
				if err = scopeIdle(tx, scope.ID); err != nil {
					return err
				}
			}
		}
		if err = runtime.SyncScopeStatesInTx(tx, scopesEnabled(s)); err != nil {
			return err
		}
		if err = tx.Put(configNamespace, "generation/"+u64(next), s.Normalized); err != nil {
			return err
		}
		// The old defaults are only in generations published before this
		// version: what this one holds is the operator's.
		if err = markDefaultsMigrated(tx); err != nil {
			return err
		}
		b, _ := json.Marshal(activation{Generation: next, Hash: s.Hash, ActivatedAt: c.now()})
		if err = tx.Put(configNamespace, "active", b); err != nil || record == nil {
			return err
		}
		return record(tx, next, s.Hash)
	})
	if err != nil {
		return err
	}
	c.current, c.generation = s, next
	c.history[next] = s
	return nil
}

// committedScopes is the set of scopes in the committed generation, or nil
// when that can't be read (none is committed, or its text no longer parses),
// so the caller treats every stored scope as possibly in it.
func committedScopes(tx storage.Tx, generation uint64) (map[domain.ID]bool, error) {
	if generation == 0 {
		return nil, nil
	}
	stored, err := tx.Get(configNamespace, "generation/"+u64(generation))
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	doc, err := config.Parse(stored)
	if err != nil {
		return nil, nil
	}
	scopes := make(map[domain.ID]bool, len(doc.Scopes))
	for _, scope := range doc.Scopes {
		scopes[domain.ID(scope.ID)] = true
	}
	return scopes, nil
}

// ScopeInUseError is a publish refused because a scope it would remove or
// reparent still has open Work.
type ScopeInUseError struct {
	Scope domain.ID
	Work  []domain.ID
}

// scopeInUseListed bounds how many Work IDs a refusal spells out.
const scopeInUseListed = 5

// Detail names the scope and its open Work, for the operator.
func (e *ScopeInUseError) Detail() string {
	shown := e.Work[:min(len(e.Work), scopeInUseListed)]
	ids := make([]string, len(shown))
	for i, id := range shown {
		ids[i] = string(id)
	}
	list := strings.Join(ids, ", ")
	if more := len(e.Work) - len(shown); more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	return fmt.Sprintf("scope %q has %d open Work (%s); finish or cancel it first", e.Scope, len(e.Work), list)
}

func (e *ScopeInUseError) Error() string { return ErrScopeInUse.Error() + ": " + e.Detail() }

// Is makes a ScopeInUseError match ErrScopeInUse.
func (e *ScopeInUseError) Is(target error) bool { return target == ErrScopeInUse }

// scopesEnabled is whether each scope of the generation is enabled.
func scopesEnabled(s *config.Snapshot) map[domain.ID]bool {
	out := make(map[domain.ID]bool, len(s.Scopes))
	for id, scope := range s.Scopes {
		out[id] = scope.Enabled
	}
	return out
}

func scopeIdle(tx storage.Tx, scope domain.ID) error {
	works, err := tx.QueryWorks(storage.WorkQuery{ScopeID: scope, States: storage.LiveWorkStates})
	if err != nil {
		return err
	}
	open := make([]domain.ID, len(works))
	for i, w := range works {
		open[i] = w.ID
	}
	slices.Sort(open)
	if len(open) > 0 {
		return &ScopeInUseError{Scope: scope, Work: open}
	}
	return nil
}

// Enabled reports the current effective enabled state; removed scopes are disabled.
func (c *ConfigService) Enabled(scope domain.ID) bool {
	s, _ := c.Current()
	e, ok := s.Scope(scope)
	return ok && e.Enabled
}

// Authorize is the runtime toolbelt ceiling: current config can only narrow.
func (c *ConfigService) Authorize(_ context.Context, check runtime.AuthorityCheck) error {
	s, _ := c.Current()
	if err := s.AuthorizeOperation(check.ScopeID, check.Binding, check.Operation); err != nil || check.WorkKind == "" {
		return err
	}
	return s.AuthorizeWorkKind(check.ScopeID, check.Binding, check.WorkKind)
}

// Access is the access config the current generation gives a binding for the
// extension named owner (extension.Authority.Access), nil for none. It is
// never the attempt's pinned one: an operator who takes something off a
// binding means it for the runs going on too. A scope or binding that is off or
// gone is refused (config.ErrDenied), since nil would say the binding has
// whatever its scope does.
func (c *ConfigService) Access(scope domain.ID, binding, owner string) (json.RawMessage, error) {
	current, _ := c.Current()
	s, ok := current.Scope(scope)
	if !ok || !s.Enabled {
		return nil, config.ErrDenied
	}
	b, ok := s.Binding(binding)
	if !ok {
		return nil, config.ErrDenied
	}
	return b.Access[owner], nil
}

// Refusal classifies a refused toolbelt call (runtime.ToolbeltOptions.Refusal)
// against the generation the call's execution is pinned to: an operation
// its binding's playbook declares is runtime.RefusalConfigDrift, the grant
// lagging what the playbook uses. The playbook was worked out when that
// generation was validated, so no executor is asked here.
func (c *ConfigService) Refusal(_ context.Context, check runtime.AuthorityCheck) string {
	if s := c.snapshotFor(check.Generation); s != nil && s.Declared(check.ScopeID, check.Binding, check.Operation) {
		return runtime.RefusalConfigDrift
	}
	return ""
}

func (c *ConfigService) snapshotFor(generation string) *config.Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, err := strconv.ParseUint(generation, 10, 64)
	if err != nil {
		return nil
	}
	if s := c.history[n]; s != nil {
		return s
	}
	var data []byte
	if storage.View(context.Background(), c.store, c.now(), func(tx storage.Tx) error {
		var e error
		data, e = tx.Get(configNamespace, "generation/"+u64(n))
		return e
	}) != nil {
		return nil
	}
	s, err := config.ValidateStored(data, c.registry)
	if err != nil {
		return nil
	}
	c.history[n] = s
	return s
}

// Grant returns the attempt's pinned binding operations, with those of the
// binding grants the attempt's Work opted into, intersected with the current
// ceiling, plus the registered emitted families and the pinned binding's
// connection.
//
// describe, when set, is what a kind of child Work in the scope is for (the
// route that binds it says), shown with the kinds the binding may ask for.
func (c *ConfigService) Grant(events func() []string, describe func(config.EffectiveScope, string) string) func(context.Context, runtime.AttemptState) (runtime.ToolbeltGrant, error) {
	return func(ctx context.Context, state runtime.AttemptState) (runtime.ToolbeltGrant, error) {
		grant := runtime.ToolbeltGrant{}
		pinned := c.snapshotFor(state.Generation)
		if pinned == nil {
			pinned, _ = c.Current()
		}
		scope, ok := pinned.Scope(state.ScopeID)
		if !ok {
			return grant, nil
		}
		binding, ok := scope.Binding(state.Binding.Name)
		if !ok {
			return grant, nil
		}
		grant.Connection = binding.Connection
		grant.Resource = binding.Resource.Declared()
		for _, g := range binding.Resources {
			grant.Resources = append(grant.Resources, g.Declared(c.registry.ResourceAccess[g.Provider]))
		}
		for _, kind := range binding.WorkKinds {
			if c.Authorize(ctx, runtime.AuthorityCheck{ScopeID: state.ScopeID, Binding: state.Binding.Name, Operation: extension.CreateWork, WorkKind: kind}) == nil {
				k := extension.WorkKind{Kind: kind}
				if describe != nil {
					k.Description = describe(*scope, kind)
				}
				grant.WorkKinds = append(grant.WorkKinds, k)
			}
		}
		ops := slices.Clone(binding.Operations)
		for _, g := range binding.Grants {
			if slices.Contains(state.Grants, g.Name) {
				ops = append(ops, g.Operations...)
			}
		}
		for _, op := range ops {
			if !slices.Contains(grant.Operations, op) && c.Authorize(ctx, runtime.AuthorityCheck{ScopeID: state.ScopeID, Binding: state.Binding.Name, Operation: op}) == nil {
				grant.Operations = append(grant.Operations, op)
			}
		}
		if events != nil {
			grant.EventTypes = events()
		}
		return grant, nil
	}
}

// Secrets resolves the attempt's pinned binding secret names, with those of
// the binding grants its Work took, that the current generation still grants,
// using current references (rotation affects future resolution). Nothing is
// cached across attempts or persisted. One that nothing is stored for is a
// runtime.MissingSecretError, which holds the Work until it is.
func (c *ConfigService) Secrets(resolver *config.Resolver) func(context.Context, runtime.AttemptState) (map[string]string, error) {
	return func(ctx context.Context, state runtime.AttemptState) (map[string]string, error) {
		scope, names, err := c.attemptSecrets(state)
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			return map[string]string{}, nil
		}
		values, err := resolver.ResolveNames(ctx, scope, names)
		if name, missing := config.MissingSecret(err); missing {
			return nil, &runtime.MissingSecretError{Name: name}
		}
		return values, err
	}
}

// SecretRefs are the references Secrets would resolve for the attempt.
func (c *ConfigService) SecretRefs(state runtime.AttemptState) ([]string, error) {
	scope, names, err := c.attemptSecrets(state)
	if err != nil {
		return nil, err
	}
	refs := make([]string, 0, len(names))
	for _, name := range names {
		refs = append(refs, scope.SecretRefs[name])
	}
	return refs, nil
}

// attemptSecrets are the names of the secrets the attempt is given (Secrets)
// and the current scope whose references they resolve through.
func (c *ConfigService) attemptSecrets(state runtime.AttemptState) (*config.EffectiveScope, []string, error) {
	pinned := c.snapshotFor(state.Generation)
	current, _ := c.Current()
	if pinned == nil {
		pinned = current
	}
	ps, ok := pinned.Scope(state.ScopeID)
	cs, cok := current.Scope(state.ScopeID)
	if !ok || !cok || !cs.Enabled {
		return nil, nil, config.ErrDenied
	}
	pb, ok := ps.Binding(state.Binding.Name)
	cb, cok := cs.Binding(state.Binding.Name)
	if !ok || !cok {
		return nil, nil, config.ErrDenied
	}
	var names []string
	still := cb.SecretNamesWith(state.Grants)
	for _, name := range pb.SecretNamesWith(state.Grants) {
		if slices.Contains(still, name) {
			names = append(names, name)
		}
	}
	return cs, names, nil
}

// Resource returns the attempt's pinned binding resource descriptor (provider
// and opaque config), or nil when the binding declares none. A pinned attempt
// keeps its generation's descriptor; the binding must still exist in an
// enabled scope of the current generation.
// Sandbox is the attempt's binding sandbox (B09) in the current config, so a
// changed policy applies from the next segment; nil when it declares none.
func (c *ConfigService) Sandbox(state runtime.AttemptState) (*config.Sandbox, error) {
	current, _ := c.Current()
	cs, ok := current.Scope(state.ScopeID)
	if !ok || !cs.Enabled {
		return nil, config.ErrDenied
	}
	b, ok := cs.Binding(state.Binding.Name)
	if !ok {
		return nil, config.ErrDenied
	}
	return b.Sandbox, nil
}

// Container is the attempt's binding container in the current config, so a
// changed grant applies from the next segment; nil when it declares none.
func (c *ConfigService) Container(state runtime.AttemptState) (*config.Container, error) {
	current, _ := c.Current()
	cs, ok := current.Scope(state.ScopeID)
	if !ok || !cs.Enabled {
		return nil, config.ErrDenied
	}
	b, ok := cs.Binding(state.Binding.Name)
	if !ok {
		return nil, config.ErrDenied
	}
	return b.Container, nil
}

// Isolation names the scope whose authorization requires the attempt's
// scope to run confined in the current config (runtime.SchedulerOptions.
// Isolation), or "" when none does, so a requirement added after an attempt
// was queued or parked holds when it launches. A scope or binding the
// current config no longer has is config.ErrDenied.
func (c *ConfigService) Isolation(_ context.Context, state runtime.AttemptState) (domain.ID, error) {
	current, _ := c.Current()
	cs, ok := current.Scope(state.ScopeID)
	if !ok || !cs.Enabled {
		return "", config.ErrDenied
	}
	if _, ok := cs.Binding(state.Binding.Name); !ok {
		return "", config.ErrDenied
	}
	if cs.Authorization.Isolation == "" {
		return "", nil
	}
	return cs.IsolationScope, nil
}

// BindingResource is the workspace resource the attempt's pinned binding
// declares (nil for none), as Grant pins it into the toolbelt's authority.
func (c *ConfigService) BindingResource(state runtime.AttemptState) *extension.BindingResource {
	pinned := c.snapshotFor(state.Generation)
	if pinned == nil {
		pinned, _ = c.Current()
	}
	if s, ok := pinned.Scope(state.ScopeID); ok {
		if b, ok := s.Binding(state.Binding.Name); ok {
			return b.Resource.Declared()
		}
	}
	return nil
}

// Connection is the connection the attempt's pinned binding names ("" for
// none), as Grant pins it into the toolbelt's authority.
func (c *ConfigService) Connection(state runtime.AttemptState) string {
	pinned := c.snapshotFor(state.Generation)
	if pinned == nil {
		pinned, _ = c.Current()
	}
	if s, ok := pinned.Scope(state.ScopeID); ok {
		if b, ok := s.Binding(state.Binding.Name); ok {
			return b.Connection
		}
	}
	return ""
}

// ResourceGrant is the resource the attempt's pinned binding grants under name,
// nil for none. A scope or binding the current config has turned off or dropped
// is refused (config.ErrDenied), as in Resource.
func (c *ConfigService) ResourceGrant(state runtime.AttemptState, name string) (*config.ResourceGrant, error) {
	b, err := c.resourceBinding(state)
	if err != nil {
		return nil, err
	}
	for _, g := range b.Resources {
		if g.Name == name {
			return &g, nil
		}
	}
	return nil, nil
}

// Resource is the workspace resource the attempt's pinned binding declares, nil
// for none.
func (c *ConfigService) Resource(state runtime.AttemptState) (*config.Resource, error) {
	b, err := c.resourceBinding(state)
	if err != nil {
		return nil, err
	}
	return b.Resource, nil
}

func (c *ConfigService) resourceBinding(state runtime.AttemptState) (*config.Binding, error) {
	pinned := c.snapshotFor(state.Generation)
	current, _ := c.Current()
	if pinned == nil {
		pinned = current
	}
	ps, ok := pinned.Scope(state.ScopeID)
	cs, cok := current.Scope(state.ScopeID)
	if !ok || !cok || !cs.Enabled {
		return nil, config.ErrDenied
	}
	pb, ok := ps.Binding(state.Binding.Name)
	if _, cok := cs.Binding(state.Binding.Name); !ok || !cok {
		return nil, config.ErrDenied
	}
	return &pb, nil
}
