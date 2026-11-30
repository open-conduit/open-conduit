package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/backup"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/protocol/artifactstore"
	"github.com/open-conduit/open-conduit/storage"

	// SQLite is the default backend and is always built in. Another
	// backend is offered by building its package into the binary, which
	// registers it with storage.RegisterBackend from its init.
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
)

// storageFile is a state directory's choice of coordination backend,
// artifact backend and event archive backend. It lives in the state directory rather than the config
// file because the config's generations are stored in the coordination
// state itself, and because the offline state commands (backup, state
// check, auth recover) have only the state directory to go on. Without it
// the directory uses SQLite at conduit.db, the file store at artifacts and
// SQLite's event archive at archive.
const storageFile = "storage.json"

// storageChoice is storage.json:
//
//	{"backend": "sqlite", "location": "/abs/path/conduit.db",
//	 "artifacts": {"backend": "files", "location": "/abs/path/artifacts"}}
//
// backend names a registered storage.Backend; location is handed to it
// verbatim (an absolute path, a connection string), and the backend
// refuses one it cannot resolve the same way from every process. An
// omitted location is <state>/conduit.db. The backend's Open owns what
// the location names, so a location two state directories share is open
// in one daemon at a time. artifacts names a registered
// storage.ArtifactBackend and its location the same way; without it the
// store is the file store at <state>/artifacts. With a command, artifacts
// names a provider executable instead (protocol/artifactstore), started
// with args, so a store can be installed without rebuilding the binary:
//
//	"artifacts": {"backend": "s3", "command": "/usr/local/bin/open-conduit",
//	              "args": ["extension-run", "aws", "artifact-provider"],
//	              "location": "s3://bucket/prefix?region=eu-west-2"}
//
// archive names a registered storage.EventArchiveBackend and its location
// the same way; without it the archive is SQLite's at <state>/archive.
// password names where a backend that connects to a server takes its
// password from, asked as each connection opens (passwordChoice), and
// archive takes one of its own the same way.
type storageChoice struct {
	Backend   string           `json:"backend"`
	Location  string           `json:"location,omitempty"`
	Artifacts *artifactsChoice `json:"artifacts,omitempty"`
	Archive   *archiveChoice   `json:"archive,omitempty"`
	// Password is where the backend takes its password from, for one that
	// connects to a server (passwordChoice).
	Password *passwordChoice `json:"password,omitempty"`
}

// archiveChoice is storage.json's event archive backend.
type archiveChoice struct {
	Backend  string `json:"backend"`
	Location string `json:"location,omitempty"`
	// Password is as storageChoice's, for the archive's backend.
	Password *passwordChoice `json:"password,omitempty"`
}

// artifactsChoice is storage.json's artifact backend.
type artifactsChoice struct {
	Backend  string `json:"backend"`
	Location string `json:"location,omitempty"`
	// Command is the absolute path of a provider executable serving this
	// backend. A state directory is the operator's own: a restore writes
	// this from the operator's flags and never takes it from a bundle.
	Command string `json:"command,omitempty"`
	// Args are the arguments Command is started with, from the same
	// place.
	Args []string `json:"args,omitempty"`
}

// backend resolves the choice: its provider, or a built-in backend.
func (c artifactsChoice) resolve() (storage.ArtifactBackend, error) {
	if c.Command == "" {
		if len(c.Args) > 0 {
			return nil, fmt.Errorf("artifact backend %q has args but no command: %w", c.Backend, storage.ErrInvalid)
		}
		return storage.LookupArtifactBackend(c.Backend)
	}
	if !filepath.IsAbs(c.Command) {
		return nil, fmt.Errorf("artifact provider command %q is not an absolute path: %w", c.Command, storage.ErrInvalid)
	}
	if c.Location == "" {
		return nil, fmt.Errorf("artifact provider %q needs a location: %w", c.Backend, storage.ErrInvalid)
	}
	if _, err := storage.LookupArtifactBackend(c.Backend); err == nil {
		return nil, fmt.Errorf("artifact provider %q has the name of a built-in backend: %w", c.Backend, storage.ErrInvalid)
	}
	return artifactstore.Command(c.Command, c.Args...), nil
}

