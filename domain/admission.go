package domain

// The control Events that record admission in a Work's history. The runtime
// accepts them addressed to the Work; an extension reads them through
// storage.HeldForAdmission to decide what held Work means in its domain.
const (
	// EventAdmissionHeld records Work held beyond its scope's admission limit.
	EventAdmissionHeld = "core.admission.held"
	// EventAdmissionReleased records held Work let in as a place freed.
	EventAdmissionReleased = "core.admission.released"
	// EventManualRelease records an operator releasing a Work's hold, which
	// admits Work held for admission at once.
	EventManualRelease = "core.manual.release"
	// EventCapacityHeld records Work held because its container provider
	// had no room for the launch.
	EventCapacityHeld = "core.capacity.held"
	// EventCapacityReleased records a capacity hold ending at its time, or
	// sooner because a container was freed, so the Work's launch is tried
	// again.
	EventCapacityReleased = "core.capacity.released"
	// EventLimitHeld records Work held because the account its binding signs
	// in with is at its usage limit.
	EventLimitHeld = "core.limit.held"
	// EventLimitReleased records a usage-limit hold ending by itself: at its
	// time, because the account answered again, or because the Work signs in
	// with another now.
	EventLimitReleased = "core.limit.released"
	// EventOutageHeld records Work held because a service it can't run
	// without didn't answer.
	EventOutageHeld = "core.outage.held"
	// EventOutageReleased records an outage hold ending by itself: for the
	// Work to try whether the service answers, because it does, because it has
	// been away too long to wait for, or because the Work signs in with another
	// account now.
	EventOutageReleased = "core.outage.released"
	// EventSecretHeld records Work held because a secret its binding needs
	// isn't stored.
	EventSecretHeld = "core.secret.held"
	// EventSecretReleased records a secret hold ending by itself: because
	// every secret the Work needs is stored now, or an operator moved the Work
	// or holds it instead.
	EventSecretReleased = "core.secret.released"
)
