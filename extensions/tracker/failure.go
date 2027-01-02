package tracker

import (
	"errors"
	"fmt"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Authored gives a failure to read the service named name (its type) a code
// and a message of its own, so the host records what happened; the text of any
// other error stays in the extension's log. The words are the kit's, but for
// what the service itself says of a refusal (RefusalReason). A refused
// credential never quotes the service, whose answer might repeat it. The cause
// stays reachable with errors.Is and errors.As, and an error the kit doesn't
// know is returned as it is.
func Authored(name string, err error) error {
	var limit *RateLimitError
	var status *StatusError
	var refused *RefusedError
	var answer *AnswerError
	code, message := ErrorCode(err), ""
	switch {
	case errors.As(err, &limit):
		message = fmt.Sprintf("%s's rate limit is in force until %s", name, limit.Until.UTC().Format(time.RFC3339))
	case errors.Is(err, ErrCredentialRefused):
		code, message = "credential_rejected", name+" refused the connection's credential; it may be wrong, expired or revoked"
	case errors.Is(err, ErrCredential):
		code, message = "credential_unavailable", "the "+name+" connection's credential could not be read"
	case errors.Is(err, ErrNotFound):
		message = name + " has nothing where this entry looks, or this connection cannot see it"
	case errors.Is(err, ErrUnreachable):
		message = name + " could not be reached"
	case errors.As(err, &status):
		message = fmt.Sprintf("%s answered HTTP %d%s", name, status.Status, RefusalReason(err))
	case errors.As(err, &refused):
		message = name + " refused the request" + RefusalReason(err)
	case errors.As(err, &answer):
		message = name + " gave an answer that could not be used: " + answer.Reason
	default:
		return err
	}
	return authored{&extension.OperationError{Code: code, Message: message}, err}
}

// FailedScan answers a scan of the service named name whose page could not be
// read because of err. A rate limit is no failure: it puts the same page off
// until the limit lifts (Snapshot.NotBefore). Any other error is the page's, as
// Authored gives it.
func FailedScan(name string, scan extension.Scan, scanID string, err error) (extension.Snapshot, error) {
	var limit *RateLimitError
	if errors.As(err, &limit) {
		return extension.Snapshot{ScanID: scanID, NextCursor: scan.Cursor, NotBefore: limit.Until.UTC()}, nil
	}
	return extension.Snapshot{}, Authored(name, err)
}

// authored is a failure's authored form and its cause.
type authored struct {
	op    *extension.OperationError
	cause error
}

func (e authored) Error() string   { return e.op.Error() }
func (e authored) Unwrap() []error { return []error{e.op, e.cause} }
