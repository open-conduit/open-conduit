package protocol

import (
	"context"
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Error is an authored protocol error: a stable code and a short,
// secret-free message. It crosses the wire as a JSON-RPC error with code
// -32000 and data.code, and maps back onto the public sentinel errors, so
// errors.Is(err, extension.ErrNotAdoptable) holds on the receiving side.
type Error struct {
	Code    string
	Message string
	// Own says the code is the sender's own (an extension.OperationError's),
	// not the protocol's, even when it is spelled like one of the
	// protocol's: "not_found" from an operation's handler is its refusal,
	// never storage.ErrNotFound.
	Own bool
	// ResetAt is carried by CodeRetryAfter (extension.RetryHint) and
	// CodeNoCapacity (extension.NoCapacityError.RetryAt).
	ResetAt *time.Time
	// InUse is carried by CodeNoCapacity (extension.NoCapacityError.InUse).
	InUse bool
	// ReasonCode and EndsAt are carried by CodeNoCapacity
	// (extension.NoCapacityError's).
	ReasonCode string
	EndsAt     *time.Time
	// Service is carried by CodeServiceUnavailable
	// (extension.OutageError.Service).
	Service string
	// Panicked is carried by CodeInternal: the handler serving the call
	// panicked, rather than returning an error. Only the connection that
	// recovered the panic says so, never a peer passing on the error it got.
	Panicked bool
	// Diagnostics are carried by a CodeInvalid answer to validate: the
	// owner's own reasons for refusing a config object
	// (extension.ConfigError), which the host passes through.
	Diagnostics []ConfigDiagnostic
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "protocol: " + e.Code
	}
	return "protocol: " + e.Code + ": " + e.Message
}

// sentinels maps protocol codes onto the public Go errors they carry.
var sentinels = []struct {
	code string
	err  error
}{
	{CodeInvalid, extension.ErrInvalid},
	{CodeUnsupported, extension.ErrUnsupported},
	{CodeUnauthorized, extension.ErrUnauthorized},
	{CodeUndeclared, extension.ErrUndeclared},
	{CodeNotFound, storage.ErrNotFound},
	{CodeConflict, storage.ErrConflict},
	{CodeLeaseLost, storage.ErrLeaseLost},
	{CodeNotAdoptable, extension.ErrNotAdoptable},
	{CodeNotAccepting, extension.ErrNotAccepting},
	{CodeNothingToAttach, extension.ErrNothingToAttach},
	{CodeNotLive, extension.ErrNotLive},
	{CodeNoContinuity, extension.ErrNoContinuity},
	{CodeNoAccount, extension.ErrNoAccount},
	{CodeResourceSetup, extension.ErrResourceSetup},
	{CodeResourceNotFound, extension.ErrResourceNotFound},
	{CodeResourceExhausted, extension.ErrResourceExhausted},
	{CodeResourceVersion, extension.ErrResourceVersion},
	{CodeUnsupportedVersion, ErrIncompatible},
	{CodeCancelled, context.Canceled},
}

// confinement are the sandbox and container refusals and failures, and a
// recovery neither could decide, whose messages cross with them.
var confinement = []struct {
	code string
	err  error
}{
	{CodeAdoptionUnknown, extension.ErrAdoptionUnavailable},
	{CodeSandboxDenied, extension.ErrSandboxDenied},
	{CodeSandboxUnavailable, extension.ErrSandboxUnavailable},
	{CodeContainerRunning, extension.ErrContainerRunning},
	{CodeContainerUnknown, extension.ErrContainerUnconfirmed},
	// Before site_unavailable, which it also is.
	{CodeSiteGone, extension.ErrSiteGone},
	{CodeSiteUnavailable, extension.ErrSiteUnavailable},
	// Last: one that is also any of the above says more as that.
	{CodeContainerFailed, extension.ErrContainerFailed},
}

// Unwrap returns the public sentinel the code carries, if any.
func (e *Error) Unwrap() error {
	if e.Code == CodeInvalid && len(e.Diagnostics) > 0 {
		return e.configError()
	}
	return sentinel(e.Code)
}

