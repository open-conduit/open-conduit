package management

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/storage"
)

// secretsNamespace indexes the names stored in the keyring through the API,
// which the keyring cannot list without reading every value. It holds names
// and times only, never a value.
const secretsNamespace = "core.management.secrets"

type keyringEntry struct {
	StoredAt time.Time `json:"stored_at"`
	StoredBy string    `json:"stored_by"`
}

// providerPrefix keys the names the store wrote through a provider package
// (a writable scheme, settings.secret_store), each with the reference the
// package answered, so stored:NAME reads it and GET /secrets lists it. The
// value itself is only in the secrets manager.
const providerPrefix = "provider/"

type providerEntry struct {
	Scheme    string    `json:"scheme"`
	Reference string    `json:"reference"`
	StoredAt  time.Time `json:"stored_at"`
	StoredBy  string    `json:"stored_by"`
}

// ownerRecord keys the secret store's identity in secretsNamespace.
const ownerRecord = "store_id"

// SecretStoreOwner is the daemon's secret store's stable identity, kept in
// the coordination store and made on first use, so every host sharing the
// state answers the same and another installation answers differently. A
// provider write carries it (config.SecretStore.Owner), so the package
// replaces or deletes only what this installation stored.
func SecretStoreOwner(ctx context.Context, store storage.Store, now func() time.Time) (string, error) {
	var id string
	err := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
		id = ""
		b, err := tx.Get(secretsNamespace, ownerRecord)
		if err == nil {
			if err = json.Unmarshal(b, &id); err != nil || id == "" {
				return errors.New("stored secret store identity is malformed")
			}
			return nil
		}
		if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		raw := make([]byte, 16)
		if _, err = rand.Read(raw); err != nil {
			return err
		}
		id = "oc-" + hex.EncodeToString(raw)
		b, _ = json.Marshal(id)
		return tx.Put(secretsNamespace, ownerRecord, b)
	})
	return id, err
}

// StoredReference is the provider reference the daemon's secret store
// wrote name to, or "" when it wrote it to none: what a stored: reference
// reads after the secrets file (config.Resolver.Stored). It reads the
// coordination store, so every host sharing it reads the same answer.
func StoredReference(ctx context.Context, st storage.Store, now time.Time, name string) (string, error) {
	e, err := storedEntry(ctx, st, now, name)
	if e == nil || err != nil {
		return "", err
	}
	return e.Reference, nil
}

func storedEntry(ctx context.Context, st storage.Store, now time.Time, name string) (*providerEntry, error) {
	var out *providerEntry
	err := storage.View(ctx, st, now, func(tx storage.Tx) error {
		out = nil
		b, err := tx.Get(secretsNamespace, providerPrefix+name)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var e providerEntry
		if json.Unmarshal(b, &e) != nil || config.ProviderScheme(e.Reference) != e.Scheme {
			return errors.New("unreadable record of a provider-stored secret")
		}
		out = &e
		return nil
	})
	return out, err
}

// wireSecret is one stored secret as GET /secrets lists it: never its value.
type wireSecret struct {
	Name         string   `json:"name"`
	Store        string   `json:"store"`
	Reference    string   `json:"reference"`
	Resolves     bool     `json:"resolves"`
	Failure      string   `json:"failure,omitempty"`
	ReferencedBy []string `json:"referenced_by"`
	// UsedBy is what each of ReferencedBy, in order, belongs to.
	UsedBy    []wireSecretUse `json:"used_by"`
	Removable bool            `json:"removable"`
}

// wireSecretUse is one reference to a secret in the active config: the
// connection or scope whose secret_refs makes it, under Secret. Kind is empty
// for a reference that is neither's, which only its pointer describes.
type wireSecretUse struct {
	Pointer string `json:"pointer"`
	Kind    string `json:"kind,omitempty"`
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	Secret  string `json:"secret,omitempty"`
}

func (s *Server) secretStore() (*config.SecretStore, error) {
	if s.o.Secrets == nil {
		return nil, fail(503, "secrets_unavailable", "this daemon has no secret store")
	}
	return s.o.Secrets, nil
}

