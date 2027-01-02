// Package protocol defines the third-party extension subprocess protocol
// extracted in 07-01 from the shipped first-party workloads: the protocol
// version, the manifest and its validation, the method catalogue mapping
// every wire method to the public in-process contract it carries and the
// first-party use that needed it, and the stable error codes.
//
// The transport is JSON-RPC 2.0 over the extension process's stdin and
// stdout, one JSON object per line, symmetric (both sides send requests).
// The decision, its prototype evidence and the lifecycle, cancellation,
// flow-control, crash and error semantics are recorded in
// site/src/content/docs/architecture/extension-protocol.md. The decision is provisional for
// user review; 07-02 implements loading, handshake and supervision against
// this package.
//
// The protocol adds no core primitive: every method is an adapter over an
// existing public contract (package extension, storage KV and reads,
// observability) or a host composition hook the daemon already drives for
// in-process extensions.
package protocol

import "errors"

// Version is the protocol version this module speaks. Versions are integers
// compared for equality; a handshake picks the highest version both sides
// list, and no common version is a deterministic refusal.
const Version = 1

// Versions lists every protocol version this module speaks.
var Versions = []int{Version}

// ErrIncompatible means the two sides share no protocol version.
var ErrIncompatible = errors.New("protocol: no common protocol version")

// Negotiate returns the highest version present in both lists.
func Negotiate(offered, supported []int) (int, error) {
	best := 0
	for _, o := range offered {
		for _, s := range supported {
			if o == s && o > best {
				best = o
			}
		}
	}
	if best == 0 {
		return 0, ErrIncompatible
	}
	return best, nil
}

// Stable application error codes carried in a JSON-RPC error's data.code.
// Codes are [a-z][a-z0-9_]* and secret-free. Transport-level failures use the
// JSON-RPC reserved numeric codes; everything an extension or the host
// authored uses -32000 with one of these (or an extension's own code, for
// operation refusals, verbatim like extension.OperationError).
const (
	CodeUnsupportedVersion = "unsupported_protocol_version" // handshake refusal
	CodeMethodNotFound     = "method_not_found"             // undeclared or unknown method
	CodeInvalid            = "invalid"                      // malformed params or result (extension.ErrInvalid)
	CodeUnsupported        = "unsupported"                  // capability not offered (extension.ErrUnsupported)
	CodeUnauthorized       = "unauthorized"                 // authority, namespace or scope refused (extension.ErrUnauthorized)
	CodeUndeclared         = "undeclared"                   // family, operation or kind not in the manifest (extension.ErrUndeclared)
	CodeNotFound           = "not_found"                    // no such item (storage.ErrNotFound)
	CodeConflict           = "conflict"                     // revision, KV precondition or lease fence failed (storage.ErrConflict)
	CodeLeaseLost          = "lease_lost"                   // kv.commit: the lease the batch names is not held (storage.ErrLeaseLost)
	CodeCausalLimit        = "causal_limit"                 // chain depth or rate bound (runtime causal limits)
	CodeNotAdoptable       = "not_adoptable"                // executor.recover found nothing to adopt (extension.ErrNotAdoptable)
	CodeAdoptionUnknown    = "adoption_unavailable"         // executor.recover, executor.wait, or what they asked about the run, couldn't tell yet (extension.ErrAdoptionUnavailable)
	CodeNotAccepting       = "not_accepting"                // executor.inject definitely not delivered (extension.ErrNotAccepting)
	CodeNothingToAttach    = "nothing_to_attach"            // executor.attach has nothing yet (extension.ErrNothingToAttach)
	CodeNotLive            = "not_live"                     // executor.live: no segment of the execution is running (extension.ErrNotLive)
	CodeNoContinuity       = "no_continuity"                // executor.continuity: nothing is kept for the Work (extension.ErrNoContinuity)
	CodeNoAccount          = "no_account"                   // executor.account: the binding's account can't be told (extension.ErrNoAccount)
	CodeResourceSetup      = "resource_setup_failed"        // resource exists, setup failed (extension.ErrResourceSetup)
	CodeResourceNotFound   = "resource_not_found"           // no owned lease (extension.ErrResourceNotFound)
	CodeResourceExhausted  = "resource_exhausted"           // capacity too low to create a resource (extension.ErrResourceExhausted)
	CodeResourceVersion    = "resource_version"             // the version to make a resource at is gone (extension.ErrResourceVersion)
	CodeServiceUnavailable = "service_unavailable"          // a service the request depends on didn't answer; data.service names it (extension.OutageError)
	CodeSandboxDenied      = "sandbox_denied"               // a launch need outside the binding's sandbox policy (extension.ErrSandboxDenied)
	CodeSandboxUnavailable = "sandbox_unavailable"          // the binding's sandbox can't run the launch (extension.ErrSandboxUnavailable)
	CodeContainerRunning   = "container_running"            // a container of the execution is still running (extension.ErrContainerRunning)
	CodeContainerUnknown   = "container_unconfirmed"        // the container's state could not be confirmed (extension.ErrContainerUnconfirmed)
	CodeContainerFailed    = "container_failed"             // a container provider couldn't signal, stop, inspect, list, remove or collect, and says why (extension.ErrContainerFailed)
	CodeSiteUnavailable    = "site_unavailable"             // a command couldn't be run at a placement (extension.ErrSiteUnavailable)
	CodeSiteGone           = "site_gone"                    // the placement's machine is gone for good (extension.ErrSiteGone)
	CodeNoCapacity         = "no_capacity"                  // a container provider has no room now; data.reset_at, data.in_use, data.reason_code and data.ends_at optional (extension.NoCapacityError)
	CodeRetryAfter         = "retry_after"                  // retryable executor limit; data.reset_at optional (extension.RetryHint)
	CodeReentrant          = "reentrant_call"               // a callback was made while serving an in-transaction method
	CodeOverloaded         = "overloaded"                   // too many requests in flight; retry later
	CodeCancelled          = "cancelled"                    // the caller cancelled the request
	CodeShuttingDown       = "shutting_down"                // the peer is draining after shutdown
	CodeInternal           = "internal"                     // unauthored failure; details stay in the peer's log; data.panicked when its handler panicked
	CodeSchema             = "unreadable_schema"            // a payload schema version the running manifest cannot read or write (07-02)
	CodeKVDowngrade        = "kv_downgrade"                 // stored extension KV is newer than the manifest's kv_version (07-02)
)