// configError is the extension.ConfigError the diagnostics carry.
func (e *Error) configError() *extension.ConfigError {
	ce := &extension.ConfigError{}
	for _, d := range e.Diagnostics {
		ce.Add(d.Path, d.Code, d.Message)
	}
	return ce
}

// RetryAfter is a received CodeRetryAfter error: the only authored error
// that is an extension.RetryHintProvider, so a peer's other refusals (not
// adoptable, invalid, internal) never read as "wait and retry". Its
// Err carries the code, message and reset.
type RetryAfter struct{ Err *Error }

func (e RetryAfter) Error() string { return e.Err.Error() }

// RetryHint implements extension.RetryHintProvider.
func (e RetryAfter) RetryHint() extension.RetryHint {
	return extension.RetryHint{ResetAt: e.Err.ResetAt}
}

// Unwrap returns the authored error, so errors.As finds the *Error.
func (e RetryAfter) Unwrap() error { return e.Err }

// Errorf returns an authored protocol error.
func Errorf(code, message string) error { return &Error{Code: code, Message: message} }

// Encode turns any Go error into the authored error that crosses the wire.
// Public sentinels map to their codes; an extension.OperationError crosses
// verbatim, marked as the sender's own; a RetryHintProvider becomes
// CodeRetryAfter. Anything else is unauthored and crosses as CodeInternal with
// no detail, which stays in the sender's own log.
func Encode(err error) *Error {
	var pe *Error
	authored := errors.As(err, &pe)
	// Before an authored error: what is said of the run usually wraps one, the
	// provider's own failure, which isn't an answer about the run. An executor
	// that refuses the run in spite of it has refused.
	if errors.Is(err, extension.ErrAdoptionUnavailable) {
		if !extension.AdoptionUnavailable(err) {
			return &Error{Code: CodeNotAdoptable, Message: CodeNotAdoptable}
		}
		if !authored || pe.Code != CodeAdoptionUnknown {
			return &Error{Code: CodeAdoptionUnknown, Message: err.Error()}
		}
	}
	if authored {
		return pe
	}
	// A config refusal's diagnostics are fixed text the owner authored
	// (extension.ConfigDiagnostic), so they cross.
	if ds := extension.ConfigDiagnostics(err); len(ds) > 0 {
		out := &Error{Code: CodeInvalid, Message: "invalid config"}
		for _, d := range ds {
			out.Diagnostics = append(out.Diagnostics, ConfigDiagnostic{Path: d.Path, Code: d.Code, Message: d.Message})
		}
		return out
	}
	var oe *extension.OperationError
	if errors.As(err, &oe) {
		return &Error{Code: oe.Code, Message: oe.Message, Own: true}
	}
	// Before the confinement refusals: it may wrap one, and its reason and
	// time are what the host holds the Work on.
	if errors.Is(err, extension.ErrNoCapacity) {
		out := &Error{Code: CodeNoCapacity, Message: err.Error()}
		var refusal *extension.NoCapacityError
		if errors.As(err, &refusal) {
			out.Message, out.ResetAt, out.InUse = refusal.Reason, refusal.RetryAt, refusal.InUse
			out.ReasonCode, out.EndsAt = refusal.ReasonCode, refusal.EndsAt
		}
		return out
	}
	if errors.Is(err, extension.ErrOutage) {
		out := &Error{Code: CodeServiceUnavailable, Message: CodeServiceUnavailable}
		var outage *extension.OutageError
		if errors.As(err, &outage) {
			out.Message, out.Service = outage.Reason, outage.Service
		}
		return out
	}
	var hint extension.RetryHintProvider
	if errors.As(err, &hint) {
		return &Error{Code: CodeRetryAfter, Message: "retryable executor limit", ResetAt: hint.RetryHint().ResetAt}
	}
	if errors.Is(err, storage.ErrLeaseLost) || errors.Is(err, storage.ErrClaimed) {
		return &Error{Code: CodeConflict, Message: "lease fenced"}
	}
	if errors.Is(err, storage.ErrInvalid) {
		return &Error{Code: CodeInvalid, Message: "invalid"}
	}
	if errors.Is(err, extension.ErrConflict) {
		return &Error{Code: CodeConflict, Message: "registration conflict"}
	}
	if errors.Is(err, extension.ErrResourceExhausted) {
		// The refusal says what to free; providers author it from sizes and
		// workspace names only.
		return &Error{Code: CodeResourceExhausted, Message: err.Error()}
	}
	// A sandbox or container refusal says which need or launch it refused,
	// from paths and the provider's own words, so the executor can report it.
	for _, s := range confinement {
		if errors.Is(err, s.err) {
			return &Error{Code: s.code, Message: err.Error()}
		}
	}
	for _, s := range sentinels {
		if errors.Is(err, s.err) {
			return &Error{Code: s.code, Message: s.code}
		}
	}
	return &Error{Code: CodeInternal, Message: "internal error"}
}

