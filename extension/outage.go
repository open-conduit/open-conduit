package extension

import "errors"

// ReasonOutage is the reason a failure gives when a service the run can't do
// without didn't answer, whichever executor met it and whatever the service
// is. A hold for one has it too, for whoever words the wait for a person.
const ReasonOutage = "provider_unavailable"

// Outage says a turn stopped because the service its account is with didn't
// answer (Result.Outage): it couldn't be reached, cut the connection off, or
// said the fault was its own (an HTTP 408 or 5xx). A service that refused what
// it was asked has answered, and so has one that names a limit. What the
// agent's own commands and tool calls met is never one.
type Outage struct {
	// Service is what a sentence calls it ("Anthropic"). It is shown, so it
	// is never a credential. "" leaves the host to name the agent.
	Service string `json:"service,omitempty"`
}

// ErrOutage means a service what was asked depends on didn't answer, as an
// Outage does, so nothing was made and nothing about the request is wrong. A
// resource provider's Acquire refuses with it, in an OutageError, and so does
// any call of a container provider whose engine (a daemon, a cluster, a remote)
// can't be reached or doesn't answer in time.
var ErrOutage = errors.New("a service didn't answer")

// OutageError is ErrOutage with the service it was. The host holds the Work a
// failed acquisition or container launch stopped, spends no retry, and tries it
// again until the service answers. An executor that can't go on without the
// resource or the container ends its run as failed, or returns the error from
// Run having started nothing.
type OutageError struct {
	// Service is what tells the service from the provider's others, and what
	// a sentence calls it: a Git host's name, say, or "Docker". Work that met
	// the same one waits together. It is shown, so it is never a credential.
	// One that names none is an ordinary failure.
	Service string
	// Reason is a line for the Work's history on what happened.
	Reason string
	// Provider is the type of the container provider whose engine it was, ""
	// for a resource provider's service. The host sets it (BoundContainer); a
	// provider's own is ignored.
	Provider string
}

func (e *OutageError) Error() string {
	service := e.Service
	if service == "" {
		service = "a service"
	}
	if e.Reason == "" {
		return service + " didn't answer"
	}
	return service + " didn't answer: " + e.Reason
}

func (e *OutageError) Unwrap() error { return ErrOutage }

// outageOrText is err as the OutageError it is or wraps, and otherwise its text
// alone, for a caller to which nothing else a provider's error is may matter:
// one that is ErrNotAdoptable too would refuse a run that is only undecided.
func outageOrText(err error) error {
	var outage *OutageError
	if errors.As(err, &outage) {
		return outage
	}
	return errors.New(err.Error())
}

// ValidService reports whether name may be recorded and shown as a service's.
func ValidService(name string) bool { return name != "" && shownText(name) }
