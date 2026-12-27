package email

import (
	"context"
	"errors"
	"strings"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// submission is a connection to the mailbox's SMTP server, signed in.
func (m *mailbox) submission(ctx context.Context) (*smtp.Client, error) {
	password, err := m.password(ctx)
	if err != nil {
		return nil, err
	}
	s := *m.cfg.SMTP
	conn, err := m.connect(ctx, s)
	if err != nil {
		return nil, err
	}
	var c *smtp.Client
	if s.Security == SecurityStartTLS {
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		c, err = smtp.NewClientStartTLS(conn, m.tlsFor(s))
		stop()
		if err != nil {
			conn.Close()
			return nil, &mailError{codeUnreachable, "couldn't make a secure connection to " + s.addr() + reason(err)}
		}
	} else {
		c = smtp.NewClient(conn)
	}
	context.AfterFunc(ctx, func() { conn.Close() })
	// The name a server is greeted with; the machine's own says more of the
	// operator than it needs to.
	if err := c.Hello("localhost"); err != nil {
		c.Close()
		return nil, &mailError{codeUnreachable, s.addr() + " didn't greet as a mail server does"}
	}
	var auth sasl.Client
	switch {
	case c.SupportsAuth(sasl.Plain):
		auth = sasl.NewPlainClient("", m.cfg.Username, password)
	case c.SupportsAuth(sasl.Login):
		auth = sasl.NewLoginClient(m.cfg.Username, password)
	default:
		c.Close()
		return nil, &mailError{codeSignIn, "the SMTP server takes no password (it offers neither PLAIN nor LOGIN)"}
	}
	if err := c.Auth(auth); err != nil {
		c.Close()
		var said *smtp.SMTPError
		if errors.As(err, &said) {
			return nil, &mailError{codeSignIn, "the SMTP server refused the sign-in: " + clean(said.Message, 200)}
		}
		return nil, &mailError{codeUnreachable, s.addr() + " closed the connection during the sign-in"}
	}
	return c, nil
}

// send submits a message. Until the end of its data is sent the server has
// taken nothing, so a fault before then is one to try again after. A copy the
// server won't take is left out: it is no reason for the person who asked to
// get no answer.
func (m *mailbox) send(ctx context.Context, o outgoing, commit func() error) (out sent, err error) {
	c, err := m.submission(ctx)
	if err != nil {
		code, detail := failure(err)
		return out, &notSentError{code, detail}
	}
	defer c.Close()
	if err := c.Mail(o.From, nil); err != nil {
		return out, answered(err, "from "+o.From)
	}
	for i, p := range append(append([]Person{}, o.To...), o.Cc...) {
		if err := c.Rcpt(p.Address, nil); err != nil {
			var refused *refusedError
			if err = answered(err, "to "+p.Address); i < len(o.To) || !errors.As(err, &refused) {
				return out, err
			}
			out.note = strings.TrimPrefix(out.note+"; ", "; ") + "not copied to " + p.Address + ", which the mail server refused"
		}
	}
	w, err := c.Data()
	if err != nil {
		return out, answered(err, "")
	}
	if _, err := w.Write(o.Raw); err != nil {
		return out, &notSentError{codeUnreachable, "the SMTP server closed the connection"}
	}
	if err := commit(); err != nil {
		return out, &notSentError{codeUnreachable, "the daemon couldn't keep a record of the message"}
	}
	err = w.Close()
	var said *smtp.SMTPError
	switch {
	case err == nil:
		_ = c.Quit()
		return out, nil
	case errors.As(err, &said):
		return out, answered(err, "")
	}
	return out, errAnswerLost
}

// answered is a server's answer to a step before the message was its to send.
func answered(err error, what string) error {
	var said *smtp.SMTPError
	if !errors.As(err, &said) {
		return &notSentError{codeUnreachable, "the SMTP server closed the connection"}
	}
	detail := clean(said.Message, 300)
	if what != "" {
		detail = "mail " + what + ": " + detail
	}
	if said.Temporary() {
		return &notSentError{codeTemporary, "the SMTP server asked to try later: " + detail}
	}
	return &refusedError{detail}
}
