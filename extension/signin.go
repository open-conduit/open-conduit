package extension

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// A sign-in is a person's own, made in their browser at an outside service,
// which the service answers by sending the browser back to an address with
// what the extension needs to act for them (an OAuth authorization code
// flow, say). The extension that offers it runs both halves and keeps what
// it was given, so a client of the host only opens a page and passes on what
// came back: the CLI from a loopback address, a web application from an
// address of its own.
//
// What the extension keeps is a stored secret, under the name the sign-in
// was started with (KeptSecrets). A config selects it as it does any other,
// so who may use a sign-in is decided where who may use a secret is.

// SignInKind is one kind of sign-in an extension offers, by the extension's
// own name for it. The host lists it as "<extension>.<name>".
type SignInKind struct {
	Name    string
	Summary string
	Args    []ProbeArg
}

// SignInStart asks for a sign-in to begin. Name is the stored secret it is
// kept under; one of that name the extension already keeps is signed in to
// again, and goes on working until the new one is complete. Secrets are
// values an argument names (a client's secret), resolved by the host.
// Redirect is where the service sends the browser back to. Caller is who
// asked.
type SignInStart struct {
	Kind          string
	Name          string
	Args, Secrets map[string]string
	Redirect      string
	Caller        Caller
}

// SignInPage is where the person signs in. State is the value that comes back
// with them, by which a client that serves several people tells whose sign-in
// a return is; it must only complete one for whoever started it. After Expires
// the sign-in has to be started again.
type SignInPage struct {
	URL     string
	State   string
	Expires time.Time
}

// SignInReturn completes a sign-in: Query is the query string the browser came
// back with, as it was.
type SignInReturn struct {
	Name  string
	Query string
}

// The states of a sign-in.
const (
	// SignInPending was started and never completed.
	SignInPending = "pending"
	// SignInReady works, as far as the extension knows.
	SignInReady = "signed_in"
	// SignInEnded no longer works: somebody has to sign in again.
	SignInEnded = "ended"
)

// SignIn is a sign-in the extension keeps. Service names what it is for (a
// server's URL). At and By say when and by whom it was last completed, zero
// when it never was. Reason says why an ended one ended, in fixed words with
// no secret in them.
type SignIn struct {
	Name, Kind string
	Service    string
	State      string
	Reason     string
	At         time.Time
	By         Caller
}

// SignInProvider is implemented by an extension that offers sign-ins. Each
// method refuses with an *OperationError, whose code and message reach the
// caller.
type SignInProvider interface {
	SignInKinds() []SignInKind
	StartSignIn(ctx context.Context, s SignInStart) (SignInPage, error)
	CompleteSignIn(ctx context.Context, r SignInReturn) (SignIn, error)
	// SignIns lists every sign-in the extension keeps. It asks no service.
	SignIns(ctx context.Context) ([]SignIn, error)
	// ForgetSignIn revokes a sign-in where the service allows it, and drops
	// the secret whether or not it did.
	ForgetSignIn(ctx context.Context, name string) error
}

// KeptSecrets are the stored secrets an extension keeps for itself: what a
// sign-in gave it, which it replaces as it is renewed. Each is in the daemon's
// secret store under a name that is the extension's while it keeps it, so a
// config reads it as stored:<name>. The host refuses a name somebody else
// stored, and answers no extension another's.
type KeptSecrets interface {
	// KeepSecret stores or replaces one.
	KeepSecret(ctx context.Context, name, value string) error
	// KeptSecret reads one as it is now, storage.ErrNotFound for one the
	// extension doesn't keep.
	KeptSecret(ctx context.Context, name string) (string, error)
	// DropSecret removes one. Dropping one that isn't kept succeeds.
	DropSecret(ctx context.Context, name string) error
}

// ErrSecretTaken is KeepSecret's refusal of a name somebody else stored.
var ErrSecretTaken = errors.New("the name is another stored secret's")

// Bounds on what crosses in a sign-in.
const (
	MaxSignInURL   = 8 << 10
	MaxSignInQuery = 16 << 10
)

// CheckSignInRedirect accepts an address a browser may be sent back to: https,
// or http to this machine.
func CheckSignInRedirect(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil, len(raw) > 2048, u.Host == "", u.User != nil, u.Fragment != "", u.RawQuery != "":
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" || u.Hostname() == "localhost"):
		return nil
	}
	return errors.New("the redirect address is https, or http to a loopback address, with no query or fragment")
}

// Validate checks a page before a browser is sent to it.
func (p SignInPage) Validate() error {
	u, err := url.Parse(p.URL)
	if err != nil || len(p.URL) > MaxSignInURL || u.Host == "" || u.User != nil || u.Scheme != "https" && u.Scheme != "http" ||
		strings.ContainsFunc(p.URL, unicode.IsControl) {
		return ErrInvalid
	}
	if p.State == "" || len(p.State) > 512 || p.Expires.IsZero() {
		return ErrInvalid
	}
	return nil
}

// Validate checks a sign-in before it is shown.
func (s SignIn) Validate() error {
	if s.Name == "" || s.Kind == "" || s.State != SignInPending && s.State != SignInReady && s.State != SignInEnded {
		return ErrInvalid
	}
	return nil
}