// ErrTransport means the connection to the peer failed: the process exited,
// a pipe broke, or a malformed or truncated message closed the stream. It is
// never an authored refusal; every request in flight fails with it.
var ErrTransport = errors.New("protocol: transport closed")

// Limits are the provisional framing and flow-control bounds of version 1.
const (
	// MaxMessageBytes bounds one framed JSON message. A longer line is a
	// protocol error that closes the connection. It exceeds the runtime's
	// default reconcile page bound (8 MiB of payload, which is raw JSON in
	// domain.Payload) with room for the envelope; delivery bodies, which are
	// bytes, are base64 and grow by a third.
	MaxMessageBytes = 16 << 20
	// MaxOperationInputBytes bounds one toolbelt operation call's input as
	// the host accepts it: the input crosses to the operation's extension
	// in one message, so it is what fits MaxMessageBytes less 2 MiB for the
	// envelope.
	MaxOperationInputBytes = MaxMessageBytes - 2<<20
	// MaxOperationFileBytes is the largest file an operation's input
	// carries inline as base64 (the toolbelt's file_path, sent as
	// content_base64): what fits MaxOperationInputBytes once encoded, with
	// room for the rest of the input.
	MaxOperationFileBytes = MaxMessageBytes/4*3 - 2<<20
	// MaxKVPageBytes is about how much of a message one kv.list page's
	// entries take up once encoded. A page always holds at least one entry.
	MaxKVPageBytes = MaxMessageBytes / 2
	// MaxExecutionsPage and MaxExecutionsPageBytes are the most attempts one
	// paged state.executions answer holds, and about how much of a message
	// they take up. A page always holds at least one attempt.
	MaxExecutionsPage      = 1000
	MaxExecutionsPageBytes = MaxMessageBytes / 2
	// MaxStatePageBytes is about how much of a message the Events or the
	// Work of one paged state.events, state.work_events or state.works
	// answer take up. A page always holds at least one.
	MaxStatePageBytes = MaxMessageBytes / 2
	// MaxChunkBytes bounds the raw bytes of one artifact.write chunk.
	MaxChunkBytes = 256 << 10
	// MaxInflight bounds requests one side serves concurrently; beyond it
	// a request is refused with CodeOverloaded rather than blocking the
	// reader (which also carries the responses nested callbacks wait for).
	MaxInflight = 64
	// MaxControlInflight is the capacity an extension reserves for
	// LaneControl methods on top of MaxInflight, so the calls that prove an
	// attempt has ended still get through when it is at capacity.
	MaxControlInflight = 16
	// InTransactionDeadlineMillis is the hard deadline for methods the host
	// calls while holding a coordination transaction (Method.InTransaction).
	InTransactionDeadlineMillis = 250
)
