// Package emailtest is a mail provider for tests: a real IMAP server and a real
// SMTP submission server on this machine, over the same mailboxes. What one of
// its users submits is signed for their domain (DKIM), as a provider does, and
// put in the inbox of each of its users it is sent to. Mail from anywhere else
// is Deliver'd. Platform is a hosted platform's own mail service.
package emailtest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-msgauth/dkim"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// Authserv is what the server calls itself in the Authentication-Results it
// adds to what it delivers.
const Authserv = "mx.emailtest.example"

// Selector names the DKIM keys the server signs with.
const Selector = "test"

// Options are how a Server is reached.
type Options struct {
	// Security is "tls", "starttls" or "none".
	Security string
	// Spam is what the server says of SpamFolder: "" marks it in an extended
	// LIST, "plain" in a plain one, which is all it has, "unmarked" doesn't
	// mark it, "missing" marks it when there is no such folder, and "stuck"
	// never answers.
	Spam string
}

// SpamFolder is each user's folder for spam, by a name that has to be asked
// for.
const SpamFolder = "Courrier indésirable"

// Envelope is a message as it was submitted.
type Envelope struct {
	From string
	To   []string
	Raw  []byte
}

// Server is the provider.
type Server struct {
	security string
	spam     string
	closed   chan struct{}
	cert     tls.Certificate
	roots    *x509.CertPool
	imap     *imapserver.Server
	smtp     *smtp.Server
	imapAt   net.Listener
	smtpAt   net.Listener
	mem      *imapmemserver.Server

	mu        sync.Mutex
	users     map[string]*imapmemserver.User
	passwords map[string]string
	keys      map[string]ed25519.PrivateKey
	submitted []Envelope
	refuse    func(from, to string) error
	next      *nextAnswer
	conns     map[net.Conn]bool
	noDNS     bool
	taken     int
}

// Start runs a server until Close.
func Start(o Options) (*Server, error) {
	// httptest's certificate is good for 127.0.0.1.
	ts := httptest.NewTLSServer(nil)
	s := &Server{security: o.Security, spam: o.Spam, closed: make(chan struct{}), cert: ts.TLS.Certificates[0], roots: x509.NewCertPool(), mem: imapmemserver.New(),
		users: map[string]*imapmemserver.User{}, passwords: map[string]string{}, keys: map[string]ed25519.PrivateKey{}, conns: map[net.Conn]bool{}}
	s.roots.AddCert(ts.Certificate())
	ts.Close()
	plain := o.Security == "none"
	config := &tls.Config{Certificates: []tls.Certificate{s.cert}}
	quiet := log.New(io.Discard, "", 0)
	caps := imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapSpecialUse: {}, imap.CapListExtended: {}}
	switch o.Spam {
	case "plain":
		delete(caps, imap.CapListExtended)
	case "unmarked":
		delete(caps, imap.CapSpecialUse)
	}
	s.imap = imapserver.New(&imapserver.Options{InsecureAuth: plain, Logger: quiet, TLSConfig: config, Caps: caps,
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return folders{s.mem.NewSession(), o.Spam, s.closed}, nil, nil
		}})
	s.smtp = smtp.NewServer(smtp.BackendFunc(func(c *smtp.Conn) (smtp.Session, error) { return &session{s: s, conn: c.Conn()}, nil }))
	s.smtp.Domain, s.smtp.AllowInsecureAuth, s.smtp.TLSConfig, s.smtp.ErrorLog = Authserv, plain, config, quiet
	var err error
	if s.imapAt, err = s.listen(config); err != nil {
		return nil, err
	}
	if s.smtpAt, err = s.listen(config); err != nil {
		s.imapAt.Close()
		return nil, err
	}
	go func() { _ = s.imap.Serve(s.imapAt) }()
	go func() { _ = s.smtp.Serve(s.smtpAt) }()
	return s, nil
}

