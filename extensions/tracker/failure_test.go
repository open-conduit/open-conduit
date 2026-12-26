package tracker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// A failure the kit knows crosses to the host with a code and a message of its
// own, and its cause can still be told. Any other crosses as it did.
func TestAuthoredFailure(t *testing.T) {
	until := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		err           error
		code, message string
	}{
		{&RateLimitError{Until: until}, "rate_limited", "acme's rate limit is in force until 2026-12-26T09:00:00Z"},
		{ErrCredentialRefused, "credential_rejected", "acme refused the connection's credential; it may be wrong, expired or revoked"},
		{ErrCredential, "credential_unavailable", "the acme connection's credential could not be read"},
		{fmt.Errorf("listing: %w", ErrNotFound), "not_found", "acme has nothing where this entry looks, or this connection cannot see it"},
		{ErrUnreachable, "unreachable", "acme could not be reached"},
		{&StatusError{Status: 503}, "http_503", "acme answered HTTP 503"},
		{&StatusError{Status: 403, Message: "no access"}, "http_403", "acme answered HTTP 403: no access"},
		{&RefusedError{Message: "no such team"}, "refused", "acme refused the request: no such team"},
		{&AnswerError{Reason: "it broke off"}, "bad_answer", "acme gave an answer that could not be used: it broke off"},
	} {
		err := Authored("acme", tc.err)
		if e := protocol.Encode(err); !e.Own || e.Code != tc.code || e.Message != tc.message {
			t.Errorf("%v crossed as %+v, want %s: %s", tc.err, e, tc.code, tc.message)
		}
		if !errors.Is(err, tc.err) {
			t.Errorf("%v: the cause is lost", tc.err)
		}
	}
	for _, err := range []error{nil, errors.New("s3cret"), context.Canceled, context.DeadlineExceeded, extension.ErrInvalid, storage.ErrNotFound} {
		if got := Authored("acme", err); got != err {
			t.Errorf("%v became %v", err, got)
		}
	}
}
