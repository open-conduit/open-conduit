package management

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/storage"
)

// storedSecrets writes the daemon's secret store and the index of what is in
// it, for an operator (PUT and DELETE /secrets/{name}) and for an extension
// that keeps a secret of its own (SecretKeeper).
type storedSecrets struct {
	store   storage.Store
	secrets *config.SecretStore
	now     func() time.Time
	// settings are the configuration's settings.secret_store.
	settings func() config.SecretStoreSettings
}

func (s *Server) storedSecrets(store *config.SecretStore) storedSecrets {
	return storedSecrets{s.o.Store, store, s.o.Now, func() config.SecretStoreSettings {
		if snapshot, _ := s.o.Config.Current(); snapshot != nil {
			return snapshot.Settings.SecretStore
		}
		return config.SecretStoreSettings{}
	}}
}

// put stores or replaces name in the store named, else where it is, else the
// daemon's default. A refusal still names the store it was for.
func (w storedSecrets) put(ctx context.Context, name, value, store, by string) (*wireStoredSecret, error) {
	out := &wireStoredSecret{Name: name, Store: store}
	def := w.settings()
	prior, err := storedEntry(ctx, w.store, w.now(), name)
	if err != nil {
		return out, err
	}
	names, err := w.secrets.FileNames()
	if err != nil {
		return out, secretStoreError(err)
	}
	// A secrets file the policy leaves out isn't read by stored:, so it
	// shadows nothing.
	inFile := slices.Contains(names, name) && w.secrets.Policy.AllowsStoredFrom(config.StoreFile)
	switch {
	case out.Store != "":
	case inFile:
		// The secrets file keeps a name it holds, wherever the default is.
	case prior != nil:
		out.Store = prior.Scheme
	default:
		out.Store = def.Scheme
	}
	target := out.Store
	if target == "" || target == config.StoreKeyring || target == config.StoreFile {
		if prior != nil && target != config.StoreFile {
			return out, fail(409, "secret_in_provider", prior.Scheme+" already holds this name; store it there (omit store), or remove it first")
		}
		if out.Reference, out.FellBack, err = w.secrets.Set(ctx, name, value, target); err != nil {
			return out, secretStoreError(err)
		}
		out.Store, _, _ = strings.Cut(out.Reference, ":")
		if out.Store == config.StoreKeyring {
			b, _ := json.Marshal(keyringEntry{StoredAt: w.now().UTC(), StoredBy: by})
			return out, w.index(ctx, config.StoreKeyring+"/"+name, b)
		}
		return out, nil
	}
	if prior != nil && prior.Scheme != target {
		return out, fail(409, "secret_in_provider", prior.Scheme+" already holds this name; store it there (omit store), or remove it first")
	}
	if inFile {
		return out, fail(409, "secret_in_file", "the secrets file already holds this name, and stored:"+name+" would go on reading it; remove it first")
	}
	var storeConfig json.RawMessage
	if target == def.Scheme {
		storeConfig = def.Config
	}
	if out.Reference, err = w.secrets.Provide(ctx, target, name, value, storeConfig); err != nil {
		return out, secretStoreError(err)
	}
	b, _ := json.Marshal(providerEntry{Scheme: target, Reference: out.Reference, StoredAt: w.now().UTC(), StoredBy: by})
	if err := w.index(ctx, providerPrefix+name, b); err != nil {
		return out, err
	}
	// stored:NAME reads the provider only from here on.
	if prior != nil {
		w.secrets.Forget(name, prior.Reference)
	} else {
		w.secrets.Forget(name)
	}
	return out, nil
}

func (w storedSecrets) index(ctx context.Context, key string, value []byte) error {
	return w.store.Transact(ctx, storage.Guard{Now: w.now()}, func(tx storage.Tx) error {
		return tx.Put(secretsNamespace, key, value)
	})
}

