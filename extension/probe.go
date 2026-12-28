package extension

import (
	"context"
	"encoding/json"
	"errors"
)

// SetupProbe is a named, read-only check a setup session's agent may run
// (issue #127): whether Claude Code is signed in, which GitHub accounts gh
// knows. A probe takes declared arguments, never a command line or a
// secret reference, runs without a shell, and returns safe output: no
// secret, no account detail it doesn't need. Each one lives with the code
// that knows its domain; its full name is its owner's name, a dot and Name
// ("claude-code.status").
type SetupProbe struct {
	Name    string
	Summary string
	Args    []ProbeArg
	// Secrets marks a probe that takes secrets an operator gives it by
	// reference, before any entry or connection holds them. The host
	// resolves each and hands the probe the values for that one run
	// (ProbeSecretsFrom), so its arguments name them as a config names its
	// secrets. Only an operator's own run gives any: a setup session's
	// agent can't, since it also chooses where the probe would send them.
	Secrets bool
	Run     func(ctx context.Context, args map[string]string) (ProbeResult, error)
}

// ProbeArg is one argument a probe takes.
//
// Connection marks an argument whose value is a connection ID. The host then
// runs the probe only for a session in a scope whose authorization grants
// that connection, when the connection is of a type the probe's owner
// declares, and hands the probe the connection for that one run
// (ProbeConnectionFrom). The agent names the connection and never sees its
// credential. Only an applied connection qualifies: one still in a change
// set could point a stored credential at a URL the agent chose.
type ProbeArg struct {
	Name, Summary string
	Required      bool
	Connection    bool
}

// ProbeConnection is the connection a probe was run through: its nonsecret
// config, the names of its secrets, and a resolver that works only while
// this run lasts.
type ProbeConnection struct {
	ID, Type string
	Config   json.RawMessage
	Secrets  []string
	Secret   func(ctx context.Context, name string) (string, error)
}

type probeConnectionKey struct{}

// WithProbeConnection is ctx carrying the connection a probe runs through.
func WithProbeConnection(ctx context.Context, c ProbeConnection) context.Context {
	return context.WithValue(ctx, probeConnectionKey{}, c)
}

// ProbeConnectionFrom is the connection the host granted this probe run, if
// the run named one through a Connection argument.
func ProbeConnectionFrom(ctx context.Context) (ProbeConnection, bool) {
	c, ok := ctx.Value(probeConnectionKey{}).(ProbeConnection)
	return c, ok
}

// ProbeSecrets are the secrets an operator gave a probe run: their names,
// and a resolver that works only while the run lasts.
type ProbeSecrets struct {
	Names  []string
	Secret func(ctx context.Context, name string) (string, error)
}

type probeSecretsKey struct{}

// WithProbeSecrets is ctx carrying the secrets a probe run was given.
func WithProbeSecrets(ctx context.Context, s ProbeSecrets) context.Context {
	return context.WithValue(ctx, probeSecretsKey{}, s)
}

// ProbeSecretsFrom are the secrets this probe run was given, if any.
func ProbeSecretsFrom(ctx context.Context) (ProbeSecrets, bool) {
	s, ok := ctx.Value(probeSecretsKey{}).(ProbeSecrets)
	return s, ok
}

// ProbeResult is a probe's output and the command it stands for, shown to
// the operator ("gh auth status").
type ProbeResult struct {
	Command string
	Output  any
}

// SetupProbes is implemented by an extension or executor that offers probes
// to setup sessions.
type SetupProbes interface {
	SetupProbes() []SetupProbe
}

// ErrProbeInput refuses a probe's arguments; its text says why and is shown
// to the agent, so it must be fixed and secret-free.
var ErrProbeInput = errors.New("invalid probe input")

// The codes a failed probe answers with its reason (ProbeCode), so the
// agent that ran it knows what to do next. A probe may answer a code of its
// own instead, for a failure its caller does something particular about.
const (
	// ProbeInvalidInput: the arguments are wrong; the reason says how.
	ProbeInvalidInput = "invalid_input"
	// ProbeNeedsInput: the probe needed an answer it can't ask for; give
	// it as an argument.
	ProbeNeedsInput = "needs_input"
	// ProbeTimeout: the probe ran out of time.
	ProbeTimeout = "timeout"
	// ProbeFailed: anything else; the reason is all there is.
	ProbeFailed = "failed"
)

// ProbeError is a probe's failure with its code (ProbeInvalidInput and the
// rest, or the probe's own) and a reason, which the agent sees, so it must be fixed and
// secret-free. One coded ProbeInvalidInput is ErrProbeInput.
type ProbeError struct {
	Code, Reason string
}

func (e *ProbeError) Error() string { return e.Reason }

// Is makes an invalid_input ProbeError match ErrProbeInput.
func (e *ProbeError) Is(target error) bool {
	return target == ErrProbeInput && e.Code == ProbeInvalidInput
}

// ProbeCode is the code a failed probe answers: a ProbeError's own,
// ProbeInvalidInput for ErrProbeInput, ProbeTimeout for a deadline, and
// ProbeFailed for anything else.
func ProbeCode(err error) string {
	var pe *ProbeError
	switch {
	case errors.As(err, &pe) && pe.Code != "":
		return pe.Code
	case errors.Is(err, ErrProbeInput):
		return ProbeInvalidInput
	case errors.Is(err, context.DeadlineExceeded):
		return ProbeTimeout
	}
	return ProbeFailed
}