// coordination is a state directory's resolved coordination backend.
type coordination struct {
	name     string
	backend  storage.Backend
	location string
}

// artifactStorage is a state directory's resolved artifact backend.
type artifactStorage struct {
	name     string
	backend  storage.ArtifactBackend
	location string
}

// eventArchiveStorage is a state directory's resolved event archive backend.
type eventArchiveStorage struct {
	name     string
	backend  storage.EventArchiveBackend
	location string
	// chosen is set when storage.json names the archive, so it isn't the
	// directory's own default.
	chosen bool
	// own is where the directory's own archive is, whichever is chosen.
	own string
}

// readChoice reads stateDir's storage.json, or the zero choice without one.
func readChoice(stateDir string) (storageChoice, error) {
	var choice storageChoice
	data, err := os.ReadFile(filepath.Join(stateDir, storageFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return choice, nil
	case err != nil:
		return choice, err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&choice); err != nil {
		return choice, fmt.Errorf("%s: %w", storageFile, err)
	}
	if err := d.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return choice, fmt.Errorf("%s: trailing data", storageFile)
	}
	if choice.Backend == "" {
		return choice, fmt.Errorf("%s: backend is required", storageFile)
	}
	if choice.Artifacts != nil && choice.Artifacts.Backend == "" {
		return choice, fmt.Errorf("%s: artifacts: backend is required", storageFile)
	}
	if choice.Archive != nil && choice.Archive.Backend == "" {
		return choice, fmt.Errorf("%s: archive: backend is required", storageFile)
	}
	return choice, nil
}

// coordinationOf reads stateDir's storage choice and finds its backend.
func coordinationOf(stateDir string) (coordination, error) {
	stateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return coordination{}, err
	}
	c := coordination{name: sqlite.Name, location: filepath.Join(stateDir, "conduit.db")}
	choice, err := readChoice(stateDir)
	if err != nil {
		return c, err
	}
	if choice.Backend != "" {
		c.name = choice.Backend
	}
	if choice.Location != "" {
		c.location = choice.Location
	}
	if c.backend, err = storage.LookupBackend(c.name); err != nil {
		return c, fmt.Errorf("%s: %w", storageFile, err)
	}
	if c.backend, err = withPassword(c.name, c.backend, choice.Password); err != nil {
		return c, fmt.Errorf("%s: %w", storageFile, err)
	}
	return c, nil
}

// artifactsOf reads stateDir's storage choice and finds its artifact
// backend. An unknown one is an error: nothing falls back to the file
// store, which would start an empty store beside the real one.
func artifactsOf(stateDir string) (artifactStorage, error) {
	stateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return artifactStorage{}, err
	}
	a := artifactStorage{name: artifacts.BackendName, location: filepath.Join(stateDir, "artifacts")}
	choice, err := readChoice(stateDir)
	if err != nil {
		return a, err
	}
	resolved := artifactsChoice{Backend: a.name}
	if choice.Artifacts != nil {
		resolved = *choice.Artifacts
		a.name = resolved.Backend
		if resolved.Location != "" {
			a.location = resolved.Location
		}
	}
	if a.backend, err = resolved.resolve(); err != nil {
		return a, fmt.Errorf("%s: artifacts: %w", storageFile, err)
	}
	return a, nil
}

// archiveOf reads stateDir's storage choice and finds its event archive
// backend. An unknown one is an error: nothing falls back to the built-in
// archive, which would start an empty archive beside the real one.
func archiveOf(stateDir string) (eventArchiveStorage, error) {
	stateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return eventArchiveStorage{}, err
	}
	own := filepath.Join(stateDir, backup.ArchiveDir)
	e := eventArchiveStorage{name: sqlite.Name, location: own, own: own}
	choice, err := readChoice(stateDir)
	if err != nil {
		return e, err
	}
	if c := choice.Archive; c != nil {
		e.name = c.Backend
		if c.Location != "" {
			e.location = c.Location
		}
		e.chosen = c.Backend != sqlite.Name || filepath.Clean(e.location) != filepath.Join(stateDir, backup.ArchiveDir)
	}
	if e.backend, err = storage.LookupEventArchiveBackend(e.name); err != nil {
		return e, fmt.Errorf("%s: archive: %w", storageFile, err)
	}
	if c := choice.Archive; c != nil {
		if e.backend, err = archiveWithPassword(e.name, e.backend, c.Password); err != nil {
			return e, fmt.Errorf("%s: archive: %w", storageFile, err)
		}
	}
	return e, nil
}