// listSecrets is GET /secrets: every name the daemon's secret store holds
// that it can know of (the secrets file's names, the names stored in the
// keyring or a provider store through this API, and every stored:,
// keyring:, file: or provider reference the active config makes, a
// provider's store being its scheme), with where it is stored, whether it
// resolves now and which references in the active config name it. Values
// are read only to check they resolve, and never returned.
func (s *Server) listSecrets(c *call) (int, *wireSecrets, error) {
	var err error
	defer func() { s.observeOperator(c, "operator.secrets_listed", "", "", err) }()
	store, err := s.secretStore()
	if err != nil {
		return 0, nil, err
	}
	// A row is a store and a name, and for a provider's the reference too,
	// since a provider row's name is the daemon's for one the store wrote
	// and the reference text for one the config makes, and the two may
	// match.
	type key struct{ store, name, ref string }
	// found maps each row to the reference it reads.
	found := map[key]string{}
	names, err := store.FileNames()
	if err != nil {
		err = secretStoreError(err)
		return 0, nil, err
	}
	for _, n := range names {
		found[key{config.StoreFile, n, ""}] = config.StoreFile + ":" + n
	}
	var keyring, provided []storage.Entry
	if err = s.read(c.ctx, func(tx storage.Tx) error {
		var e error
		if keyring, e = tx.List(secretsNamespace, config.StoreKeyring+"/"); e != nil {
			return e
		}
		provided, e = tx.List(secretsNamespace, providerPrefix)
		return e
	}); err != nil {
		return 0, nil, err
	}
	for _, en := range keyring {
		n := strings.TrimPrefix(en.Key, config.StoreKeyring+"/")
		found[key{config.StoreKeyring, n, ""}] = config.StoreKeyring + ":" + n
	}
	// The names stored through a provider, by the reference each reads.
	byRef := map[string]key{}
	inProvider := map[string]key{}
	for _, en := range provided {
		var e providerEntry
		if json.Unmarshal(en.Value, &e) != nil || config.ProviderScheme(e.Reference) != e.Scheme {
			continue
		}
		k := key{e.Scheme, strings.TrimPrefix(en.Key, providerPrefix), e.Reference}
		found[k], byRef[e.Reference], inProvider[k.name] = e.Reference, k, k
	}
	snapshot, _ := s.o.Config.Current()
	refs := secretReferences(snapshot)
	via := map[key][]string{}
	for ref, pointers := range refs {
		scheme, name, _ := strings.Cut(ref, ":")
		switch {
		case byRef[ref] != (key{}):
			via[byRef[ref]] = append(via[byRef[ref]], pointers...)
		case scheme == config.StoreKeyring || scheme == config.StoreFile:
			k := key{scheme, name, ""}
			found[k] = ref
			via[k] = append(via[k], pointers...)
		case config.ProviderScheme(ref) != "":
			k := key{scheme, name, ref}
			found[k] = ref
			via[k] = append(via[k], pointers...)
		}
	}
	// A stored: reference counts against the entry it reads, in the order
	// the resolver reads them, skipping the stores the policy leaves out. With none, it has a row of its own, so a
	// reference to a value not stored yet shows as failing.
	for ref, pointers := range refs {
		name, ok := strings.CutPrefix(ref, config.StoredScheme+":")
		if !ok {
			continue
		}
		k := key{config.StoredScheme, name, ""}
		switch {
		case slices.Contains(names, name) && store.Policy.AllowsStoredFrom(config.StoreFile):
			k.store = config.StoreFile
		case inProvider[name] != (key{}):
			k = inProvider[name]
		case found[key{config.StoreKeyring, name, ""}] != "" && store.Policy.AllowsStoredFrom(config.StoreKeyring):
			k.store = config.StoreKeyring
		}
		if _, ok := found[k]; !ok {
			found[k] = ref
		}
		via[k] = append(via[k], pointers...)
	}
	out := make([]wireSecret, 0, len(found))
	for k, ref := range found {
		referencedBy := slices.Clone(via[k])
		slices.Sort(referencedBy)
		w := wireSecret{Name: k.name, Store: k.store, Reference: ref, ReferencedBy: referencedBy,
			Removable: k.store == config.StoreKeyring || k.store == config.StoreFile || (k.ref != "" && inProvider[k.name] == k)}
		if w.ReferencedBy == nil {
			w.ReferencedBy = []string{}
		}
		w.UsedBy = secretUses(snapshot, w.ReferencedBy)
		if s.o.Resolver == nil {
			w.Failure = "no_resolver"
		} else if _, rerr := s.o.Resolver.Fresh().Resolve(c.ctx, ref); rerr != nil {
			w.Failure = config.SecretCode(rerr)
		} else {
			w.Resolves = true
		}
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Store != out[j].Store {
			return out[i].Store < out[j].Store
		}
		return out[i].Reference < out[j].Reference
	})
	def := ""
	if snapshot != nil {
		def = snapshot.Settings.SecretStore.Scheme
	}
	return 200, &wireSecrets{Secrets: out, DefaultStore: def}, nil
}

