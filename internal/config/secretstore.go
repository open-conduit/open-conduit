package config

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// The stores a SecretStore writes to, as the scheme of the reference that
// reads a value back (keyring:NAME, file:NAME).
const (
	StoreKeyring = "keyring"
	StoreFile    = "file"
)

// StoredScheme is the reference form that doesn't depend on which store holds
// a value: stored:NAME reads what the daemon's secret store holds under NAME.
const StoredScheme = "stored"

// MaxSecretValue bounds a stored value, as it bounds what a reference may
// resolve to.
const MaxSecretValue = maxSecretOutput

var (
	// ErrSecretName is a name that is not a valid keyring:/file: name.
	ErrSecretName = errors.New("secret names match [a-z][a-z0-9_-]* (at most 63 characters)")
	// ErrSecretValue is an empty or oversized value.
	ErrSecretValue = errors.New("a secret value is 1 byte to 64 KiB")
	// ErrKeyringRefused is the platform keyring refusing to store or remove.
	ErrKeyringRefused = errors.New("the platform keyring refused the secret")
	// ErrSecretInFile is a request for the keyring to hold a name the secrets
	// file already holds: a stored: reference would go on reading the file.
	ErrSecretInFile = errors.New("the secrets file already holds this name")
	// ErrSecretsFile is a secrets file that cannot be read or written.
	ErrSecretsFile = errors.New("the secrets file is unreadable or not a JSON object of strings")
	// ErrStorePolicy is a write to a store whose scheme the daemon's policy
	// doesn't allow.
	ErrStorePolicy = errors.New("the daemon's policy does not allow this secret store")
)

// StoreRefusal is a provider store's refusal of a write, with the safe code
// the operator is shown: the package's own refusal code, or
// provider_unavailable, provider_read_only, provider_refused,
// provider_failed, invalid_reference (an answer that is no reference),
// timeout or cancelled.
type StoreRefusal struct{ Code string }

func (e *StoreRefusal) Error() string { return "secret store refused: " + e.Code }

// KeyringWriter stores and removes values under a keyring service. Remove
// of a name the keyring does not hold is not an error.
// It returns once ctx is done, so a blocked keyring is a refusal, never a
// hang.
type KeyringWriter interface {
	Set(ctx context.Context, service, name, value string) error
	Remove(ctx context.Context, service, name string) error
}

// keyringTimeout bounds one keyring tool run, as CommandTimeout bounds a
// resolver's.
const keyringTimeout = 10 * time.Second

// SecretStore writes the values keyring: and file: references read: the
// platform keyring under KeyringService, and the owner-only secrets file a
// Resolver's SecretsFile names. It never logs, echoes or returns a value.
type SecretStore struct {
	File    string        // owner-only secrets.json
	Keyring KeyringWriter // nil uses the platform keyring
	// Providers finds the running package that serves a scheme, as
	// Resolver.Providers does; a writable scheme's is an
	// extension.SecretWriter (Provide).
	Providers func(scheme string) (p extension.SecretProvider, pkg string, ok bool)
	// Policy, when set, refuses a write to a store whose scheme it doesn't
	// allow (ErrStorePolicy).
	Policy *Policy
	// Cache, when set, is the resolvers' cache, which a write drops what it
	// made stale from (Forget).
	Cache *SecretCache
	// Timeout bounds one provider write (default 10s).
	Timeout time.Duration
	// Owner is the store's stable identity, which a provider write carries
	// so the package touches only what this store made
	// (extension.SecretWrite.Owner). Every host sharing one installation's
	// state answers the same. A provider write without it is refused.
	Owner func(context.Context) (string, error)
	mu    sync.Mutex
}

// ValidSecretName reports whether name may be stored (and referenced as
// keyring:NAME or file:NAME).
func ValidSecretName(name string) bool { return idPattern.MatchString(name) }

