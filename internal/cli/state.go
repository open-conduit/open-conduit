package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
)

// The offline recovery commands. internal/cli reaches the state directory
// only through functions the open-conduit entrypoint injects (Env.State),
// so neither the os binary nor this package imports SQLite or the backup
// composition.

// BackupInfo describes a published or verified bundle.
type BackupInfo struct {
	Path string `json:"path"`
	// Backend names the storage backend the bundle's snapshot is for.
	Backend string `json:"backend,omitempty"`
	Schema  uint32 `json:"schema"`
	// RecordFormat is the record format the bundle holds, left out for a
	// bundle from before bundles recorded one.
	RecordFormat uint32    `json:"record_format,omitempty"`
	Build        string    `json:"build"`
	CreatedAt    time.Time `json:"created_at"`
	Artifacts    int       `json:"artifacts"`
	// PreUpgrade is set on a bundle a daemon took before its first start on
	// a newer record format: what the state was at, and the build it left.
	PreUpgrade *PreUpgradeInfo `json:"pre_upgrade,omitempty"`
	// OmittedArtifacts counts references whose content retention expired.
	OmittedArtifacts int      `json:"omitted_artifacts,omitempty"`
	Scopes           []string `json:"scopes,omitempty"`
	// TokenFile is the fresh operator credential a restore wrote.
	TokenFile string `json:"token_file,omitempty"`
	// StartConfig is the config file a restore published as the active
	// generation, in place of the one the bundle was taken on.
	StartConfig string `json:"start_config,omitempty"`
	// ConfigGeneration is the committed config generation a restore
	// brought back (0 when the bundle holds none): the daemon starts from
	// it, and `config export` writes it out as a file.
	ConfigGeneration uint64 `json:"config_generation,omitempty"`
	// ConfigProblems are why the restored generation doesn't validate
	// against the packages installed here: a type no installed or bundled
	// package provides (unknown_registration), a package that couldn't
	// start, an entry a package rejects. With any, the daemon doesn't start
	// from the generation: it publishes the config file over it when the
	// file validates, and otherwise refuses to start.
	ConfigProblems []ConfigEntry `json:"config_problems,omitempty"`
	// Authenticity is what checking the bundle's signature found: verified
	// (a trusted key signed it), unverified (signed, with no trust key to
	// check it against) or unsigned. SigningKey is the key's ID.
	Authenticity string `json:"authenticity,omitempty"`
	SigningKey   string `json:"signing_key,omitempty"`
	// InPlace is what an in-place restore did to the state directory.
	InPlace *InPlaceReport `json:"in_place,omitempty"`
}

// PreUpgradeInfo labels a pre-upgrade bundle.
type PreUpgradeInfo struct {
	RecordFormat uint32 `json:"record_format"`
	Schema       uint32 `json:"schema"`
	FromBuild    string `json:"from_build"`
}

// InPlaceReport is what `backup restore --in-place` (or `serve --restore`)
// did to the daemon's own state directory.
type InPlaceReport struct {
	StateDir string `json:"state_dir"`
	// AlreadyRestored is set when serve --restore found the directory
	// already restored from this bundle and changed nothing.
	AlreadyRestored bool `json:"already_restored,omitempty"`
	// MovedAside is the before-restore-* directory the replaced state went
	// to, and MovedItems what went there (paths relative to the state
	// directory). Delete it once the restored instance has run for a while.
	MovedAside string   `json:"moved_aside,omitempty"`
	MovedItems []string `json:"moved_items,omitempty"`
	// RemovedRuns are the executions whose toolbelt run directories and
	// sockets were removed, since the restored database doesn't know them.
	RemovedRuns []string `json:"removed_runs,omitempty"`
	// RemovedStages are stages earlier restores left when they stopped
	// before their swap began.
	RemovedStages []string `json:"removed_stages,omitempty"`
	// LaterTimeline is what stays in the directory from after the bundle,
	// with what happens to each: reported, never deleted.
	LaterTimeline []LaterEntry `json:"later_timeline,omitempty"`
	// Check is the state check of the restored directory.
	Check *StateReport `json:"check,omitempty"`
}

// LaterEntry is one part of the state directory an in-place restore left
// in place, and what becomes of it.
type LaterEntry struct {
	Path string `json:"path"`
	Note string `json:"note"`
}