// wirePutSecretRequest is the body of PUT /v1/secrets/{id}.
type wirePutSecretRequest struct {
	Value *string `json:"value" api:"required"`
	Store string  `json:"store"`
}

// putSecret is PUT /secrets/{name}: store or replace the value in the body
// in the store the body names, else the daemon's default
// (settings.secret_store), else the keyring with the secrets file as
// fallback, and answer with the reference a config uses to read it. A
// provider store is a writable scheme's package, which decides where the
// name goes and answers its reference. The value is never logged, recorded
// or returned, and the request is not kept for replay: storing the same
// value again has the same effect.
//
// stored:NAME reads the secrets file, then a provider store, then the
// keyring, so a write that a store earlier in that order would shadow is
// refused, and a default write of a name a store already holds goes there.
func (s *Server) putSecret(c *call, in *wirePutSecretRequest) (int, *wireStoredSecret, error) {
	name := c.params[0]
	var err error
	defer func() {
		s.observeOperator(c, "operator.secret_stored", name, storeOf(in.Store), err)
		if err == nil {
			s.secretChanged()
		}
	}()
	store, err := s.secretStore()
	if err != nil {
		return 0, nil, err
	}
	if err = c.decode(); err != nil {
		return 0, nil, err
	}
	if in.Value == nil {
		err = fail(400, "malformed", "value is required")
		return 0, nil, err
	}
	if !config.ValidSecretName(name) {
		err = secretStoreError(config.ErrSecretName)
		return 0, nil, err
	}
	if in.Store != "" && in.Store != config.StoreKeyring && in.Store != config.StoreFile && config.ProviderScheme(in.Store+":x") == "" {
		err = fail(422, "invalid_store", "store is keyring, file or a writable provider scheme, or omitted for the daemon's default")
		return 0, nil, err
	}
	var def config.SecretStoreSettings
	if snapshot, _ := s.o.Config.Current(); snapshot != nil {
		def = snapshot.Settings.SecretStore
	}
	prior, err := storedEntry(c.ctx, s.o.Store, s.o.Now(), name)
	if err != nil {
		return 0, nil, err
	}
	names, err := store.FileNames()
	if err != nil {
		err = secretStoreError(err)
		return 0, nil, err
	}
	// A secrets file the policy leaves out isn't read by stored:, so it
	// shadows nothing.
	inFile := slices.Contains(names, name) && store.Policy.AllowsStoredFrom(config.StoreFile)
	target := in.Store
	switch {
	case target != "":
	case inFile:
		// The secrets file keeps a name it holds, wherever the default is.
	case prior != nil:
		target = prior.Scheme
	default:
		target = def.Scheme
	}
	var ref string
	if target == "" || target == config.StoreKeyring || target == config.StoreFile {
		if prior != nil && target != config.StoreFile {
			err = fail(409, "secret_in_provider", prior.Scheme+" already holds this name; store it there (omit store), or remove it first")
			return 0, nil, err
		}
		var fellBack bool
		ref, fellBack, err = store.Set(c.ctx, name, *in.Value, target)
		if err != nil {
			err = secretStoreError(err)
			return 0, nil, err
		}
		stored, _, _ := strings.Cut(ref, ":")
		in.Store = stored
		c.note("store", stored)
		if stored == config.StoreKeyring {
			b, _ := json.Marshal(keyringEntry{StoredAt: s.o.Now().UTC(), StoredBy: c.who.actor()})
			if err = s.o.Store.Transact(c.ctx, storage.Guard{Now: s.o.Now()}, func(tx storage.Tx) error {
				return tx.Put(secretsNamespace, config.StoreKeyring+"/"+name, b)
			}); err != nil {
				return 0, nil, err
			}
		}
		return 200, &wireStoredSecret{Name: name, Store: stored, Reference: ref, FellBack: fellBack}, nil
	}
	in.Store = target
	c.note("store", target)
	if prior != nil && prior.Scheme != target {
		err = fail(409, "secret_in_provider", prior.Scheme+" already holds this name; store it there (omit store), or remove it first")
		return 0, nil, err
	}
	if inFile {
		err = fail(409, "secret_in_file", "the secrets file already holds this name, and stored:"+name+" would go on reading it; remove it first")
		return 0, nil, err
	}
	var storeConfig json.RawMessage
	if target == def.Scheme {
		storeConfig = def.Config
	}
	if ref, err = store.Provide(c.ctx, target, name, *in.Value, storeConfig); err != nil {
		err = secretStoreError(err)
		return 0, nil, err
	}
	b, _ := json.Marshal(providerEntry{Scheme: target, Reference: ref, StoredAt: s.o.Now().UTC(), StoredBy: c.who.actor()})
	if err = s.o.Store.Transact(c.ctx, storage.Guard{Now: s.o.Now()}, func(tx storage.Tx) error {
		return tx.Put(secretsNamespace, providerPrefix+name, b)
	}); err != nil {
		return 0, nil, err
	}
	// stored:NAME reads the provider only from here on.
	if prior != nil {
		store.Forget(name, prior.Reference)
	} else {
		store.Forget(name)
	}
	return 200, &wireStoredSecret{Name: name, Store: target, Reference: ref}, nil
}