// Set stores value under name and returns the reference that reads it.
// store is StoreKeyring, StoreFile or "" for the keyring, falling back to
// the file when no keyring is usable (fellBack reports that it did), each
// only as the policy allows. A name the secrets file already holds stays
// there: "" replaces it in the file and
// StoreKeyring is refused (ErrSecretInFile). That keeps the file's copy
// current whenever both stores hold a name, which stored: references rely on.
func (s *SecretStore) Set(ctx context.Context, name, value, store string) (ref string, fellBack bool, err error) {
	if !ValidSecretName(name) {
		return "", false, ErrSecretName
	}
	if value == "" || len(value) > MaxSecretValue {
		return "", false, ErrSecretValue
	}
	if store != "" && store != StoreKeyring && store != StoreFile {
		return "", false, fmt.Errorf("store is %s or %s", StoreKeyring, StoreFile)
	}
	if store != "" && !s.Policy.AllowsScheme(store) {
		return "", false, ErrStorePolicy
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A secrets file the policy leaves out is never read, so it neither
	// holds a name nor shadows a write.
	file := s.Policy.AllowsStoredFrom(StoreFile)
	values := map[string]string{}
	if file {
		var err error
		if values, err = s.readFile(); err != nil {
			return "", false, err
		}
	}
	_, held := values[name]
	if held && store == StoreKeyring {
		return "", false, ErrSecretInFile
	}
	// A default write goes where the policy allows: the keyring, falling
	// back to the file, or only the one it allows. A name the file holds
	// stays there.
	if store == "" {
		keyring := s.Policy.AllowsStoredFrom(StoreKeyring)
		switch {
		case !keyring && !file:
			return "", false, ErrStorePolicy
		case held:
		case !keyring:
			store = StoreFile
		case !file:
			store = StoreKeyring
		}
	}
	if store != StoreFile && !held {
		if err := s.keyring().Set(ctx, KeyringService, name, value); err == nil {
			s.Forget(name)
			return StoreKeyring + ":" + name, false, nil
		} else if store == StoreKeyring {
			return "", false, ErrKeyringRefused
		}
		fellBack = true
	}
	values[name] = value
	if err := s.writeFile(values); err != nil {
		return "", false, err
	}
	s.Forget(name)
	return StoreFile + ":" + name, fellBack, nil
}

// Provide stores value under name through the package serving the
// writable scheme, handing it config (settings.secret_store.config), and
// returns the reference that reads it back: "<scheme>:<the package's
// reference>". It fails with ErrSecretName, ErrSecretValue, ErrStorePolicy
// or a StoreRefusal, never with the package's error text, and on success
// drops the reference from Cache.
func (s *SecretStore) Provide(ctx context.Context, scheme, name, value string, config json.RawMessage) (string, error) {
	if !ValidSecretName(name) {
		return "", ErrSecretName
	}
	if value == "" || len(value) > MaxSecretValue {
		return "", ErrSecretValue
	}
	if !s.Policy.AllowsScheme(scheme) {
		return "", ErrStorePolicy
	}
	w, err := s.writer(scheme)
	if err != nil {
		return "", err
	}
	owner, err := s.owner(ctx)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()
	rest, err := w.Store(ctx, extension.SecretWrite{Scheme: scheme, Name: name, Value: value, Config: config, Owner: owner})
	if err := writeRefusal(ctx, err); err != nil {
		return "", err
	}
	ref := scheme + ":" + rest
	if ProviderScheme(ref) != scheme {
		return "", &StoreRefusal{Code: "invalid_reference"}
	}
	s.Forget(name, ref)
	return ref, nil
}

// Unprovide removes what the provider reference ref names through the
// package serving its scheme, and drops it from Cache. It fails as Provide
// does. Removing what is already gone succeeds.
func (s *SecretStore) Unprovide(ctx context.Context, ref string) error {
	scheme := ProviderScheme(ref)
	if scheme == "" {
		return &StoreRefusal{Code: "invalid_reference"}
	}
	if !s.Policy.AllowsScheme(scheme) {
		return ErrStorePolicy
	}
	w, err := s.writer(scheme)
	if err != nil {
		return err
	}
	owner, err := s.owner(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()
	_, rest, _ := strings.Cut(ref, ":")
	err = writeRefusal(ctx, w.Delete(ctx, extension.SecretDelete{Scheme: scheme, Reference: rest, Owner: owner}))
	s.Forget("", ref)
	return err
}

func (s *SecretStore) owner(ctx context.Context) (string, error) {
	if s.Owner == nil {
		return "", &StoreRefusal{Code: "no_owner"}
	}
	o, err := s.Owner(ctx)
	if err != nil || o == "" {
		return "", &StoreRefusal{Code: "no_owner"}
	}
	return o, nil
}

// Forget drops from Cache what every reference that reads the stored name
// resolved to, and the provider references refs: whatever they hold may have
// changed. Set, Provide, Unprovide and Remove do so themselves. A caller
// that records where a provider keeps name, which a stored: reference reads,
// does so again once the record is written; so does one told of a write made
// in another process.
func (s *SecretStore) Forget(name string, refs ...string) {
	if s.Cache == nil {
		return
	}
	if name != "" {
		refs = append(refs, StoredScheme+":"+name, StoreKeyring+":"+name, StoreFile+":"+name)
	}
	s.Cache.Forget(refs...)
}

func (s *SecretStore) timeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return 10 * time.Second
}

func (s *SecretStore) writer(scheme string) (extension.SecretWriter, error) {
	if s.Providers == nil {
		return nil, &StoreRefusal{Code: "provider_unavailable"}
	}
	p, _, ok := s.Providers(scheme)
	if !ok || p == nil {
		return nil, &StoreRefusal{Code: "provider_unavailable"}
	}
	w, ok := p.(extension.SecretWriter)
	if !ok {
		return nil, &StoreRefusal{Code: "provider_read_only"}
	}
	return w, nil
}

// writeRefusal maps a provider write's error to a StoreRefusal with a
// safe code, discarding its text.
func writeRefusal(ctx context.Context, err error) error {
	var refused *extension.SecretRefusal
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return &StoreRefusal{Code: "timeout"}
	case ctx.Err() != nil:
		return &StoreRefusal{Code: "cancelled"}
	case err == nil:
		return nil
	case errors.As(err, &refused) && extension.ValidSecretCode(refused.Code):
		return &StoreRefusal{Code: refused.Code}
	case errors.As(err, &refused):
		return &StoreRefusal{Code: "provider_refused"}
	}
	return &StoreRefusal{Code: "provider_failed"}
}

