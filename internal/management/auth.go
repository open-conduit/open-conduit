package management

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/internal/localfs"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

const authNamespace = "core.management.auth"

// ErrCredentialExists prevents implicit replacement of an operator credential.
var ErrCredentialExists = errors.New("operator credential already exists")

type operatorRecord struct {
	TokenID string
	// Name is whose credential it is; empty is the owner's own
	// (LocalOperatorName), the credential the daemon writes to its state
	// directory.
	Name string `json:",omitempty"`
	// Role is what the operator may do daemon-wide (RoleAdmin,
	// RoleOperate, RoleView). The owner's own credential is always
	// RoleAdmin; a named credential without one or any grants, issued
	// before roles, is RoleView.
	Role string `json:",omitempty"`
	// Grants are the operator's roles at scopes, each covering the
	// scope's subtree. A credential with grants and no Role holds nothing
	// daemon-wide.
	Grants []Grant `json:",omitempty"`
	// ActFor is the kind of subject the credential may act for (see
	// subject.go): a request naming kind:id is then recorded as that
	// subject's and authorised as it, within the credential's own
	// authority. "operator" trusts it to assert operator identities. Empty
	// acts only as itself.
	ActFor    string `json:",omitempty"`
	Revoked   bool
	CreatedAt time.Time
	RevokedAt time.Time
	// ExpiresAt, when set, is when the credential stops authenticating.
	// Zero never expires: the owner's own credential, and a named one
	// issued without a TTL.
	ExpiresAt time.Time `json:",omitempty"`
	// Host is the instance a takeover issued this owner credential for,
	// because that instance's disk held no working one. Empty for every other
	// credential. At most one is active: the next such issue revokes it.
	Host string `json:",omitempty"`
	// Superseded marks a Host credential revoked by a later takeover rather
	// than by an operator. Only this revocation may be replaced automatically:
	// one an operator made stands until an operator undoes it.
	Superseded bool `json:",omitempty"`
	// ForHost marks a named credential whoever hosts the daemon made for its
	// own use, such as a view's, rather than for a person. It only says so:
	// it changes nothing the credential may do.
	ForHost bool `json:",omitempty"`
}

// forHost reports whether the credential belongs to the daemon or its host
// rather than to a person an admin named: one marked so, or the owner's own,
// which the daemon writes to its state directory.
func (r operatorRecord) forHost() bool { return r.ForHost || r.Name == "" }

// expired reports whether the credential's expiry has come at now.
func (r operatorRecord) expired(now time.Time) bool {
	return !r.ExpiresAt.IsZero() && !now.Before(r.ExpiresAt)
}

// active reports whether the credential still authenticates at now.
func (r operatorRecord) active(now time.Time) bool { return !r.Revoked && !r.expired(now) }

// LocalOperatorName is the owner's own operator: the credential in the
// state directory, recorded as operator:local.
const LocalOperatorName = "local"

// Operator roles, from least to most: view reads; operate also runs every
// control and action; configure also applies the fragments of the
// submitted includes it covers; admin also applies the whole config and
// manages secrets and other operators' credentials.
const (
	RoleView      = "view"
	RoleOperate   = "operate"
	RoleConfigure = "configure"
	RoleAdmin     = "admin"
)

var roleRank = map[string]int{RoleView: 1, RoleOperate: 2, RoleConfigure: 3, RoleAdmin: 4}

// ValidRole reports whether role names an operator role.
func ValidRole(role string) bool { return roleRank[role] > 0 }

func (r operatorRecord) role() string {
	switch {
	case r.Name == "":
		return RoleAdmin
	case ValidRole(r.Role):
		return r.Role
	case len(r.Grants) > 0:
		return ""
	}
	return RoleView
}

func (r operatorRecord) name() string {
	if r.Name == "" {
		return LocalOperatorName
	}
	return r.Name
}

var operatorName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// ValidOperatorName reports whether name can name an operator: lower case
// letters, digits and dashes, starting with a letter, up to 32 characters,
// and not the owner's own "local".
func ValidOperatorName(name string) bool {
	return operatorName.MatchString(name) && name != LocalOperatorName
}

// TokenFile is the private operator credential file shape.
type TokenFile struct {
	TokenID string `json:"token_id"`
	Token   string `json:"token"`
}

func newTokenID(prefix string) (string, error) {
	b, err := runtime.NewBearer()
	if err != nil {
		return "", err
	}
	return prefix + b[:22], nil
}