func (e eventArchiveStorage) open(ctx context.Context) (storage.EventArchive, error) {
	return e.backend.Open(ctx, e.location)
}

// holdsHistory refuses a named archive that would cut off Events already
// archived: one beside a directory whose own archive still holds Events, or
// one that lacks the earliest Event the database has retired (archived on
// another host, say). Either way reads would answer those Events with their
// tombstones alone and nothing would say so, so the daemon doesn't start
// until the operator moves the records or removes the choice. The
// directory's own archive is left to the checks it always had.
func (e eventArchiveStorage) holdsHistory(ctx context.Context, store storage.Store, now time.Time, events storage.EventArchive) error {
	if !e.chosen {
		return nil
	}
	if _, err := os.Lstat(e.own); err == nil {
		own, err := sqlite.ArchiveBackend.Open(ctx, e.own)
		if err != nil {
			return fmt.Errorf("%s names the %s event archive at %s, and the directory's own archive at %s can't be checked for Events: %w", storageFile, e.name, e.location, e.own, err)
		}
		held, err := own.Events(ctx, 0, 1)
		_ = own.Close()
		if err != nil {
			return err
		}
		if len(held) > 0 {
			return fmt.Errorf("%s names the %s event archive at %s, but the directory's own archive at %s still holds archived Events, which reads would no longer find: move them into the named archive, or remove the archive choice: %w", storageFile, e.name, e.location, e.own, storage.ErrInvalid)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var first *domain.AcceptedEvent
	if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		var err error
		first, err = backup.FirstRetired(tx)
		return err
	}); err != nil {
		return err
	}
	if first == nil {
		return nil
	}
	switch _, err := events.Event(ctx, first.Event.ID); {
	case errors.Is(err, storage.ErrNotFound):
		return fmt.Errorf("%s names the %s event archive at %s, which doesn't hold retired Event %s (sequence %d), so Events archived elsewhere would be cut off: move them into the named archive, or name the archive that holds them: %w", storageFile, e.name, e.location, first.Event.ID, first.Sequence, storage.ErrInvalid)
	case err != nil:
		return err
	}
	return nil
}

// archiveShared reports whether events states that another host can reach
// it. One that can't say counts as on this host.
func archiveShared(events storage.EventArchive) bool {
	r, ok := events.(storage.EventArchiveReach)
	if !ok {
		return false
	}
	shared, stated := r.SharesLocation()
	return shared && stated
}

func (c coordination) open(ctx context.Context) (storage.Database, error) {
	return c.backend.Open(ctx, c.location)
}

func (a artifactStorage) open(ctx context.Context) (storage.ArtifactStore, error) {
	return a.backend.Open(ctx, a.location)
}

// openState opens stateDir's coordination state with its chosen backend. At a
// shared location it holds the instance lease until Close, refusing state
// another instance holds and taking over this host's own crashed tenure.
func openState(ctx context.Context, stateDir string) (coordination, storage.Database, error) {
	return openHeld(ctx, stateDir, instanceTTL, nil, nil)
}

// openArtifacts opens stateDir's artifact store with its chosen backend.
func openArtifacts(ctx context.Context, stateDir string) (artifactStorage, storage.ArtifactStore, error) {
	a, err := artifactsOf(stateDir)
	if err != nil {
		return a, nil, err
	}
	s, err := a.open(ctx)
	return a, s, err
}