// Remove removes name from store. Removing a name the store does not hold
// succeeds.
func (s *SecretStore) Remove(ctx context.Context, name, store string) error {
	if !ValidSecretName(name) {
		return ErrSecretName
	}
	switch store {
	case StoreKeyring:
		if s.keyring().Remove(ctx, KeyringService, name) != nil {
			return ErrKeyringRefused
		}
		s.Forget(name)
		return nil
	case StoreFile:
		s.mu.Lock()
		defer s.mu.Unlock()
		values, err := s.readFile()
		if err != nil {
			return err
		}
		if _, ok := values[name]; !ok {
			return nil
		}
		delete(values, name)
		if err := s.writeFile(values); err != nil {
			return err
		}
		s.Forget(name)
		return nil
	}
	return fmt.Errorf("store is %s or %s", StoreKeyring, StoreFile)
}

// FileNames are the names the secrets file holds, sorted. The keyring
// cannot be listed without reading its values, so it has no counterpart.
func (s *SecretStore) FileNames() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	values, err := s.readFile()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(values))
	for k := range values {
		names = append(names, k)
	}
	sort.Strings(names)
	return names, nil
}

func (s *SecretStore) keyring() KeyringWriter {
	if s.Keyring != nil {
		return s.Keyring
	}
	return PlatformKeyring
}