// issueOperatorInTx stores only the digest of a fresh operator bearer. A
// non-zero expires is when it stops authenticating.
func issueOperatorInTx(tx storage.Tx, now time.Time, name, role string, grants []Grant, actFor string, expires time.Time, host string, forHost bool) (TokenFile, error) {
	token, err := runtime.NewBearer()
	if err != nil {
		return TokenFile{}, err
	}
	id, err := newTokenID("otok_")
	if err != nil {
		return TokenFile{}, err
	}
	digest := runtime.TokenDigest(token)
	b, _ := json.Marshal(operatorRecord{TokenID: id, Name: name, Role: role, Grants: grants, ActFor: actFor, CreatedAt: now, ExpiresAt: expires, Host: host, ForHost: forHost})
	if err = tx.Put(authNamespace, "operator/"+digest, b); err != nil {
		return TokenFile{}, err
	}
	b, _ = json.Marshal(digest)
	return TokenFile{TokenID: id, Token: token}, tx.Put(authNamespace, "operator_id/"+id, b)
}

func revokeAllOperatorsInTx(tx storage.Tx, now time.Time) error {
	rows, err := tx.List(authNamespace, "operator/")
	if err != nil {
		return err
	}
	for _, row := range rows {
		var r operatorRecord
		if err = json.Unmarshal(row.Value, &r); err != nil {
			return err
		}
		// An operator's revocation overrides a takeover's, so a credential
		// already retired can't be replaced automatically after this either.
		if r.Revoked && !r.Superseded {
			continue
		}
		if !r.Revoked {
			r.Revoked, r.RevokedAt = true, now
		}
		r.Superseded = false
		b, _ := json.Marshal(r)
		if err = tx.Put(authNamespace, row.Key, b); err != nil {
			return err
		}
	}
	return nil
}

// WriteTokenFile atomically writes an owner-only credential file.
func WriteTokenFile(path string, f TokenFile) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0o600); err == nil {
		if _, err = tmp.Write(append(b, '\n')); err == nil {
			err = tmp.Sync()
		}
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// ReadTokenFile reads and checks a private credential file.
func ReadTokenFile(path string) (TokenFile, error) {
	var f TokenFile
	info, err := os.Lstat(path)
	if err != nil {
		return f, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return f, fmt.Errorf("unsafe credential file permissions")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	if err = decodeStrict(b, &f); err != nil || f.TokenID == "" || f.Token == "" {
		return TokenFile{}, fmt.Errorf("invalid credential file")
	}
	return f, nil
}

// BootstrapOperator creates the first operator credential under the daemon
// lock. It never replaces an existing private file or active credential.
func BootstrapOperator(ctx context.Context, store storage.Store, now func() time.Time, path string) error {
	if _, err := os.Lstat(path); err == nil {
		return ErrCredentialExists
	}
	var file TokenFile
	err := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
		rows, err := tx.List(authNamespace, "operator/")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var r operatorRecord
			// Only the owner's own credential stands in the way: a named
			// operator's is no substitute for the state directory's file.
			if err = json.Unmarshal(row.Value, &r); err == nil && !r.Revoked && r.Name == "" {
				return ErrCredentialExists
			}
		}
		file, err = issueOperatorInTx(tx, now(), "", "", nil, "", time.Time{}, "", false)
		return err
	})
	if err != nil {
		return err
	}
	return WriteTokenFile(path, file)
}

// supersededKept is how many credentials retired by a takeover keep their
// record. A host returning with one of these gets a new credential; one whose
// record is gone holds a credential the state doesn't know, which is never
// replaced implicitly, so this is also how many other hosts may take over
// before a returning host needs auth recover or an empty token file.
const supersededKept = 10

// deleteOperatorInTx deletes the credential record at key and its token ID
// index. A deleted credential is unknown, so it is refused as a revoked one is.
func deleteOperatorInTx(tx storage.Tx, key, tokenID string) error {
	if err := tx.Delete(authNamespace, key); err != nil {
		return err
	}
	if err := tx.Delete(authNamespace, "operator_id/"+tokenID); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	return nil
}