// leaveKeyring removes name from the keyring, if it was stored there.
func (w storedSecrets) leaveKeyring(ctx context.Context, name string) error {
	key := config.StoreKeyring + "/" + name
	err := storage.View(ctx, w.store, w.now(), func(tx storage.Tx) error {
		_, err := tx.Get(secretsNamespace, key)
		return err
	})
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := w.secrets.Remove(ctx, name, config.StoreKeyring); err != nil {
		return err
	}
	return w.store.Transact(ctx, storage.Guard{Now: w.now()}, func(tx storage.Tx) error {
		return tx.Delete(secretsNamespace, key)
	})
}

// remove takes name out of every store that holds it, prior being where a
// provider keeps it.
func (w storedSecrets) remove(ctx context.Context, name string, prior *providerEntry) error {
	indexed := false
	if err := storage.View(ctx, w.store, w.now(), func(tx storage.Tx) error {
		_, err := tx.Get(secretsNamespace, config.StoreKeyring+"/"+name)
		indexed = err == nil
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	// A keyring this daemon cannot use holds nothing to remove, unless
	// it stored the name there.
	if err := w.secrets.Remove(ctx, name, config.StoreKeyring); err != nil && indexed {
		return secretStoreError(err)
	}
	if err := w.secrets.Remove(ctx, name, config.StoreFile); err != nil {
		return secretStoreError(err)
	}
	if prior != nil {
		if err := w.secrets.Unprovide(ctx, prior.Reference); err != nil {
			return secretStoreError(err)
		}
	}
	if err := w.store.Transact(ctx, storage.Guard{Now: w.now()}, func(tx storage.Tx) error {
		for _, key := range []string{config.StoreKeyring + "/" + name, providerPrefix + name, keptPrefix + name} {
			if err := tx.Delete(secretsNamespace, key); err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	w.secrets.Forget(name)
	return nil
}

// keptPrefix keys the names an extension keeps for itself
// (extension.KeptSecrets), each with whose it is. The value is in whichever
// store the name went to, as any other's is.
const keptPrefix = "kept/"

type keptEntry struct {
	Extension string    `json:"extension"`
	Since     time.Time `json:"since"`
}

func keptEntryIn(tx storage.Tx, name string) (*keptEntry, error) {
	b, err := tx.Get(secretsNamespace, keptPrefix+name)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var e keptEntry
	if json.Unmarshal(b, &e) != nil || e.Extension == "" {
		return nil, errors.New("unreadable record of a secret an extension keeps")
	}
	return &e, nil
}

func keptEntryOf(ctx context.Context, st storage.Store, now time.Time, name string) (out *keptEntry, err error) {
	err = storage.View(ctx, st, now, func(tx storage.Tx) error {
		var err error
		out, err = keptEntryIn(tx, name)
		return err
	})
	return out, err
}

// keptIn is the extension that keeps each kept name.
func keptIn(tx storage.Tx) (map[string]string, error) {
	rows, err := tx.List(secretsNamespace, keptPrefix)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, row := range rows {
		var e keptEntry
		if json.Unmarshal(row.Value, &e) == nil && e.Extension != "" {
			out[strings.TrimPrefix(row.Key, keptPrefix)] = e.Extension
		}
	}
	return out, nil
}

// SecretKeeper is where extensions keep secrets of their own: the daemon's
// secret store, with a record of whose each name is.
type SecretKeeper struct {
	Store    storage.Store
	Secrets  *config.SecretStore
	Resolver *config.Resolver
	Now      func() time.Time
	// Settings are the configuration's settings.secret_store.
	Settings func() config.SecretStoreSettings
}

// Kept is the extension that keeps each name.
func (k SecretKeeper) Kept(ctx context.Context) (out map[string]string, err error) {
	err = storage.View(ctx, k.Store, k.Now(), func(tx storage.Tx) error {
		var err error
		out, err = keptIn(tx)
		return err
	})
	return out, err
}

// For is the store as ext may use it.
func (k SecretKeeper) For(ext string) extension.KeptSecrets { return keeperOf{k, ext} }

type keeperOf struct {
	k   SecretKeeper
	ext string
}

func (o keeperOf) writer() storedSecrets {
	return storedSecrets{o.k.Store, o.k.Secrets, o.k.Now, o.k.Settings}
}

// refusal is a store's refusal in words the extension may pass on.
func refusal(err error) error {
	var api *apiError
	if errors.As(err, &api) {
		return &extension.OperationError{Code: api.code, Message: api.message}
	}
	return err
}

func (o keeperOf) KeepSecret(ctx context.Context, name, value string) error {
	if !config.ValidSecretName(name) || value == "" || len(value) > config.MaxSecretValue {
		return extension.ErrInvalid
	}
	kept, err := keptEntryOf(ctx, o.k.Store, o.k.Now(), name)
	if err != nil {
		return err
	}
	if kept == nil {
		if err := o.free(ctx, name); err != nil {
			return err
		}
	}
	// The name is claimed before the value is stored, so nothing stored is
	// ever left without a record of whose it is.
	claimed := false
	if err := o.k.Store.Transact(ctx, storage.Guard{Now: o.k.Now()}, func(tx storage.Tx) error {
		e, err := keptEntryIn(tx, name)
		if err != nil {
			return err
		}
		if e != nil {
			if e.Extension != o.ext {
				return extension.ErrSecretTaken
			}
			return nil
		}
		claimed = true
		b, _ := json.Marshal(keptEntry{Extension: o.ext, Since: o.k.Now().UTC()})
		return tx.Put(secretsNamespace, keptPrefix+name, b)
	}); err != nil {
		return err
	}
	stored, err := o.writer().put(ctx, name, value, "", "extension:"+o.ext)
	if err == nil && stored.Store == config.StoreFile {
		// A value that outgrew the keyring went to the file: the one before
		// it isn't left behind. One that can't be removed now stays indexed,
		// and goes at the next write or when the secret is dropped.
		_ = o.writer().leaveKeyring(ctx, name)
	}
	if err != nil && claimed {
		_ = o.k.Store.Transact(context.WithoutCancel(ctx), storage.Guard{Now: o.k.Now()}, func(tx storage.Tx) error {
			return tx.Delete(secretsNamespace, keptPrefix+name)
		})
	}
	return refusal(err)
}

// free refuses a name that is stored already.
func (o keeperOf) free(ctx context.Context, name string) error {
	indexed := false
	if err := storage.View(ctx, o.k.Store, o.k.Now(), func(tx storage.Tx) error {
		indexed = false
		for _, key := range []string{config.StoreKeyring + "/" + name, providerPrefix + name} {
			_, err := tx.Get(secretsNamespace, key)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			indexed = indexed || err == nil
		}
		return nil
	}); err != nil {
		return err
	}
	if indexed {
		return extension.ErrSecretTaken
	}
	_, err := o.k.Resolver.Fresh().Resolve(ctx, config.StoredScheme+":"+name)
	switch {
	case err == nil:
		return extension.ErrSecretTaken
	case missing(err):
		return nil
	}
	return &extension.OperationError{Code: "secret_store_unavailable", Message: "the daemon's secret store couldn't be read: " + config.SecretCode(err)}
}

func missing(err error) bool {
	switch config.SecretCode(err) {
	case "stored_missing", "file_missing", "not_found", "empty":
		return true
	}
	return false
}

func (o keeperOf) KeptSecret(ctx context.Context, name string) (string, error) {
	kept, err := keptEntryOf(ctx, o.k.Store, o.k.Now(), name)
	if err != nil {
		return "", err
	}
	if kept == nil || kept.Extension != o.ext {
		return "", storage.ErrNotFound
	}
	v, err := o.k.Resolver.Fresh().Resolve(ctx, config.StoredScheme+":"+name)
	if err != nil {
		// A keyring that is locked says no more than one without the name,
		// so this is never "not kept".
		return "", &extension.OperationError{Code: "secret_unavailable", Message: "the secret couldn't be read: " + config.SecretCode(err)}
	}
	return v, nil
}

func (o keeperOf) DropSecret(ctx context.Context, name string) error {
	kept, err := keptEntryOf(ctx, o.k.Store, o.k.Now(), name)
	if err != nil || kept == nil || kept.Extension != o.ext {
		return err
	}
	prior, err := storedEntry(ctx, o.k.Store, o.k.Now(), name)
	if err != nil {
		return err
	}
	return refusal(o.writer().remove(ctx, name, prior))
}
