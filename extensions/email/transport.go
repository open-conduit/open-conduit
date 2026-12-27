package email

import (
	"context"
	"errors"
)

// transport is how an entry's mail comes and goes: a mailbox (mailbox.go) or a
// platform (platform.go). It knows nothing of threads, senders or Work.
type transport interface {
	// send hands a composed message over to be delivered. It calls commit just
	// before the message may count as sent, and stops when commit fails. Its
	// error is a *refusedError when the message was turned down for what it is,
	// a *notSentError when it wasn't sent but might be later, and otherwise
	// says that nobody knows (errAnswerLost).
	send(ctx context.Context, o outgoing, commit func() error) (sent, error)
	// repeats is that sending a message again is safe when nobody knows
	// whether it went: whoever takes it knows it by its ID.
	repeats() bool
	// raw reads a message again, whole. It is errGone when it isn't there any
	// more.
	raw(ctx context.Context, r record) ([]byte, error)
	// check signs in, sending nothing, and says what it found.
	check(ctx context.Context) (string, error)
	close()
}

// sent is how a message went.
type sent struct {
	// messageID is what it went out under, when that isn't what it was given.
	messageID string
	// note is what an agent should know of it, such as a copy the server
	// wouldn't take.
	note string
}

// refusedError is a message turned down for good. Detail is what the server
// said, on one line.
type refusedError struct{ Detail string }

func (e *refusedError) Error() string { return "the message was refused: " + e.Detail }

// notSentError is a message that wasn't sent, for a reason that may pass.
type notSentError struct {
	Code   string
	Detail string
}

func (e *notSentError) Error() string { return e.Detail }

var (
	// errAnswerLost is a message handed over whose answer never came, so it
	// may have been sent.
	errAnswerLost = errors.New("the mail server's answer was lost, so the message may or may not have been sent")
	// errGone is a message that is no longer where it was.
	errGone = errors.New("the message is no longer there")
)

// mailError is a failure to reach or use a mail server, with a safe code and
// words an operator can act on.
type mailError struct{ Code, Detail string }

func (e *mailError) Error() string { return e.Detail }

// Codes of a mailError and a notSentError.
const (
	codeCredential  = "credential"
	codeUnreachable = "mail_server_unreachable"
	codeSignIn      = "sign_in_refused"
	codeFolder      = "folder_unreadable"
	codeTemporary   = "mail_server_busy"
	codePlatform    = "platform_refused"
)

// failure is a safe code and words for any error of a transport's.
func failure(err error) (code, detail string) {
	var m *mailError
	var n *notSentError
	switch {
	case err == nil:
		return "", ""
	case errors.As(err, &m):
		return m.Code, m.Detail
	case errors.As(err, &n):
		return n.Code, n.Detail
	case errors.Is(err, errCheckLater):
		return "dns_unavailable", err.Error()
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return codeUnreachable, "the mail server took too long to answer"
	}
	return codeUnreachable, "the mail server couldn't be reached, or closed the connection"
}
