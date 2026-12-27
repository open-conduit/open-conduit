// Package extension defines public integration contracts, not a wire protocol.
package extension

import (
	"context"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// Source identifies an account/resource namespace within one configured ingress.
// It must survive restarts and credential rotation; secrets never form identity.
type Source struct {
	Namespace string
	ScopeID   domain.ID
}
type EventFamily struct {
	Type        string
	ReDerivable bool
	// Loss describes what cannot be recovered when push is unavailable.
	Loss string
}
type IngressSpec struct{ Families []EventFamily }

// Delivery is one webhook request. ID is often from a header the sender's
// signature doesn't cover, so someone who captured a signed delivery can send
// it again under a fresh ID and deduplication won't catch it. Push should
// therefore take the body as saying only what changed and read the current
// state back from the provider, and refuse an old delivery where the sender
// signs a timestamp (WebhookReceivedAt).
type Delivery struct {
	ID          string
	ReceivedAt  time.Time
	ContentType string
	Body        []byte
}

// Observation is opaque state with a canonical event for this version. Push and
// reconcile MUST produce the same Source/DeliveryID for the same change.
// Version is an equality token, never an ordered counter. ID identifies an item.
// The host marks the Event of a version accepted after another version of the
// same item under the same correlation key (domain.Event.Revises), so a route can tell an item's change from
// one nobody has heard of yet.
//
// An Event about something its Work shouldn't hear unless a route takes it, such
// as words by someone the source's config doesn't let in, carries
// domain.Event.RouteOnly. That isn't part of what the version says, so it may
// change with the config: the host keeps the first it accepted.
type Observation struct {
	ID, Version string
	Event       domain.Event
}
type PushResult struct {
	Observations []Observation
	// Events is reserved for explicitly declared non-re-derivable families.
	Events []domain.Event
}
type Scan struct {
	Source Source
	// ScanID identifies a stable snapshot generation; Cursor is page continuation.
	ScanID, Cursor, Checkpoint string
}

// MaxPageItems and MaxPageBytes bound a Snapshot: the Observations it holds,
// and the whole of it as JSON. The host refuses a page over either, and asks
// for the same one again, so a source with more to give ends its page before
// that and goes on from NextCursor.
const (
	MaxPageItems = 1000
	MaxPageBytes = 8 << 20
)

type Snapshot struct {
	ScanID       string
	Observations []Observation
	NextCursor   string
	// Complete certifies exhaustive coverage of this source, across all pages.
	// False with no NextCursor is a partial scan, never proof of absence.
	Complete bool
	// Checkpoint is usable only after this page and its changes commit.
	Checkpoint string
	// NotBefore, when set, says the provider can't answer this page yet (a
	// rate limit, say) and when to ask again. Such a page carries no
	// Observations, is not Complete, and has NextCursor equal to the Scan's
	// Cursor. The host keeps the generation and asks for the same page at
	// that time; it is pacing, not a failure.
	NotBefore time.Time
	// Unread names items this page came to but the provider could not read,
	// so that one of them doesn't cost the source all the others. The host
	// accepts what the scan did read, reports nothing absent, keeps the last
	// complete checkpoint, shows the items on the source and scans again
	// after a backoff. Complete then certifies everything but these. A fault
	// that isn't one item's (credentials, a rate limit, the connection) is
	// an error from Reconcile, not a page of unread items.
	Unread []UnreadItem
}

// UnreadItem is an item a reconcile page could not read. ID names it to an
// operator, as an Observation's ID does. Code and Message say why, and like
// an OperationError's must be free of secrets.
type UnreadItem struct {
	ID, Code, Message string
}
type Ingress interface {
	Spec() IngressSpec
	Push(context.Context, Source, Delivery) (PushResult, error)
	Reconcile(context.Context, Scan) (Snapshot, error)
}
