package storage

import "context"

// Credential is the secret a backend needs to reach the state its locations
// name (a database password), from a source that can change: the backend
// asks it each time it opens a connection, so a short-lived token or a
// rotated password is used as it is when the connection opens, with no
// restart. Like a password in a client's environment, it decides whether a
// connection is allowed, not which state it reaches, so it is no part of a
// location and is never stored, logged or shown with one.
//
// The host owns the source, and its errors must carry no part of the value.
// The backend never shows the value, nor an error text that could repeat it.
type Credential func(ctx context.Context) (string, error)

// CredentialBackend is a Backend whose connections can take their password
// from a Credential. WithCredential returns the backend bound to it, with
// every other interface the backend implements (SharedBackend,
// RecoveryStater): each call through it asks the Credential before each
// connection it opens, and the Databases and Inspections it opens go on
// asking it for as long as they are open.
type CredentialBackend interface {
	Backend
	WithCredential(Credential) Backend
}

// CredentialEventArchiveBackend is CredentialBackend for an event archive.
type CredentialEventArchiveBackend interface {
	EventArchiveBackend
	WithCredential(Credential) EventArchiveBackend
}