// restoreTarget is where a restore puts a bundle: its database at the
// location the operator names, or in the restored directory, and its
// artifacts in the file store there, or the backend and location the
// operator names (cli.RestoreOptions). The artifact backend is looked up
// before anything is restored, so an unknown one refuses the restore. A
// named artifact location or archive is claimed for the bundle's
// installation before anything is imported there (#954), and one another
// installation owns is refused unless the operator takes it over.
func restoreTarget(o cli.RestoreOptions) (backup.Target, *artifactsChoice, error) {
	if o.ArchiveLocation != "" && o.ArchiveLocation == o.DatabaseLocation {
		return backup.Target{}, nil, fmt.Errorf("the event archive and the database can't share a location: name a different one for --archive-location")
	}
	if err := checkRestorePasswords(o); err != nil {
		return backup.Target{}, nil, err
	}
	archive, err := restoreArchive(o)
	if err != nil {
		return backup.Target{}, nil, err
	}
	if o.ArtifactBackend == "" {
		if o.ArtifactLocation != "" || o.ArtifactCommand != "" || len(o.ArtifactArgs) > 0 {
			return backup.Target{}, nil, fmt.Errorf("an artifact location or command needs its backend (--artifacts NAME)")
		}
		return backup.Target{Database: o.DatabaseLocation, DatabaseBackend: o.DatabaseBackend, Artifacts: artifacts.Backend, EventArchive: archive, EventArchiveLocation: o.ArchiveLocation, Installation: installationIn, TakeOver: o.TakeOverStorage}, nil, nil
	}
	choice := &artifactsChoice{Backend: o.ArtifactBackend, Location: o.ArtifactLocation, Command: o.ArtifactCommand, Args: o.ArtifactArgs}
	if o.ArtifactLocation == "" && o.ArtifactBackend != artifacts.BackendName {
		return backup.Target{}, nil, fmt.Errorf("artifact backend %q needs a location (--artifacts-location)", o.ArtifactBackend)
	}
	b, err := choice.resolve()
	if err != nil {
		return backup.Target{}, nil, err
	}
	if o.ArtifactBackend == artifacts.BackendName && o.ArtifactLocation == "" {
		// The default store: nothing to record.
		choice = nil
	}
	return backup.Target{Database: o.DatabaseLocation, DatabaseBackend: o.DatabaseBackend, Artifacts: b, ArtifactLocation: o.ArtifactLocation, EventArchive: archive, EventArchiveLocation: o.ArchiveLocation, Installation: installationIn, TakeOver: o.TakeOverStorage}, choice, nil
}

// restoreArchive is the event archive backend a restore imports into: the
// one the operator names (--archive), at the location they name, or the
// built-in archive in the restored directory. It is looked up before
// anything is restored, so an unknown one refuses the restore.
func restoreArchive(o cli.RestoreOptions) (storage.EventArchiveBackend, error) {
	if o.ArchiveBackend == "" {
		if o.ArchiveLocation != "" {
			return nil, fmt.Errorf("an event archive location needs its backend (--archive NAME)")
		}
		return sqlite.ArchiveBackend, nil
	}
	if o.ArchiveLocation == "" && o.ArchiveBackend != sqlite.Name {
		return nil, fmt.Errorf("event archive backend %q needs a location (--archive-location)", o.ArchiveBackend)
	}
	b, err := storage.LookupEventArchiveBackend(o.ArchiveBackend)
	if err != nil {
		return nil, err
	}
	return archiveWithPassword(o.ArchiveBackend, b, passwordOf(o.ArchivePassword))
}

// restoredArchiveChoice is the archive choice a restore records: the one
// the operator named, with the password source they named for it, or nil
// for the directory's own.
func restoredArchiveChoice(o cli.RestoreOptions) *archiveChoice {
	if o.ArchiveLocation == "" {
		return nil
	}
	return &archiveChoice{Backend: o.ArchiveBackend, Location: o.ArchiveLocation, Password: passwordOf(o.ArchivePassword)}
}

// passwordOf is the storage.json password choice for a source the
// operator named, or nil for none.
func passwordOf(p *cli.PasswordSource) *passwordChoice {
	if p == nil {
		return nil
	}
	return &passwordChoice{Command: p.Command, Args: p.Args, File: p.File}
}