// deleteSecret is DELETE /secrets/{name}: remove the name from the keyring,
// the secrets file and the provider store that holds it, refused while a
// reference in the active config reads it from any of them. No apply
// commits between the check and the removal.
func (s *Server) deleteSecret(c *call, in *noBody) (int, *wireRemovedSecret, error) {
	name := c.params[0]
	var err error
	defer func() { s.observeOperator(c, "operator.secret_removed", name, "", err) }()
	store, err := s.secretStore()
	if err != nil {
		return 0, nil, err
	}
	if len(c.body) > 0 {
		if err = c.decode(); err != nil {
			return 0, nil, err
		}
	}
	if !config.ValidSecretName(name) {
		err = secretStoreError(config.ErrSecretName)
		return 0, nil, err
	}
	err = s.o.Config.Holding(func(snapshot *config.Snapshot) error {
		refs := secretReferences(snapshot)
		prior, e := storedEntry(c.ctx, s.o.Store, s.o.Now(), name)
		if e != nil {
			return e
		}
		reading := []string{config.StoredScheme + ":" + name, config.StoreKeyring + ":" + name, config.StoreFile + ":" + name}
		if prior != nil {
			reading = append(reading, prior.Reference)
		}
		var using []config.Diagnostic
		for _, ref := range reading {
			for _, p := range refs[ref] {
				using = append(using, config.Diagnostic{Path: p, Code: "secret_in_use", Message: "the active config reads " + ref + " here"})
			}
		}
		if len(using) > 0 {
			return &apiError{status: 409, code: "secret_in_use", message: "the active config refers to this secret; apply a config without those references first", details: using}
		}
		indexed := false
		if e := s.read(c.ctx, func(tx storage.Tx) error {
			indexed = false
			_, e := tx.Get(secretsNamespace, config.StoreKeyring+"/"+name)
			if errors.Is(e, storage.ErrNotFound) {
				return nil
			}
			indexed = e == nil
			return e
		}); e != nil {
			return e
		}
		// A keyring this daemon cannot use holds nothing to remove, unless
		// the API stored the name there.
		if e := store.Remove(c.ctx, name, config.StoreKeyring); e != nil && indexed {
			return secretStoreError(e)
		}
		if e := store.Remove(c.ctx, name, config.StoreFile); e != nil {
			return secretStoreError(e)
		}
		if prior != nil {
			if e := store.Unprovide(c.ctx, prior.Reference); e != nil {
				return secretStoreError(e)
			}
		}
		if e := s.o.Store.Transact(c.ctx, storage.Guard{Now: s.o.Now()}, func(tx storage.Tx) error {
			for _, key := range []string{config.StoreKeyring + "/" + name, providerPrefix + name} {
				if e := tx.Delete(secretsNamespace, key); e != nil && !errors.Is(e, storage.ErrNotFound) {
					return e
				}
			}
			return nil
		}); e != nil {
			return e
		}
		store.Forget(name)
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return 200, &wireRemovedSecret{Name: name, Removed: true}, nil
}

// refreshSecret is POST /secrets/{name}/refresh: a value of name was changed
// other than through this daemon, so drop what it holds for the references
// that read it from the keyring or the secrets file. The CLI, which writes
// both itself, calls it so that a webhook secret it changed is the one the
// next delivery is checked against.
func (s *Server) refreshSecret(c *call, in *noBody) (int, *wireRefreshedSecret, error) {
	name := c.params[0]
	var err error
	defer func() { s.observeOperator(c, "operator.secret_refreshed", name, "", err) }()
	store, err := s.secretStore()
	if err != nil {
		return 0, nil, err
	}
	if err = c.decode(); err != nil {
		return 0, nil, err
	}
	if !config.ValidSecretName(name) {
		err = secretStoreError(config.ErrSecretName)
		return 0, nil, err
	}
	store.Forget(name)
	s.secretChanged()
	return 200, &wireRefreshedSecret{Name: name, Refreshed: true}, nil
}

// secretChanged has what went by a secret's old value looked at again now one
// has changed: Work held for a secret, at a usage limit or for an outage, which
// may start on the new value, and what the packages' tasks sleep on (a managed webhook, which
// signs with the value it was given).
func (s *Server) secretChanged() {
	if s.o.SecretChanged != nil {
		s.o.SecretChanged()
	}
	if s.o.Scheduler != nil {
		s.o.Scheduler.RecheckLimitsNow()
	}
	if s.o.Nudge != nil {
		s.o.Nudge()
	}
}

func storeOf(store string) string {
	if store == "" {
		return "default"
	}
	return store
}

func secretStoreError(err error) error {
	switch {
	case errors.Is(err, config.ErrSecretName):
		return fail(422, "invalid_secret_name", "secret names match [a-z][a-z0-9_-]* (at most 63 characters)")
	case errors.Is(err, config.ErrSecretValue):
		return fail(422, "invalid_secret_value", "a secret value is 1 byte to 64 KiB")
	case errors.Is(err, config.ErrKeyringRefused):
		return fail(503, "keyring_refused", "the platform keyring refused the request; store the secret in the file instead (store: file)")
	case errors.Is(err, config.ErrSecretInFile):
		return fail(409, "secret_in_file", "the secrets file already holds this name; store it there (omit store, or store: file), or remove it first")
	case errors.Is(err, config.ErrSecretsFile):
		return fail(503, "secrets_file_unavailable", "the secrets file is unreadable, not owner-only or not a JSON object of strings")
	case errors.Is(err, config.ErrStorePolicy):
		return fail(422, config.PolicyDenied, "the daemon's policy does not allow this secret store; name a store whose scheme it allows")
	}
	var refused *config.StoreRefusal
	if errors.As(err, &refused) {
		switch refused.Code {
		case "provider_unavailable":
			return fail(503, "provider_unavailable", "no running package serves this secret store's scheme")
		case "provider_read_only":
			return fail(422, "provider_read_only", "the package that serves this scheme only reads it")
		}
		return fail(502, "provider_refused", "the secret store's package refused the write: "+refused.Code)
	}
	return err
}

// secretReferences maps each secret reference the generation's document
// makes, in any secret_refs object, to the JSON pointers that make it.
func secretReferences(snapshot *config.Snapshot) map[string][]string {
	out := map[string][]string{}
	if snapshot == nil {
		return out
	}
	var root any
	if json.Unmarshal(snapshot.Normalized, &root) != nil {
		return out
	}
	esc := strings.NewReplacer("~", "~0", "/", "~1")
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				p := path + "/" + esc.Replace(k)
				if refs, ok := child.(map[string]any); ok && k == "secret_refs" {
					for name, ref := range refs {
						if ref, ok := ref.(string); ok && ref != "" {
							out[ref] = append(out[ref], p+"/"+esc.Replace(name))
						}
					}
					continue
				}
				walk(p, child)
			}
		case []any:
			for i, child := range v {
				walk(path+"/"+strconv.Itoa(i), child)
			}
		}
	}
	walk("", root)
	for _, ps := range out {
		sort.Strings(ps)
	}
	return out
}