// folders is a session that says what SpamFolder is for, which the library's
// memory server keeps no note of.
type folders struct {
	imapserver.Session
	spam   string
	closed chan struct{}
}

func (f folders) List(w *imapserver.ListWriter, ref string, patterns []string, o *imap.ListOptions) error {
	if f.spam == "stuck" {
		<-f.closed
	}
	if len(patterns) == 0 {
		return f.Session.List(w, ref, patterns, o)
	}
	for _, name := range []string{"INBOX", SpamFolder} {
		if !slices.ContainsFunc(patterns, func(p string) bool { return imapserver.MatchList(name, '/', ref, p) }) {
			continue
		}
		data := &imap.ListData{Mailbox: name, Delim: '/'}
		if name == SpamFolder && (f.spam == "plain" || f.spam != "unmarked" && o.ReturnSpecialUse) {
			data.Attrs = []imap.MailboxAttr{imap.MailboxAttrJunk}
		}
		if err := w.WriteList(data); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) listen(config *tls.Config) (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ln = &tracked{ln, s}
	if s.security == "tls" {
		ln = tls.NewListener(ln, config)
	}
	return ln, nil
}

// tracked remembers its connections, for Disconnect.
type tracked struct {
	net.Listener
	s *Server
}

func (t *tracked) Accept() (net.Conn, error) {
	c, err := t.Listener.Accept()
	if err == nil {
		t.s.mu.Lock()
		t.s.conns[c] = true
		t.s.taken++
		t.s.mu.Unlock()
	}
	return c, err
}

// Close stops the server.
func (s *Server) Close() {
	close(s.closed)
	_ = s.imap.Close()
	_ = s.smtp.Close()
	s.Disconnect()
}

// Disconnect closes every connection, as a provider does now and then.
func (s *Server) Disconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		_ = c.Close()
	}
	clear(s.conns)
}

// Connections is how many connections were ever made.
func (s *Server) Connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.taken
}

// TLS trusts the server's certificate.
func (s *Server) TLS() *tls.Config { return &tls.Config{RootCAs: s.roots} }

// AddUser gives an address a mailbox.
func (s *Server) AddUser(address, password string) {
	u := imapmemserver.NewUser(address, password)
	_ = u.Create("INBOX", nil)
	if s.spam != "missing" {
		_ = u.Create(SpamFolder, nil)
	}
	s.mem.AddUser(u)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[address], s.passwords[address] = u, password
	s.key(domainOf(address))
}

// Alias has mail to an address put in another's mailbox.
func (s *Server) Alias(alias, address string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[alias] = s.users[address]
}

// Renumber makes the server give a user's inbox a new UIDVALIDITY, with the
// same messages.
func (s *Server) Renumber(address string) error {
	c, err := s.Dial(address)
	if err != nil {
		return err
	}
	defer c.Close()
	kept, dates, err := c.inbox()
	if err != nil {
		return err
	}
	s.mu.Lock()
	u := s.users[address]
	s.mu.Unlock()
	if err := errors.Join(u.Delete("INBOX"), u.Create("INBOX", nil)); err != nil {
		return err
	}
	for i, raw := range kept {
		if err := s.Put(address, raw, dates[i]); err != nil {
			return err
		}
	}
	return nil
}

// Empty deletes every message in a user's inbox.
func (s *Server) Empty(address string) error {
	c, err := s.Dial(address)
	if err != nil {
		return err
	}
	defer c.Close()
	data, err := c.imap.Select("INBOX", nil).Wait()
	if err != nil || data.NumMessages == 0 {
		return err
	}
	var all imap.SeqSet
	all.AddRange(1, data.NumMessages)
	if err := c.imap.Store(all, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		return err
	}
	return c.imap.Expunge().Close()
}

func domainOf(address string) string { return address[strings.LastIndexByte(address, '@')+1:] }

// key is a domain's signing key. s.mu is held.
func (s *Server) key(domain string) ed25519.PrivateKey {
	if s.keys[domain] == nil {
		_, s.keys[domain], _ = ed25519.GenerateKey(rand.Reader)
	}
	return s.keys[domain]
}