// checkRestorePasswords refuses a restore's password source for a location
// it doesn't name, or one that isn't a valid source, before anything is
// restored. A source is only ever the operator's, named for this restore:
// never taken from the bundle or from the storage.json a restore replaces,
// since a credential for one server must not be sent to another.
func checkRestorePasswords(o cli.RestoreOptions) error {
	if o.DatabasePassword != nil {
		if o.DatabaseLocation == "" {
			return fmt.Errorf("a database password source is for the database location the restore writes to: give --database-location too: %w", storage.ErrInvalid)
		}
		if err := passwordOf(o.DatabasePassword).check(); err != nil {
			return fmt.Errorf("database %w", err)
		}
	}
	if o.ArchivePassword != nil {
		if o.ArchiveLocation == "" {
			return fmt.Errorf("an event archive password source is for the archive location the restore writes to: give --archive-location too: %w", storage.ErrInvalid)
		}
		if err := passwordOf(o.ArchivePassword).check(); err != nil {
			return fmt.Errorf("event archive %w", err)
		}
	}
	return nil
}

// restoreBackendsFor is restoreBackends with the database password source
// o names bound to the backend the database is restored into (the
// bundle's, or o.DatabaseBackend), so every connection the restore opens
// to its destination (the presence checks, the claim and the restore
// itself) asks it. A bundle's backend another one converts from only reads
// the bundle, so it gets none.
func restoreBackendsFor(o cli.RestoreOptions) backup.Backends {
	choice := passwordOf(o.DatabasePassword)
	if choice == nil {
		return restoreBackends
	}
	return func(name string) (storage.Backend, error) {
		if o.DatabaseBackend != "" && name != o.DatabaseBackend {
			return restoreBackends(name)
		}
		return restoreBackendWith(name, choice)
	}
}

// restoredBackend is the name of the backend a restore of a bundle taken
// with backend writes its database with: the one o names, or the bundle's.
func restoredBackend(o cli.RestoreOptions, backend string) string {
	if o.DatabaseBackend != "" {
		return o.DatabaseBackend
	}
	return backend
}

// restoreBackendWith is the restore backend named, bound to the password
// source choice when there is one.
func restoreBackendWith(name string, choice *passwordChoice) (storage.Backend, error) {
	b, err := restoreBackends(name)
	if err != nil {
		return nil, err
	}
	return withPassword(name, b, choice)
}

// restoreRecord is the storage choice a restore records: the database
// location and password source it wrote with, and the artifact store and
// event archive it imported into.
func restoreRecord(o cli.RestoreOptions, art *artifactsChoice) backup.Record {
	return recordChoiceWith(o.DatabaseLocation, passwordOf(o.DatabasePassword), art, restoredArchiveChoice(o))
}

// recordChoice writes a restored directory's storage choice when its
// bundle's backend is not the default, so the directory opens with the
// backend that restored it. backup.Restore calls it on the staged
// directory, before publishing, so the location is left to its default
// (<state>/conduit.db, where the snapshot was restored).
func recordChoice(stateDir, backendName string) error {
	return recordChoiceWith("", nil, nil, nil)(stateDir, backendName)
}

// recordChoiceWith is recordChoice that also records the database location
// a restore wrote to and the password source it connected with, and the
// artifact backend and event archive it imported into, when they are not
// the defaults.
func recordChoiceWith(location string, password *passwordChoice, art *artifactsChoice, arc *archiveChoice) backup.Record {
	return func(stateDir, backendName string) error {
		if backendName == "" {
			backendName = sqlite.Name
		}
		if backendName == sqlite.Name && location == "" && password == nil && art == nil && arc == nil {
			return nil
		}
		data, err := json.Marshal(storageChoice{Backend: backendName, Location: location, Password: password, Artifacts: art, Archive: arc})
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(stateDir, storageFile), append(data, '\n'), 0o600)
	}
}

// restoresIntoDirectory reports whether the backend named keeps a restored
// database in a state directory, at conduit.db within dir: one whose
// locations are paths does, and one whose state is on a server, whose
// locations aren't paths (it refuses one with storage.ErrInvalid), doesn't.
func restoresIntoDirectory(ctx context.Context, name, dir string) (bool, error) {
	b, err := restoreBackends(name)
	if err != nil {
		return false, err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false, err
	}
	switch _, err := b.Present(ctx, filepath.Join(abs, "conduit.db")); {
	case errors.Is(err, storage.ErrInvalid):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// restoreBackends are the backends a bundle can be restored with: those
// built into this binary.
var restoreBackends backup.Backends = storage.LookupBackend