// secretUses names the connection or scope each pointer of secretReferences
// belongs to. A pointer holds its place in a list, which moves when the
// config does; the ID and name are what a person knows it by.
func secretUses(snapshot *config.Snapshot, pointers []string) []wireSecretUse {
	type owner struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	// The document the pointers point into; one that doesn't read as this
	// leaves every use with its pointer alone.
	var doc struct {
		Scopes      []owner `json:"scopes"`
		Connections []owner `json:"connections"`
	}
	if snapshot != nil {
		_ = json.Unmarshal(snapshot.Normalized, &doc)
	}
	lists := map[string]struct {
		kind   string
		owners []owner
	}{"scopes": {"scope", doc.Scopes}, "connections": {"connection", doc.Connections}}
	unesc := strings.NewReplacer("~1", "/", "~0", "~")
	out := make([]wireSecretUse, 0, len(pointers))
	for _, p := range pointers {
		use := wireSecretUse{Pointer: p}
		// "/scopes/2/secret_refs/token" is ["", "scopes", "2", "secret_refs", "token"].
		if parts := strings.Split(p, "/"); len(parts) == 5 && parts[3] == "secret_refs" {
			l := lists[parts[1]]
			if i, err := strconv.Atoi(parts[2]); err == nil && i >= 0 && i < len(l.owners) {
				use.Kind, use.ID, use.Name, use.Secret = l.kind, l.owners[i].ID, l.owners[i].Name, unesc.Replace(parts[4])
			}
		}
		out = append(out, use)
	}
	return out
}

// observeOperator records one administrative call in the operator trail:
// who made it, on which name, and how it ended (ok, or the refusal's code).
// It carries no value, and is anchored by the operator, not a scope.
func (s *Server) observeOperator(c *call, name, target, store string, err error) {
	if s.o.Observer == nil {
		return
	}
	outcome := "ok"
	if err != nil {
		outcome = mapError(err).code
	}
	at := s.o.Now()
	trace := digest("operator", c.who.actor(), name, target, at.UTC().Format(time.RFC3339Nano))
	attrs := map[string]string{"operator.actor": c.who.actor(), "operator.outcome": outcome, "record_id": trace}
	if via := c.who.via(); via != "" {
		attrs["operator.via"] = via
	}
	if target != "" {
		attrs["operator.target"] = target
	}
	if store != "" {
		attrs["operator.store"] = store
	}
	rec := observability.Record{Name: name, At: at, Correlation: observability.Correlation{TraceID: trace}, Attributes: attrs}
	if observability.Validate(rec) != nil {
		return
	}
	_ = s.o.Observer.Observe(context.WithoutCancel(c.ctx), rec)
}
