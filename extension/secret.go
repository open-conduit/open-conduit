package extension

import (
	"context"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	secretName   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	secretEnvVar = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// ValidSecretRef reports whether ref is an accepted secret reference; it
// never classifies a literal as a reference. Besides the built-in forms
// (stored:, keyring:, file:, env: and cmd:), a reference may name a
// provider scheme ("vault:secret/app#token"): only its syntax is checked
// here, not whether an installed package declares the scheme.
func ValidSecretRef(ref string) bool {
	scheme, rest, ok := strings.Cut(ref, ":")
	switch {
	case !ok:
		return false
	case scheme == "stored", scheme == "keyring", scheme == "file":
		return secretName.MatchString(rest)
	case scheme == "env":
		return secretEnvVar.MatchString(rest)
	case scheme == "cmd":
		return rest != "" && !strings.ContainsAny(rest, "\r\n")
	case secretName.MatchString(scheme):
		return validProviderReference(rest)
	}
	return false
}

// maxProviderReference bounds a provider reference's text after the scheme.
const maxProviderReference = 1024

// validProviderReference is a provider reference's text after the scheme:
// nonempty, at most maxProviderReference bytes, without spaces or control
// characters, so it is one token the provider parses as its own.
func validProviderReference(rest string) bool {
	if rest == "" || len(rest) > maxProviderReference || !utf8.ValidString(rest) {
		return false
	}
	for _, r := range rest {
		if r <= ' ' || r == 0x7f || unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// SecretRequest is one secret reference the host asks a provider to
// resolve: Scheme is one the provider declared (manifest secret_schemes)
// and Reference the text after "<scheme>:", as the operator wrote it in a
// secret slot (a Vault path and field, a secrets manager ARN).
type SecretRequest struct {
	Scheme    string
	Reference string
}

// SecretProvider resolves the secret references of the schemes it declares
// against a secrets manager (Vault, a cloud provider's), with its own
// identity. It owns the manager's protocol, its authentication and its
// errors. The host owns everything else, as for the built-in forms: it asks
// only when a slot's authorised consumer needs the value, holds its answer
// for a bounded lifetime (so a consumer resolving on every request asks
// once), registers it for redaction, records each call by name and
// outcome, never value, and fails closed
// with no fallback when the provider refuses, errs or is down.
//
// Serve returns the value, or a SecretRefusal with a safe code when the
// reference names nothing the provider can serve (not found, denied). Any
// other error is reported to the operator as provider_failed, with its text
// discarded. An empty value is refused as empty.
type SecretProvider interface {
	Serve(ctx context.Context, r SecretRequest) (string, error)
}

// SecretRefusal is a provider's safe answer for a reference it can't serve.
// Code is what the operator is shown (in doctor, GET /v1/secrets and the
// resolution record), so it must never carry the value, the reference or
// the manager's error text: lower-case letters, digits and underscores, at
// most 64 characters (ValidSecretCode). An invalid code is reported as
// provider_refused.
type SecretRefusal struct{ Code string }

func (e *SecretRefusal) Error() string { return "secret refused: " + e.Code }

var secretCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// ValidSecretCode reports whether code is a safe refusal code.
func ValidSecretCode(code string) bool { return secretCode.MatchString(code) }

// SecretWrite is one value the host asks a provider to store: Name is the
// name the operator gave it in the daemon's secret store (a safe secret
// name, [a-z][a-z0-9_-]*), Value the value, Config the operator's opaque
// config for the scheme's store (settings.secret_store.config), or nil
// when there is none, and Owner the stable identity of the secret store
// writing (every host sharing one installation's state has the same).
type SecretWrite struct {
	Scheme string
	Name   string
	Value  string
	Config []byte
	Owner  string
}

// SecretDelete asks a provider to remove what a reference it stored names:
// Reference is the text after "<scheme>:", and Owner the identity of the
// secret store asking, as in SecretWrite.
type SecretDelete struct {
	Scheme    string
	Reference string
	Owner     string
}

// SecretUnowned is the refusal code of a write or delete that would touch
// a value Owner didn't store: another installation's, or one the
// operator's own tooling manages.
const SecretUnowned = "exists_unowned"

// SecretWriter is the optional write side of a SecretProvider, for a scheme
// whose manifest declaration is writable: the host stores a value the
// operator gave it (PUT /v1/secrets/{name}, setup, the Secrets page)
// through the package instead of its own keyring or secrets file.
//
// Store saves w.Value under a place the package chooses for w.Name (for a
// cloud secrets manager, a secret named under a prefix the operator
// configures), creating it or replacing its value, and returns the
// reference text that reads it back through Serve: what follows
// "<scheme>:" in a secret slot. Delete removes what a reference Store
// returned names; removing what is already gone succeeds. Both act only on
// what the same Owner stored: a value that exists but that Owner didn't
// store (another installation's, or one made outside Open Conduit) is
// refused with SecretUnowned and left as it was. Either refuses
// with a SecretRefusal and a safe code; any other error is reported as
// provider_failed with its text discarded. The host decides who may write
// (the admin role), checks the daemon policy's schemes, bounds each call,
// never logs, records or replays the value, and drops what it holds for
// the reference once a write ends.
type SecretWriter interface {
	Store(ctx context.Context, w SecretWrite) (reference string, err error)
	Delete(ctx context.Context, d SecretDelete) error
}

// UnresolvedSecret is one secret a binding's runs would be given that
// doesn't resolve now: its name in the scope and the safe failure code
// (unknown_secret when the scope names no reference for it, or the code its
// resolution failed with). It never carries a value or reference text.
type UnresolvedSecret struct {
	Name string
	Code string
}
