package emailtest

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// Client is a person's mail client: it reads their inbox over IMAP and sends
// over SMTP.
type Client struct {
	s       *Server
	address string
	imap    *imapclient.Client
}

// Dial signs a user's client in.
func (s *Server) Dial(address string) (*Client, error) {
	s.mu.Lock()
	password := s.passwords[address]
	s.mu.Unlock()
	c, err := s.dialIMAP()
	if err != nil {
		return nil, err
	}
	if err := c.Login(address, password).Wait(); err != nil {
		c.Close()
		return nil, err
	}
	return &Client{s: s, address: address, imap: c}, nil
}

func (s *Server) dialIMAP() (*imapclient.Client, error) {
	at, _ := s.Addrs()
	o := &imapclient.Options{TLSConfig: s.TLS()}
	switch s.security {
	case "tls":
		return imapclient.DialTLS(at, o)
	case "starttls":
		return imapclient.DialStartTLS(at, o)
	}
	return imapclient.DialInsecure(at, o)
}

// Close signs out.
func (c *Client) Close() { _ = c.imap.Close() }

// inbox is every message, oldest first, whole, and when each arrived.
func (c *Client) inbox() (raws [][]byte, dates []time.Time, err error) {
	data, err := c.imap.Select("INBOX", nil).Wait()
	if err != nil || data.NumMessages == 0 {
		return nil, nil, err
	}
	whole := &imap.FetchItemBodySection{Peek: true}
	var all imap.SeqSet
	all.AddRange(1, data.NumMessages)
	got, err := c.imap.Fetch(all, &imap.FetchOptions{UID: true, InternalDate: true, BodySection: []*imap.FetchItemBodySection{whole}}).Collect()
	if err != nil {
		return nil, nil, err
	}
	slices.SortFunc(got, func(a, b *imapclient.FetchMessageBuffer) int { return int(a.UID) - int(b.UID) })
	for _, m := range got {
		raws, dates = append(raws, m.FindBodySection(whole)), append(dates, m.InternalDate)
	}
	return raws, dates, nil
}

// Message is a message as a client shows it.
type Message struct {
	From, Subject        string
	To, Cc               []string
	MessageID            string
	InReplyTo            []string
	References           []string
	Plain, HTML          string
	AutoSubmitted        string
	Date                 time.Time
	AuthenticationResult string
}

// Read reads a message as a client does.
func Read(raw []byte) (Message, error) {
	r, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		return Message{}, err
	}
	var m Message
	list := func(key string) []string {
		l, err2 := r.Header.AddressList(key)
		err = errors.Join(err, err2)
		var out []string
		for _, a := range l {
			out = append(out, a.Address)
		}
		return out
	}
	if from := list("From"); len(from) > 0 {
		m.From = from[0]
	}
	m.To, m.Cc = list("To"), list("Cc")
	var errs [5]error
	m.Subject, errs[0] = r.Header.Subject()
	m.MessageID, errs[1] = r.Header.MessageID()
	m.InReplyTo, errs[2] = r.Header.MsgIDList("In-Reply-To")
	m.References, errs[3] = r.Header.MsgIDList("References")
	m.Date, errs[4] = r.Header.Date()
	m.AutoSubmitted, m.AuthenticationResult = r.Header.Get("Auto-Submitted"), r.Header.Get("Authentication-Results")
	if err = errors.Join(append(errs[:], err)...); err != nil {
		return m, err
	}
	for {
		p, err := r.NextPart()
		if err == io.EOF {
			return m, nil
		}
		if err != nil {
			return m, err
		}
		body, err := io.ReadAll(p.Body)
		if err != nil {
			return m, err
		}
		if h, ok := p.Header.(*mail.InlineHeader); ok {
			switch t, _, _ := h.ContentType(); t {
			case "text/plain":
				m.Plain = string(body)
			case "text/html":
				m.HTML = string(body)
			}
		}
	}
}

// Conversations are the inbox's messages as an ordinary client groups them: a
// message is in the conversation of any message it names in References or
// In-Reply-To, or that names it.
func (c *Client) Conversations() ([][]Message, error) {
	raws, _, err := c.inbox()
	if err != nil {
		return nil, err
	}
	var out [][]Message
	var ids []map[string]bool
	for _, raw := range raws {
		m, err := Read(raw)
		if err != nil {
			return nil, err
		}
		names := append(append([]string{m.MessageID}, m.References...), m.InReplyTo...)
		at := slices.IndexFunc(ids, func(known map[string]bool) bool {
			return slices.ContainsFunc(names, func(id string) bool { return known[id] })
		})
		if at < 0 {
			at = len(out)
			out, ids = append(out, nil), append(ids, map[string]bool{})
		}
		out[at] = append(out[at], m)
		for _, id := range names {
			ids[at][id] = true
		}
	}
	return out, nil
}

// Write composes a message the way a client does.
func Write(m Message) []byte {
	var b strings.Builder
	line := func(name, value string) {
		if value != "" {
			fmt.Fprintf(&b, "%s: %s\r\n", name, value)
		}
	}
	brackets := func(ids []string) string {
		if len(ids) == 0 {
			return ""
		}
		return "<" + strings.Join(ids, "> <") + ">"
	}
	line("From", m.From)
	line("To", strings.Join(m.To, ", "))
	line("Cc", strings.Join(m.Cc, ", "))
	line("Subject", m.Subject)
	if m.Date.IsZero() {
		m.Date = time.Now()
	}
	line("Date", m.Date.Format(time.RFC1123Z))
	line("Message-ID", brackets([]string{m.MessageID}))
	line("In-Reply-To", brackets(m.InReplyTo))
	line("References", brackets(m.References))
	line("Auto-Submitted", m.AutoSubmitted)
	line("MIME-Version", "1.0")
	line("Content-Type", "text/plain; charset=utf-8")
	b.WriteString("\r\n" + strings.ReplaceAll(m.Plain, "\n", "\r\n") + "\r\n")
	return []byte(b.String())
}

// Answer is a client's Reply to a message.
func Answer(to Message, from, id, text string) Message {
	subject := to.Subject
	if !strings.HasPrefix(strings.ToLower(subject), "re:") {
		subject = "Re: " + subject
	}
	return Message{From: from, To: []string{to.From}, Subject: subject, MessageID: id, InReplyTo: []string{to.MessageID},
		References: append(slices.Clone(to.References), to.MessageID), Plain: text + "\n\nOn some day, " + to.From + " wrote:\n> " + strings.ReplaceAll(strings.TrimSpace(to.Plain), "\n", "\n> ")}
}

// Send submits a message as the client's user, to everyone in it.
func (c *Client) Send(m Message) error {
	_, at := c.s.Addrs()
	conn, err := net.Dial("tcp", at)
	if err != nil {
		return err
	}
	var s *smtp.Client
	switch c.s.security {
	case "tls":
		o := c.s.TLS()
		o.ServerName = "127.0.0.1"
		s = smtp.NewClient(tls.Client(conn, o))
	case "starttls":
		o := c.s.TLS()
		o.ServerName = "127.0.0.1"
		if s, err = smtp.NewClientStartTLS(conn, o); err != nil {
			return err
		}
	default:
		s = smtp.NewClient(conn)
	}
	defer s.Close()
	c.s.mu.Lock()
	password := c.s.passwords[c.address]
	c.s.mu.Unlock()
	if err := s.Auth(sasl.NewPlainClient("", c.address, password)); err != nil {
		return err
	}
	if err := s.SendMail(c.address, append(slices.Clone(m.To), m.Cc...), bytes.NewReader(Write(m))); err != nil {
		return err
	}
	return s.Quit()
}