// EnsureHolderOperator gives the instance holding shared state a working owner
// credential in its own private file. The store keeps only digests, so a
// successor on another host can't recover the token its predecessor wrote to
// disk: when the file is missing, or holds a credential a later takeover
// retired, it issues one for this instance. Every other credential stays
// valid, including the one the first instance wrote, and the previous
// takeover's is retired so that hosts coming and going don't accumulate admin
// credentials nobody holds. The records of retired ones go too, but for the
// last supersededKept: a host that starts on an empty disk each time would
// otherwise leave one per start for ever. It returns the new credential's ID, or "" when the
// file already works. A file it can't read, or whose credential an operator
// revoked, let expire or that this store doesn't know, is left alone and
// reported as ErrCredentialExists: a revocation is never undone implicitly.
func EnsureHolderOperator(ctx context.Context, store storage.Store, now func() time.Time, path, instance string) (string, error) {
	if instance == "" {
		return "", errors.New("operator credential: no instance to issue it for")
	}
	held, err := ReadTokenFile(path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return "", fmt.Errorf("%w: %s: %v", ErrCredentialExists, path, err)
	}
	var file TokenFile
	err = store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
		file = TokenFile{}
		at := now()
		if !missing {
			b, err := tx.Get(authNamespace, "operator/"+runtime.TokenDigest(held.Token))
			if errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("%w: %s holds a credential this state doesn't know", ErrCredentialExists, path)
			}
			if err != nil {
				return err
			}
			var r operatorRecord
			if err = json.Unmarshal(b, &r); err != nil {
				return err
			}
			if r.active(at) {
				return nil
			}
			if !r.Superseded {
				return fmt.Errorf("%w: %s holds a revoked or expired credential", ErrCredentialExists, path)
			}
		}
		rows, err := tx.List(authNamespace, "operator/")
		if err != nil {
			return err
		}
		type retired struct {
			key string
			operatorRecord
		}
		var superseded []retired
		for _, row := range rows {
			var r operatorRecord
			if err = json.Unmarshal(row.Value, &r); err != nil {
				return err
			}
			if r.Host != "" && !r.Revoked {
				r.Revoked, r.RevokedAt, r.Superseded = true, at, true
				b, _ := json.Marshal(r)
				if err = tx.Put(authNamespace, row.Key, b); err != nil {
					return err
				}
			}
			if r.Superseded {
				superseded = append(superseded, retired{row.Key, r})
			}
		}
		slices.SortFunc(superseded, func(a, b retired) int {
			return cmp.Or(b.RevokedAt.Compare(a.RevokedAt), b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.key, b.key))
		})
		for _, r := range superseded[min(len(superseded), supersededKept):] {
			if err = deleteOperatorInTx(tx, r.key, r.TokenID); err != nil {
				return err
			}
		}
		file, err = issueOperatorInTx(tx, at, "", "", nil, "", time.Time{}, instance, false)
		return err
	})
	if err != nil || file.Token == "" {
		return "", err
	}
	return file.TokenID, WriteTokenFile(path, file)
}

// RecoverOperator is the locked local recovery/rotation path for a lost
// credential or response: it revokes every operator credential (including any
// ambiguous replacement) and writes a fresh private file.
func RecoverOperator(ctx context.Context, store storage.Store, now func() time.Time, path string) error {
	var file TokenFile
	err := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
		if err := revokeAllOperatorsInTx(tx, now()); err != nil {
			return err
		}
		var err error
		file, err = issueOperatorInTx(tx, now(), "", "", nil, "", time.Time{}, "", false)
		return err
	})
	if err != nil {
		return err
	}
	return WriteTokenFile(path, file)
}

// Lock is the exclusive per-state-directory daemon lock.
type Lock struct{ f *os.File }

// AcquireLock refuses unsafe state directories and concurrent instances.
func AcquireLock(stateDir string) (*Lock, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	if err := checkPrivateDir(stateDir); err != nil {
		return nil, err
	}
	// Before the lock: on a network filesystem the lock itself proves nothing.
	if err := localfs.Require(stateDir, "state directory"); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "daemon.lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("state directory is in use by another instance")
	}
	return &Lock{f}, nil
}
func (l *Lock) Close() error { return l.f.Close() }

func checkPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("unsafe directory permissions: directories must be owner-only 0700")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("unsafe directory ownership")
	}
	return nil
}

// Listen binds the owner-only Unix socket. The caller must hold the daemon
// lock; a stale socket is removed only after ownership checks.
func Listen(_ *Lock, socket string) (net.Listener, error) {
	if !filepath.IsAbs(socket) || len(socket) > maxSocketPath {
		return nil, fmt.Errorf("socket path must be an absolute path shorter than the platform limit; use --socket")
	}
	return listenUnix(socket)
}

// maxSocketPath leaves room under the smallest platform limit for a Unix
// socket path (104 bytes on macOS, including the terminating NUL).
const maxSocketPath = 100

// listenUnix binds an owner-only socket in an owner-only directory, removing
// a stale socket left at the path only when this user owns it.
func listenUnix(socket string) (net.Listener, error) {
	if err := checkPrivateDir(filepath.Dir(socket)); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(socket); err == nil {
		st, ok := info.Sys().(*syscall.Stat_t)
		if info.Mode()&os.ModeSocket == 0 || !ok || int(st.Uid) != os.Getuid() {
			return nil, fmt.Errorf("refusing to replace unexpected file at socket path")
		}
		if err = os.Remove(socket); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(socket, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}