// ErrNoDNS is what LookupTXT answers while DNS is down.
var ErrNoDNS = &net.DNSError{Err: "server misbehaving", IsTemporary: true}

// FailDNS makes LookupTXT fail for now, or stop failing.
func (s *Server) FailDNS(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noDNS = down
}

// LookupTXT is the DNS of the domains the server signs for.
func (s *Server) LookupTXT(_ context.Context, name string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.noDNS {
		return nil, ErrNoDNS
	}
	domain, ok := strings.CutPrefix(name, Selector+"._domainkey.")
	if ok && s.keys[domain] != nil {
		return []string{"v=DKIM1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(s.keys[domain].Public().(ed25519.PublicKey))}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

// Signed is raw with domain's DKIM signature over headers, or over the usual
// ones.
func (s *Server) Signed(raw []byte, domain string, headers ...string) []byte {
	if len(headers) == 0 {
		headers = []string{"From", "To", "Cc", "Subject", "Date", "Message-Id", "In-Reply-To", "References", "Content-Type"}
	}
	s.mu.Lock()
	key := s.key(domain)
	s.mu.Unlock()
	var out bytes.Buffer
	if err := dkim.Sign(&out, bytes.NewReader(raw), &dkim.SignOptions{Domain: domain, Selector: Selector, Signer: key, HeaderKeys: headers,
		HeaderCanonicalization: dkim.CanonicalizationRelaxed, BodyCanonicalization: dkim.CanonicalizationRelaxed}); err != nil {
		panic(err)
	}
	return out.Bytes()
}

// Refuse has the server ask fn about each recipient, and answer with its error.
func (s *Server) Refuse(fn func(from, to string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse = fn
}

// nextAnswer is how the server answers the next message's content.
type nextAnswer struct {
	status int
	say    string
	lost   bool
}

// AnswerNext has the server answer the next message as an HTTP service would
// with status (429 for now, any other from 400 for good), saying say, or with
// lost take it and close the connection without a word. Those after it are
// taken.
func (s *Server) AnswerNext(status int, say string, lost bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = &nextAnswer{status, say, lost}
}

// Submitted are the messages the server was given to send.
func (s *Server) Submitted() []Envelope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Envelope{}, s.submitted...)
}

// Deliver puts a message that comes from elsewhere in to's inbox, with the
// headers a receiving server adds: the return path, and verdicts, which is what
// follows the server's name in Authentication-Results ("" for none).
func (s *Server) Deliver(to, returnPath, verdicts string, raw []byte) error {
	head := "Return-Path: <" + returnPath + ">\r\nReceived: from elsewhere by " + Authserv + "; " + time.Now().Format(time.RFC1123Z) + "\r\n"
	if verdicts != "" {
		head += "Authentication-Results: " + Authserv + "; " + verdicts + "\r\n"
	}
	return s.Put(to, append([]byte(head), raw...), time.Now())
}

// Put puts a message in to's inbox as it is, as one that arrived at at.
func (s *Server) Put(to string, raw []byte, at time.Time) error { return s.put("INBOX", to, raw, at) }

// PutSpam is Put for a message the server takes for spam.
func (s *Server) PutSpam(to string, raw []byte, at time.Time) error {
	return s.put(SpamFolder, to, raw, at)
}

func (s *Server) put(folder, to string, raw []byte, at time.Time) error {
	s.mu.Lock()
	u := s.users[to]
	s.mu.Unlock()
	if u == nil {
		return fmt.Errorf("emailtest: %s has no mailbox", to)
	}
	_, err := u.Append(folder, literal{bytes.NewReader(raw), int64(len(raw))}, &imap.AppendOptions{Time: at})
	return err
}

// Spam is how many messages are in a user's spam folder, and how many of them
// nobody has read.
func (s *Server) Spam(address string) (messages, unread int, err error) {
	s.mu.Lock()
	u := s.users[address]
	s.mu.Unlock()
	got, err := u.Status(SpamFolder, &imap.StatusOptions{NumMessages: true, NumUnseen: true})
	if err != nil {
		return 0, 0, err
	}
	return int(*got.NumMessages), int(*got.NumUnseen), nil
}

// NotSpam marks everything in a user's spam folder as not spam, which moves it
// to their inbox.
func (s *Server) NotSpam(address string) error {
	c, err := s.Dial(address)
	if err != nil {
		return err
	}
	defer c.Close()
	data, err := c.imap.Select(SpamFolder, nil).Wait()
	if err != nil || data.NumMessages == 0 {
		return err
	}
	var all imap.SeqSet
	all.AddRange(1, data.NumMessages)
	_, err = c.imap.Move(all, "INBOX").Wait()
	return err
}

type literal struct {
	io.Reader
	size int64
}

func (l literal) Size() int64 { return l.size }

// Inbox is every message in a user's inbox, oldest first, whole.
func (s *Server) Inbox(address string) ([][]byte, error) {
	c, err := s.Dial(address)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	raws, _, err := c.inbox()
	return raws, err
}

// Connection is an email connection's config for a user.
func (s *Server) Connection(address string) json.RawMessage {
	at := func(ln net.Listener) map[string]any {
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		n, _ := strconv.Atoi(port)
		return map[string]any{"host": host, "port": n, "security": s.security}
	}
	out, _ := json.Marshal(map[string]any{"username": address, "imap": at(s.imapAt), "smtp": at(s.smtpAt)})
	return out
}

// Addrs are the IMAP and SMTP servers' addresses.
func (s *Server) Addrs() (imap, smtp string) {
	return s.imapAt.Addr().String(), s.smtpAt.Addr().String()
}

// session is a submission.
type session struct {
	s    *Server
	conn net.Conn
	user string
	env  Envelope
}

func (*session) AuthMechanisms() []string { return []string{sasl.Plain} }

func (c *session) Auth(string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(_, username, password string) error {
		c.s.mu.Lock()
		defer c.s.mu.Unlock()
		if want, ok := c.s.passwords[username]; !ok || want != password {
			return smtp.ErrAuthFailed
		}
		c.user = username
		return nil
	}), nil
}

func (c *session) Reset()        { c.env = Envelope{} }
func (c *session) Logout() error { return nil }

func (c *session) Mail(from string, _ *smtp.MailOptions) error {
	if c.user == "" {
		return smtp.ErrAuthRequired
	}
	c.env.From = from
	return nil
}

func (c *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	c.s.mu.Lock()
	refuse := c.s.refuse
	c.s.mu.Unlock()
	if refuse != nil {
		if err := refuse(c.env.From, to); err != nil {
			return err
		}
	}
	c.env.To = append(c.env.To, to)
	return nil
}

func (c *session) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	c.env.Raw = raw
	c.s.mu.Lock()
	next := c.s.next
	c.s.next = nil
	if next == nil || next.lost {
		c.s.submitted = append(c.s.submitted, c.env)
	}
	c.s.mu.Unlock()
	switch {
	case next == nil || next.lost:
	case next.status == http.StatusTooManyRequests:
		return &smtp.SMTPError{Code: 452, Message: next.say}
	default:
		return &smtp.SMTPError{Code: 552, Message: next.say}
	}
	domain := domainOf(c.env.From)
	signed := c.s.Signed(raw, domain)
	for _, to := range c.env.To {
		c.s.mu.Lock()
		local := c.s.users[to] != nil
		c.s.mu.Unlock()
		if !local {
			continue
		}
		if err := c.s.Deliver(to, c.env.From, "dkim=pass header.d="+domain+"; spf=pass smtp.mailfrom="+c.env.From, signed); err != nil {
			return err
		}
	}
	if next != nil {
		_ = c.conn.Close()
	}
	return nil
}