// ConfigEntry is one config diagnostic a restore reports, by its path in
// the config document and its code (as config check reports them).
type ConfigEntry struct {
	Path    string `json:"path,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// StateCheck is one offline diagnosis line.
type StateCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ScopeState is a scope's nonterminal coordination state.
type ScopeState struct {
	ID               string         `json:"id"`
	Works            map[string]int `json:"works"`
	LiveExecutions   int            `json:"live_executions"`
	ActiveWaits      int            `json:"active_waits"`
	Drained          bool           `json:"drained"`
	DrainBlockedWork []string       `json:"drain_blocked_work,omitempty"`
}

// StateReport is `state check`'s offline diagnosis of a stopped instance.
type StateReport struct {
	StateDir string       `json:"state_dir"`
	OK       bool         `json:"ok"`
	Checks   []StateCheck `json:"checks"`
	Scopes   []ScopeState `json:"scopes,omitempty"`
}

// RestoreOptions are `backup restore`'s choices for the restored
// directory. Without ArtifactBackend its artifacts go to the file store in
// the directory; with one they are imported into that registered artifact
// backend at ArtifactLocation (which must be empty) and the directory's
// storage.json records it.
type RestoreOptions struct {
	ArtifactBackend  string
	ArtifactLocation string
	// ArtifactCommand is the absolute path of the provider executable that
	// serves ArtifactBackend, when it isn't built into this binary.
	ArtifactCommand string
	// ArtifactArgs are the arguments ArtifactCommand is started with.
	ArtifactArgs []string
	// ArchiveBackend and ArchiveLocation are the event archive a bundle's
	// archived Events go to (--archive, --archive-location), which must
	// hold none yet; the directory's storage.json records it. Empty is the
	// built-in archive in the directory.
	ArchiveBackend, ArchiveLocation string
	// DatabaseLocation is where the bundle's backend restores its database,
	// in that backend's terms (a path, a connection string). It must hold no
	// state, and the directory's storage.json records it. Empty is conduit.db
	// in the directory.
	DatabaseLocation string
	// DatabaseBackend names the storage backend the database is restored
	// into (--database-backend), and the directory's storage.json records
	// it. Empty is the bundle's own. Another converts the bundle's state
	// into that backend, when both backends can (storage.Dumper,
	// storage.Importer).
	DatabaseBackend string
	// DatabasePassword is where the restore takes the password for
	// DatabaseLocation from, asked as each of its connections opens, and
	// what the directory's storage.json records as the database's password
	// (--database-password-command, --database-password-file). nil uses the
	// environment's credentials and records none.
	DatabasePassword *PasswordSource
	// ArchivePassword is DatabasePassword for ArchiveLocation
	// (--archive-password-command, --archive-password-file).
	ArchivePassword *PasswordSource
	// ConfigPath is the config file the restored directory will run with:
	// its installed packages are the ones the restored generation is
	// checked against.
	ConfigPath string
	// PolicyPath is the daemon's policy (--policy, OPEN_CONDUIT_POLICY),
	// which the restored or start config is checked against. A path that
	// can't be read refuses the restore before it changes anything.
	PolicyPath string
	// StartConfig is a config file to start on in place of the generation
	// the bundle was taken on, for a restore onto another machine. It is
	// published with the restore or the restore publishes nothing, and the
	// packages it is checked against are those beside it.
	StartConfig string
	// Ending, when set, is told before StartConfig is published of the
	// unfinished Work that the daemon starting on it affects, if any.
	Ending func(MovedWork)
	// TakeOverStorage replaces another installation's claim on a named
	// artifact location or event archive (--take-over-storage) rather
	// than refusing the restore. That installation, if it still runs, is
	// refused its storage from then on.
	TakeOverStorage bool
	// Once makes an in-place restore a no-op when the directory was
	// already restored from this bundle (serve --restore, which runs on
	// every start).
	Once bool
	// TrustKeys are public keys to accept besides the config file's
	// settings.backup.trust_keys, for a host that has lost its config.
	TrustKeys []string
	// AcceptUnsigned lets a bundle with no signature through when trust
	// keys are configured. A bundle with a wrong signature is still refused.
	AcceptUnsigned bool
}

// PasswordSource names where a password comes from, never the password: a
// command (an absolute path, run with Args) that prints it, or a file that
// holds it.
type PasswordSource struct {
	Command string
	Args    []string
	File    string
}

// passwordSource is the source a command's password flags name, or nil
// when they name none. Which one they name is checked where the restore
// uses it.
func passwordSource(command, file string, args []string) *PasswordSource {
	if command == "" && file == "" && len(args) == 0 {
		return nil
	}
	return &PasswordSource{Command: command, Args: args, File: file}
}

// ReplicaOptions are `backup restore-replica`'s choices: a restore's, and
// where copies of the file artifact store and event archive survive.
type ReplicaOptions struct {
	RestoreOptions
	ArtifactsFrom string
	ArchiveFrom   string
}

// ReplicaInfo is what a replica restore published and what it couldn't bring
// back. Missing content is recorded as lost in the restored database, so later
// backups go on working without it.
type ReplicaInfo struct {
	Path             string        `json:"path"`
	TokenFile        string        `json:"token_file,omitempty"`
	Scopes           []string      `json:"scopes,omitempty"`
	Drained          bool          `json:"drained"`
	Artifacts        int           `json:"artifacts"`
	MissingArtifacts []string      `json:"missing_artifacts,omitempty"`
	ArchivedEvents   int           `json:"archived_events"`
	MissingEvents    []string      `json:"missing_events,omitempty"`
	StartConfig      string        `json:"start_config,omitempty"`
	ConfigGeneration uint64        `json:"config_generation,omitempty"`
	ConfigProblems   []ConfigEntry `json:"config_problems,omitempty"`
	// InPlace is what restoring into the state directory itself did. Its
	// already_restored says the directory held state and was left alone, and
	// Drained then says nothing about it: only a run that restored the
	// replica or finished its swap sets it.
	InPlace *InPlaceReport `json:"in_place,omitempty"`
}

// BackupOptions are `backup create`'s choices.
type BackupOptions struct {
	// ConfigPath is the config file whose settings.backup.signing_key signs
	// the bundle.
	ConfigPath string
	// Unsigned publishes without signing even when a key is configured.
	Unsigned bool
}

// DestinationBundles are the complete bundles one destination holds.
type DestinationBundles struct {
	Destination string   `json:"destination"`
	Bundles     []string `json:"bundles"`
}

// PruneOptions are `backup prune`'s choices: keep the newest Keep scheduled
// bundles, and any made within KeepWithin, counting only bundles that pass
// the trust keys (settings.backup.trust_keys and TrustKeys) or, with
// AcceptUnsigned, carry no signature.
type PruneOptions struct {
	ConfigPath     string
	Keep           int
	KeepWithin     time.Duration
	TrustKeys      []string
	AcceptUnsigned bool
}

// DestinationPrune is what a prune did: the complete bundles kept, the
// bundles removed (cut-short ones included), the complete bundles left in
// place because they failed the trust check (each with why), how many
// shared parts went, and how many unneeded names it left because something
// was stored under them recently (a shipment may be in flight).
type DestinationPrune struct {
	Destination string   `json:"destination"`
	Kept        []string `json:"kept"`
	Removed     []string `json:"removed"`
	Untrusted   []string `json:"untrusted,omitempty"`
	Parts       int      `json:"parts_removed"`
	Recent      int      `json:"left_recent"`
}

// KeyPair is a new signing key: the private half went to Path.
type KeyPair struct {
	Path      string `json:"path"`
	PublicKey string `json:"public_key"`
}

// StateOps are the offline state-directory operations. Each takes the
// state directory's exclusive daemon lock, so it refuses to run while a
// daemon owns the directory.
type StateOps struct {
	// Leftovers finds the copies of the state that killed commands left in
	// the temporary directory, and ClearLeftovers removes those there and in
	// each of beside, but for any a running command holds.
	Leftovers      func() ([]Leftover, error)
	ClearLeftovers func(beside ...string) ([]Leftover, error)
	// Keygen makes a signing key's private and public text forms.
	Keygen  func() (private, public string, err error)
	Backup  func(ctx context.Context, stateDir, destination, build string, o BackupOptions) (BackupInfo, error)
	Verify  func(ctx context.Context, bundle string, o RestoreOptions) (BackupInfo, error)
	Restore func(ctx context.Context, bundle, destination string, o RestoreOptions) (BackupInfo, error)
	// RestoreInPlace restores a bundle into stateDir itself, moving the
	// state it replaces aside.
	RestoreInPlace func(ctx context.Context, bundle, stateDir string, o RestoreOptions) (BackupInfo, error)
	// RestoreReplica publishes a new state directory from a raw database
	// replica, drained.
	RestoreReplica func(ctx context.Context, replica, destination string, o ReplicaOptions) (ReplicaInfo, error)
	// RestoreReplicaInPlace restores a replica into stateDir itself, when it
	// holds no database. With Once, one that does is left as it is.
	RestoreReplicaInPlace func(ctx context.Context, replica, stateDir string, o ReplicaOptions) (ReplicaInfo, error)
	// ListDestination names the complete bundles a configured destination
	// holds, and FetchBundle downloads one into an absent directory,
	// authenticating it.
	ListDestination func(ctx context.Context, name string, o RestoreOptions) (DestinationBundles, error)
	FetchBundle     func(ctx context.Context, name, bundle, destination string, o RestoreOptions) (BackupInfo, error)
	// PruneDestination removes a destination's bundles beyond those kept,
	// and the shared parts no remaining bundle names.
	PruneDestination func(ctx context.Context, name string, o PruneOptions) (DestinationPrune, error)
	Check            func(ctx context.Context, stateDir string) (StateReport, error)
	// FirstStart is what the first start of a release storing state at
	// formats will do to the state in stateDir, nil when that is nothing out
	// of the ordinary or isn't known.
	FirstStart      func(ctx context.Context, stateDir string, formats upgrade.Formats) *FirstStart
	RecoverOperator func(ctx context.Context, stateDir, tokenPath string) error
	// LastStop reads a stopped daemon's record of its latest stop while
	// quiescent.
	LastStop func(ctx context.Context, stateDir string) (LastStop, error)
	// LastStopIn reads it from a store named by its location alone, with
	// no state directory.
	LastStopIn func(ctx context.Context, at StoreLocation) (LastStop, error)
	// ReleaseStop and ReleaseStopIn release that stop, so the next start
	// under --after-stop park runs instead of parking.
	ReleaseStop   func(ctx context.Context, stateDir string) (LastStop, error)
	ReleaseStopIn func(ctx context.Context, at StoreLocation) (LastStop, error)
	// ExportConfig reads the stored config generation, and ApplyConfig
	// publishes a document over it, with no daemon serving the state. Each
	// takes the store from at when it names a location, else from stateDir.
	// ending is told before the publish of the unfinished Work it affects, if any.
	ExportConfig func(ctx context.Context, stateDir string, at StoreLocation) (StoredConfig, error)
	ApplyConfig  func(ctx context.Context, stateDir string, at StoreLocation, data []byte, o OfflineApply, ending func(MovedWork)) (OfflineApplied, error)
	// EndsWork lists the unfinished Work that applying the config file data at
	// configPath would affect, with no daemon serving the state in stateDir.
	EndsWork func(ctx context.Context, stateDir, configPath string, data []byte) (MovedWork, error)
}

// MovedWork is the unfinished Work that a config affects by moving an entry to
// another scope: what it ends, and what goes on without news it follows.
type MovedWork struct {
	Ends    []client.EndedWork
	Unheard []client.UnheardWork
}

// StoredConfig is the stored config generation as a document to edit.
type StoredConfig struct {
	Generation string
	Text       []byte
}

// OfflineApply is what `config apply --offline` checks a document against.
type OfflineApply struct {
	// ConfigPath is the daemon's config file: the packages installed beside
	// it validate the document, and its relative includes resolve there.
	ConfigPath string
	// PolicyPath is the daemon's policy (OPEN_CONDUIT_POLICY).
	PolicyPath string
	// Generation, when set, is the only stored generation it may replace.
	Generation string
}

// OfflineApplied is the generation an offline apply published, or, with
// Problems, why the document doesn't validate, in which case nothing changed.
type OfflineApplied struct {
	Generation         string        `json:"generation"`
	Hash               string        `json:"hash"`
	ReplacedGeneration string        `json:"replaced_generation"`
	Problems           []ConfigEntry `json:"-"`
}

// StoreLocation names coordination storage without a state directory: its
// backend (sqlite when empty), its location and, for a backend that
// connects to a server, where its password comes from.
type StoreLocation struct {
	Backend  string
	Location string
	Password *PasswordSource
}

// LastStop is `quiescence last-stop`: the latest stop while quiescent (nil
// when there has been none), and the latest start when one came after it,
// in which case the record no longer says when the daemon is next due.
// NoState says the store holds no state at all yet, so there is no stop.
// Schema names the document's version (open-conduit.last-stop.v1); the
// state directory is there only when the record was read through one.
type LastStop struct {
	Schema       string                       `json:"schema"`
	StateDir     string                       `json:"state_dir,omitempty"`
	Stop         *client.QuiescenceStopRecord `json:"stop"`
	StartedAfter *time.Time                   `json:"started_after,omitempty"`
	// ReleasedAt is when an operator released the stop, if one has.
	ReleasedAt *time.Time `json:"released_at,omitempty"`
	NoState    bool       `json:"no_state,omitempty"`
}

// backup implements `backup create|verify|restore`.
func (o *operator) backup(args []string) int {
	if o.env.State == nil {
		return usageError(o.errOut, "offline state commands are not available in this binary")
	}
	if len(args) < 2 {
		return usageError(o.errOut, "expected backup keygen FILE | backup create DEST [--unsigned] | backup verify BUNDLE | backup restore BUNDLE (--to DIR | --in-place) [--start-config FILE] [--database-backend NAME] [--database-location LOC [--database-password-command PATH [--database-password-arg ARG]... | --database-password-file PATH]] [--archive NAME --archive-location LOC [--archive-password-command PATH [--archive-password-arg ARG]... | --archive-password-file PATH]] [--artifacts NAME --artifacts-location LOC [--artifacts-command PATH [--artifacts-arg ARG]...]] [--trust-key KEYS] [--accept-unsigned] [--take-over-storage] [--config FILE] | backup restore-replica DATABASE --to DIR [--artifacts-from DIR | --artifacts NAME --artifacts-location LOC] [--archive-from DIR] [--start-config FILE] | backup list DESTINATION | backup fetch DESTINATION BUNDLE DIR [--trust-key KEYS] [--accept-unsigned] | backup prune DESTINATION --keep N [--keep-within DURATION] [--trust-key KEYS] [--accept-unsigned]")
	}
	f := newFlags("backup", "to", "database-backend", "database-location", "database-password-command", "database-password-file", "artifacts", "artifacts-location", "archive", "archive-location", "archive-password-command", "archive-password-file", "artifacts-command", "artifacts-from", "archive-from", "config", "start-config", "trust-key")
	artifactArgs := f.repeated("artifacts-arg")
	databasePasswordArgs := f.repeated("database-password-arg")
	archivePasswordArgs := f.repeated("archive-password-arg")
	inPlace := f.fs.Bool("in-place", false, "")
	unsigned := f.fs.Bool("unsigned", false, "")
	acceptUnsigned := f.fs.Bool("accept-unsigned", false, "")
	takeOver := f.fs.Bool("take-over-storage", false, "")
	keep := f.fs.Int("keep", 0, "")
	keepWithin := f.fs.Duration("keep-within", 0, "")
	pos, err := f.parse(args[1:])
	want := 1
	if args[0] == "fetch" {
		want = 3
	}
	if err != nil || len(pos) != want {
		if want == 3 {
			return usageError(o.errOut, "expected backup fetch DESTINATION BUNDLE DIR")
		}
		return usageError(o.errOut, "expected one path")
	}
	// Where the command writes, and so where one like it that was killed left
	// what it had written. An in-place restore clears its own directory.
	var beside []string
	switch to := f.get("to"); {
	case args[0] == "create":
		beside = append(beside, filepath.Dir(o.abs(pos[0])))
	case args[0] == "fetch":
		beside = append(beside, filepath.Dir(o.abs(pos[2])))
	case to != "":
		beside = append(beside, filepath.Dir(o.abs(to)))
	}
	cx, cancel := o.offline(beside...)
	defer cancel()
	trust := splitKeys(f.get("trust-key"))
	databasePassword := passwordSource(f.get("database-password-command"), o.abs(f.get("database-password-file")), *databasePasswordArgs)
	archivePassword := passwordSource(f.get("archive-password-command"), o.abs(f.get("archive-password-file")), *archivePasswordArgs)
	if args[0] != "restore" && (databasePassword != nil || archivePassword != nil) {
		return usageError(o.errOut, "--database-password-command, --database-password-file, --archive-password-command and --archive-password-file (and their -arg) go with backup restore BUNDLE --database-location LOC or --archive-location LOC")
	}
	if args[0] != "restore" && f.get("database-backend") != "" {
		return usageError(o.errOut, "--database-backend goes with backup restore BUNDLE, to restore its state into another storage backend")
	}
	if args[0] != "prune" && (*keep != 0 || *keepWithin != 0) {
		return usageError(o.errOut, "--keep and --keep-within go with backup prune DESTINATION")
	}
	switch args[0] {
	case "prune":
		if *keep < 1 || *keepWithin < 0 {
			return usageError(o.errOut, "backup prune DESTINATION needs --keep N (1 or more), and takes --keep-within DURATION to keep bundles newer than that too")
		}
		return o.emit(o.env.State.PruneDestination(cx, pos[0], PruneOptions{ConfigPath: o.configPath(f.get("config")), Keep: *keep, KeepWithin: *keepWithin, TrustKeys: trust, AcceptUnsigned: *acceptUnsigned}))
	case "list":
		return o.emit(o.env.State.ListDestination(cx, pos[0], RestoreOptions{ConfigPath: o.configPath(f.get("config"))}))
	case "fetch":
		return o.emit(o.env.State.FetchBundle(cx, pos[0], pos[1], o.abs(pos[2]), RestoreOptions{ConfigPath: o.configPath(f.get("config")), TrustKeys: trust, AcceptUnsigned: *acceptUnsigned}))
	case "keygen":
		return o.emit(o.backupKeygen(o.abs(pos[0])))
	case "create":
		return o.emit(o.env.State.Backup(cx, o.stateDir(), o.abs(pos[0]), o.build, BackupOptions{ConfigPath: o.configPath(f.get("config")), Unsigned: *unsigned}))
	case "verify":
		return o.emit(o.env.State.Verify(cx, o.abs(pos[0]), RestoreOptions{ConfigPath: o.configPath(f.get("config")), TrustKeys: trust, AcceptUnsigned: *acceptUnsigned}))
	case "restore":
		ro := RestoreOptions{DatabaseLocation: f.get("database-location"), DatabaseBackend: f.get("database-backend"), DatabasePassword: databasePassword, ArchivePassword: archivePassword, ArchiveBackend: f.get("archive"), ArchiveLocation: f.get("archive-location"), ArtifactBackend: f.get("artifacts"), ArtifactLocation: f.get("artifacts-location"), ArtifactCommand: f.get("artifacts-command"), ArtifactArgs: *artifactArgs, ConfigPath: o.configPath(f.get("config")), PolicyPath: o.abs(o.env.Getenv("OPEN_CONDUIT_POLICY")), TrustKeys: trust, AcceptUnsigned: *acceptUnsigned, TakeOverStorage: *takeOver}
		if v := f.get("start-config"); v != "" {
			ro.StartConfig = o.abs(v)
			ro.Ending = o.startEnds
		}
		switch {
		case *inPlace && f.get("to") != "":
			return usageError(o.errOut, "backup restore takes --to DIR (a new directory) or --in-place (the daemon's own), not both")
		case *inPlace:
			return o.restoredInPlace(o.env.State.RestoreInPlace(cx, o.abs(pos[0]), o.stateDir(), ro))
		case f.get("to") == "":
			return usageError(o.errOut, "backup restore needs --to DIR (an absent directory) or --in-place (the daemon's own state directory, with the daemon stopped)")
		}
		return o.emit(o.env.State.Restore(cx, o.abs(pos[0]), o.abs(f.get("to")), ro))
	case "restore-replica":
		if f.get("archive") != "" || f.get("archive-location") != "" {
			return usageError(o.errOut, "backup restore-replica restores archived Events into the new directory's own archive (--archive-from DIR): --archive and --archive-location go with backup restore BUNDLE")
		}
		if (f.get("to") != "") == *inPlace {
			return usageError(o.errOut, "backup restore-replica needs --to DIR (an absent directory) or --in-place (the daemon's own state directory, holding no database, with the daemon stopped)")
		}
		ro := ReplicaOptions{RestoreOptions: RestoreOptions{ArtifactBackend: f.get("artifacts"), ArtifactLocation: f.get("artifacts-location"), ArtifactCommand: f.get("artifacts-command"), ArtifactArgs: *artifactArgs, DatabaseLocation: f.get("database-location"), ConfigPath: o.configPath(f.get("config")), PolicyPath: o.abs(o.env.Getenv("OPEN_CONDUIT_POLICY"))}}
		if v := f.get("start-config"); v != "" {
			ro.StartConfig = o.abs(v)
			ro.Ending = o.startEnds
		}
		if v := f.get("artifacts-from"); v != "" {
			ro.ArtifactsFrom = o.abs(v)
		}
		if v := f.get("archive-from"); v != "" {
			ro.ArchiveFrom = o.abs(v)
		}
		if *inPlace {
			info, err := o.env.State.RestoreReplicaInPlace(cx, o.abs(pos[0]), o.stateDir(), ro)
			return o.restoredReplica(info, err)
		}
		return o.emit(o.env.State.RestoreReplica(cx, o.abs(pos[0]), o.abs(f.get("to")), ro))
	}
	return usageError(o.errOut, "expected backup keygen|create|verify|restore|restore-replica|list|fetch")
}

// startEnds prints the unfinished Work that starting on a restore's start config
// affects.
func (o *operator) startEnds(works MovedWork) { o.sayEnds("Starting on this config", works) }

// splitKeys reads a comma-separated --trust-key.
func splitKeys(text string) []string {
	var out []string
	for _, k := range strings.Split(text, ",") {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, k)
		}
	}
	return out
}

// backupKeygen writes a new signing key to an absent owner-only file and
// returns its public half. The private key is never printed.
func (o *operator) backupKeygen(path string) (KeyPair, error) {
	private, public, err := o.env.State.Keygen()
	if err != nil {
		return KeyPair{}, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return KeyPair{}, err
	}
	_, err = f.WriteString(private + "\n")
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return KeyPair{}, err
	}
	return KeyPair{Path: path, PublicKey: public}, nil
}

// restoredReplica prints an in-place replica restore's report, and fails when
// the restored directory's state check found problems.
func (o *operator) restoredReplica(info ReplicaInfo, err error) int {
	code := o.emit(info, err)
	if code == 0 && info.InPlace != nil && info.InPlace.Check != nil && !info.InPlace.Check.OK {
		return 1
	}
	return code
}

// restoredInPlace prints an in-place restore's report, and fails when the
// restored directory's state check found problems.
func (o *operator) restoredInPlace(info BackupInfo, err error) int {
	if code := o.emit(info, err); code != 0 {
		return code
	}
	if info.InPlace != nil && info.InPlace.Check != nil && !info.InPlace.Check.OK {
		fmt.Fprintln(o.errOut, "open-conduit: the restored state directory has problems (in_place.check)")
		return 1
	}
	return 0
}

// state implements `state check`.
func (o *operator) state(args []string) int {
	if o.env.State == nil {
		return usageError(o.errOut, "offline state commands are not available in this binary")
	}
	if len(args) == 0 || args[0] != "check" {
		return usageError(o.errOut, "expected state check [--json]")
	}
	asJSON := len(args) == 2 && args[1] == "--json"
	if len(args) > 2 || len(args) == 2 && !asJSON {
		return usageError(o.errOut, "expected state check [--json]")
	}
	cx, cancel := o.offline()
	defer cancel()
	r, err := o.env.State.Check(cx, o.stateDir())
	if err != nil {
		return o.emit(nil, err)
	}
	if asJSON {
		o.emit(r, nil)
	} else {
		fmt.Fprintf(o.out, "State directory %s: %s\n", r.StateDir, map[bool]string{true: "ok", false: "PROBLEMS FOUND"}[r.OK])
		for _, c := range r.Checks {
			fmt.Fprintf(o.out, "  %-5s %-12s %-22s %s\n", c.Status, c.Name, c.Code, c.Message)
		}
		for _, s := range r.Scopes {
			fmt.Fprintf(o.out, "  scope %s: works %v, live executions %d, active waits %d, drained %s\n", s.ID, s.Works, s.LiveExecutions, s.ActiveWaits, strconv.FormatBool(s.Drained))
		}
	}
	if !r.OK {
		return 1
	}
	return 0
}

// recoverOperator implements `auth recover`: the locked local credential
// reset for a lost or ambiguous operator token (B05).
func (o *operator) recoverOperator() int {
	if o.env.State == nil {
		return usageError(o.errOut, "offline state commands are not available in this binary")
	}
	cx, cancel := o.offline()
	defer cancel()
	path := o.tokenPath()
	if err := o.env.State.RecoverOperator(cx, o.stateDir(), path); err != nil {
		return o.emit(nil, err)
	}
	return o.emit(map[string]string{"token_file": path, "note": "every earlier operator credential is revoked"}, nil)
}
