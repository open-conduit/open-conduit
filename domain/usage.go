package domain

import "time"

// TypeExecutionUsage is the Event the host accepts for each landed result
// that used something, in the transaction that stores the result.
// SchemaExecutionUsage is its payload (UsageRecord). Its sequence is the
// cursor a collector follows (GET /v1/events?type=core.execution.usage).
const (
	TypeExecutionUsage   = "core.execution.usage"
	SchemaExecutionUsage = "core.execution.usage.v1"
)

// UsageContainer is the container a usage record's segment ran in, as its
// pin recorded it when the segment ran. CPUs and Memory are the limits the
// binding planned for the container, in its config's terms (Memory as
// written there, such as "8g"); each is absent when the binding set none
// and the provider's default applied. Size is the machine's size, in units
// a collector can sum, and says where it came from, so a collector can weigh
// a segment's active time by it from the feed alone; what that size costs
// is the operator's business. A segment that ran in no container has no
// UsageContainer at all.
type UsageContainer struct {
	Provider string     `json:"provider,omitempty"`
	Image    string     `json:"image,omitempty"`
	Digest   string     `json:"digest,omitempty"`
	ID       string     `json:"id,omitempty"`
	CPUs     float64    `json:"cpus,omitempty"`
	Memory   string     `json:"memory,omitempty"`
	Size     *UsageSize `json:"size,omitempty"`
}

// Where a UsageSize came from (UsageSize.Source).
const (
	// SizeProvider: the provider reported what it provisioned, which may be
	// more than the binding asked for (a platform rounds a request up to a
	// size it offers, a VM provider picks an instance type) or its own
	// default when the binding set no limits.
	SizeProvider = "provider"
	// SizeRequested: the provider reported nothing, so the size is the
	// binding's limits; a limit the binding didn't set is absent.
	SizeRequested = "requested"
	// SizeUnknown: the provider reported nothing and the binding set no
	// limits, so the container ran at a default nobody recorded.
	SizeUnknown = "unknown"
)

// UsageSize is the size of the machine a segment's container ran on: CPUs,
// which may be fractional, and MemoryBytes, memory in bytes. Source says
// where it came from (SizeProvider, SizeRequested or SizeUnknown); a field
// is absent when that source doesn't give it.
type UsageSize struct {
	Source      string  `json:"source"`
	CPUs        float64 `json:"cpus,omitempty"`
	MemoryBytes int64   `json:"memory_bytes,omitempty"`
}

// UsageRecord is what one landed result added to its attempt's usage. The
// records of an attempt sum to its usage. Amounts are as the executor
// reported them, by unit: a cost is the executor's figure, which may not be
// what anyone is billed. Attribution is the executor's opaque description of
// what did the work (a model, a provider); the core reads no meaning into it.
type UsageRecord struct {
	Work        string             `json:"work"`
	Execution   string             `json:"execution"`
	Scope       string             `json:"scope"`
	Binding     string             `json:"binding,omitempty"`
	Executor    string             `json:"executor,omitempty"`
	Segment     int                `json:"segment"`
	StartedAt   *time.Time         `json:"started_at,omitempty"`
	EndedAt     *time.Time         `json:"ended_at,omitempty"`
	Container   *UsageContainer    `json:"container,omitempty"`
	Amounts     map[string]float64 `json:"amounts"`
	Attribution map[string]string  `json:"attribution,omitempty"`
}