// Decode returns the Go error for an authored error received from a peer:
// a sentinel-carrying *Error for protocol codes, and an
// extension.OperationError for an extension's own operation codes.
func Decode(code, message string, resetAt *time.Time) error {
	return DecodeWith(code, message, resetAt, nil)
}

// DecodeWith is Decode for an error that may carry config diagnostics
// (Error.Diagnostics), which only CodeInvalid keeps.
func DecodeWith(code, message string, resetAt *time.Time, diagnostics []ConfigDiagnostic) error {
	return DecodeError(Error{Code: code, Message: message, ResetAt: resetAt, Diagnostics: diagnostics})
}

// DecodeError is Decode for everything an error may carry. Each field is
// kept only for the codes that carry it.
//
// A code that isn't marked Own is read by its name: a peer built before the
// mark existed sends none, so its own code is taken for the protocol's when
// the two are spelled alike.
func DecodeError(e Error) error {
	switch {
	case e.Own:
		return &extension.OperationError{Code: e.Code, Message: e.Message}
	case e.Code == CodeInvalid && len(e.Diagnostics) > 0:
		return &Error{Code: e.Code, Message: e.Message, Diagnostics: e.Diagnostics}
	case e.Code == CodeRetryAfter:
		return RetryAfter{&Error{Code: e.Code, Message: e.Message, ResetAt: e.ResetAt}}
	case e.Code == CodeNoCapacity:
		return &extension.NoCapacityError{Reason: e.Message, RetryAt: e.ResetAt, InUse: e.InUse, ReasonCode: e.ReasonCode, EndsAt: e.EndsAt}
	case e.Code == CodeServiceUnavailable:
		return &extension.OutageError{Service: e.Service, Reason: e.Message}
	case e.Code == CodeInternal:
		return &Error{Code: e.Code, Message: e.Message, Panicked: e.Panicked}
	case Known(e.Code):
		return &Error{Code: e.Code, Message: e.Message}
	}
	return &extension.OperationError{Code: e.Code, Message: e.Message}
}

// Known reports whether code is one of the protocol's own codes.
func Known(code string) bool {
	switch code {
	case CodeMethodNotFound, CodeCausalLimit, CodeNoCapacity, CodeServiceUnavailable, CodeRetryAfter, CodeReentrant, CodeOverloaded, CodeShuttingDown, CodeInternal, CodeSchema, CodeKVDowngrade:
		return true
	}
	// A code that carries a public error is always the protocol's: read as an
	// extension's own, it would come back as a different error.
	return sentinel(code) != nil
}

// sentinel is the public error a protocol code carries, or nil.
func sentinel(code string) error {
	for _, s := range sentinels {
		if s.code == code {
			return s.err
		}
	}
	for _, s := range confinement {
		if s.code == code {
			return s.err
		}
	}
	return nil
}

// Panicked reports whether err is a peer's answer that its handler panicked. A
// peer built before the mark existed doesn't say, so its panic reads as any
// other CodeInternal.
func Panicked(err error) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Panicked
}

// ErrorCode returns err's protocol code, or "" when err is not authored.
func ErrorCode(err error) string {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}