func (s *SecretStore) readFile() (map[string]string, error) {
	values := map[string]string{}
	if s.File == "" {
		return nil, ErrSecretsFile
	}
	data, err := ReadFile(s.File)
	if errors.Is(err, fs.ErrNotExist) {
		return values, nil
	}
	if err != nil || json.Unmarshal(data, &values) != nil {
		return nil, ErrSecretsFile
	}
	return values, nil
}

// writeFile replaces the secrets file atomically, owner-only, one sorted
// name per line.
func (s *SecretStore) writeFile(values map[string]string) error {
	names := make([]string, 0, len(values))
	for k := range values {
		names = append(names, k)
	}
	sort.Strings(names)
	var b bytes.Buffer
	b.WriteString("{\n")
	for i, k := range names {
		kb, _ := json.Marshal(k)
		vb, _ := json.Marshal(values[k])
		fmt.Fprintf(&b, "  %s: %s", kb, vb)
		if i < len(names)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("}\n")
	if os.MkdirAll(filepath.Dir(s.File), 0o700) != nil || replace(s.File, b.Bytes()) != nil {
		return ErrSecretsFile
	}
	return nil
}

// PlatformKeyring is the platform's keyring: macOS's security tool or
// libsecret's secret-tool on Linux.
var PlatformKeyring KeyringWriter = platformKeyringWriter{}

// maxSecurityLine is the longest line security -i reads whole. It takes the
// rest of a longer one for another command and stores what came before, so the
// value would be cut short without an error.
const maxSecurityLine = 4096

// securityLine is the line that has security -i store value.
func securityLine(service, name, value string) (string, error) {
	line := fmt.Sprintf("add-generic-password -U -s %s -a %s -X %s\n", service, name, hex.EncodeToString([]byte(value)))
	if len(line) > maxSecurityLine {
		return "", errors.New("the value is too long for the keychain tool")
	}
	return line, nil
}

// platformKeyringWriter drives the platform's keyring tool. The value
// travels on stdin, never in arguments; each run has a deadline and the
// resolver's minimal environment, in its own process group, killed whole.
type platformKeyringWriter struct{}

func keyringCommand(ctx context.Context, stdin string, name string, args ...string) (*exec.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, keyringTimeout)
	cmd := exec.CommandContext(ctx, name, args...)
	env := []string{"PATH=" + CommandPath}
	for _, k := range []string{"HOME", "USER", "LOGNAME", "LANG", "TMPDIR", "DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	cmd.Env, cmd.Dir = env, "/"
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	return cmd, cancel
}

func (platformKeyringWriter) Set(ctx context.Context, service, name, value string) error {
	var cmd *exec.Cmd
	var cancel context.CancelFunc
	switch runtime.GOOS {
	case "darwin":
		line, err := securityLine(service, name, value)
		if err != nil {
			return err
		}
		cmd, cancel = keyringCommand(ctx, line, "/usr/bin/security", "-i")
	case "linux":
		cmd, cancel = keyringCommand(ctx, value, "secret-tool", "store", "--label="+service+" "+name, "service", service, "account", name)
	default:
		return errors.New("no platform keyring")
	}
	defer cancel()
	return cmd.Run()
}

func (platformKeyringWriter) Remove(ctx context.Context, service, name string) error {
	switch runtime.GOOS {
	case "darwin":
		cmd, cancel := keyringCommand(ctx, "", "/usr/bin/security", "delete-generic-password", "-s", service, "-a", name)
		defer cancel()
		err := cmd.Run()
		// security exits 44 when no such item exists.
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 44 {
			return nil
		}
		return err
	case "linux":
		// secret-tool clear succeeds whether or not an item matched.
		cmd, cancel := keyringCommand(ctx, "", "secret-tool", "clear", "service", service, "account", name)
		defer cancel()
		return cmd.Run()
	}
	return errors.New("no platform keyring")
}
