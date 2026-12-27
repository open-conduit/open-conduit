package email

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/open-conduit/open-conduit/storage"
)

// mailbox is the transport of an entry whose operator points it at a mailbox
// they already have: read over IMAP, and sent from over SMTP (smtp.go). It only
// ever reads the mailbox (EXAMINE and BODY.PEEK): nothing is marked as read,
// moved or deleted, so a person can go on using it.
//
// It keeps one connection to read with, and another that waits for the server
// to say there is new mail (watch). What the second says is only a reason to
// read sooner: the reading is the same, from the last message taken in.
type mailbox struct {
	cfg      ConnectionConfig
	password func(context.Context) (string, error)
	tls      *tls.Config

	mu sync.Mutex
	c  *imapclient.Client
}

func (*mailbox) repeats() bool { return false }

func (m *mailbox) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.c != nil {
		_ = m.c.Close()
		m.c = nil
	}
}

// connect opens a connection to s, encrypted unless it is upgraded later.
func (m *mailbox) connect(ctx context.Context, s ServerConfig) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 20 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", s.addr())
	if err != nil {
		return nil, &mailError{codeUnreachable, "couldn't connect to " + s.addr() + reason(err)}
	}
	if s.Security != SecurityTLS {
		return conn, nil
	}
	secure := tls.Client(conn, m.tlsFor(s))
	limited, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := secure.HandshakeContext(limited); err != nil {
		conn.Close()
		return nil, &mailError{codeUnreachable, "couldn't make a secure connection to " + s.addr() + reason(err)}
	}
	return secure, nil
}

func (m *mailbox) tlsFor(s ServerConfig) *tls.Config {
	c := &tls.Config{}
	if m.tls != nil {
		c = m.tls.Clone()
	}
	c.ServerName = s.Host
	return c
}

// reason is why a connection failed, when the error is one that says so safely.
func reason(err error) string {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var op *net.OpError
	switch {
	case errors.As(err, &dns):
		return ": the name couldn't be looked up"
	case errors.As(err, &cert):
		return ": its certificate isn't valid for that name"
	case errors.As(err, &record):
		return `: it didn't answer in TLS (security "starttls" is for a port that begins in the clear)`
	case errors.As(err, &op) && op.Timeout(), errors.Is(err, context.DeadlineExceeded):
		return ": it didn't answer in time"
	case errors.As(err, &op):
		return ": " + clean(op.Err.Error(), 100)
	}
	return ""
}

// signIn is a new connection, signed in.
func (m *mailbox) signIn(ctx context.Context, news *imapclient.UnilateralDataHandler) (*imapclient.Client, error) {
	password, err := m.password(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := m.connect(ctx, m.cfg.IMAP.ServerConfig)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	options := &imapclient.Options{UnilateralDataHandler: news}
	var c *imapclient.Client
	if m.cfg.IMAP.Security == SecurityStartTLS {
		options.TLSConfig = m.tlsFor(m.cfg.IMAP.ServerConfig)
		if c, err = imapclient.NewStartTLS(conn, options); err != nil {
			return nil, &mailError{codeUnreachable, "couldn't make a secure connection to " + m.cfg.IMAP.addr() + reason(err)}
		}
	} else {
		c = imapclient.New(conn, options)
	}
	if err := c.Login(m.cfg.IMAP.Username, password).Wait(); err != nil {
		_ = c.Close()
		var said *imap.Error
		if errors.As(err, &said) {
			return nil, &mailError{codeSignIn, "the IMAP server refused the sign-in: " + clean(said.Text, 200)}
		}
		return nil, &mailError{codeUnreachable, m.cfg.IMAP.addr() + " closed the connection during the sign-in" + reason(err)}
	}
	return c, nil
}

// with runs fn on the reading connection, opening one when there is none. A
// server drops a connection nobody uses, so one that was already open and turns
// out to be gone is replaced and fn run again; fn must be fine with that.
func (m *mailbox) with(ctx context.Context, fn func(*imapclient.Client) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for fresh := m.c == nil; ; fresh = true {
		if m.c == nil {
			c, err := m.signIn(ctx, nil)
			if err != nil {
				return err
			}
			m.c = c
		}
		c := m.c
		stop := context.AfterFunc(ctx, func() { _ = c.Close() })
		err := fn(c)
		stop()
		if err == nil {
			return nil
		}
		var said *imap.Error
		var known *mailError
		select {
		case <-c.Closed():
		default:
			if errors.As(err, &said) {
				return inWords(err)
			}
			if errors.As(err, &known) || ctx.Err() == nil && !isConnection(err) {
				return err
			}
		}
		_ = c.Close()
		m.c = nil
		if fresh || ctx.Err() != nil {
			return err
		}
	}
}

// inWords is err, with an IMAP server's refusal of a command in words an
// operator can act on.
func inWords(err error) error {
	var said *imap.Error
	if errors.As(err, &said) {
		return &mailError{codeFolder, "the IMAP server refused a command: " + clean(said.Text, 200)}
	}
	return err
}

// isConnection reports whether err is a connection's, rather than something
// fn's own work met.
func isConnection(err error) bool {
	var op net.Error
	return errors.As(err, &op) || errors.Is(err, net.ErrClosed) || strings.Contains(err.Error(), "EOF")
}

// open opens the folder mail is taken in from.
func (m *mailbox) open(c *imapclient.Client) (*imap.SelectData, error) {
	return examine(c, m.cfg.IMAP.Folder)
}

// examine opens a folder to read it only.
func examine(c *imapclient.Client, folder string) (*imap.SelectData, error) {
	data, err := c.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	var said *imap.Error
	if errors.As(err, &said) {
		return nil, &mailError{codeFolder, "the folder " + strconv.Quote(folder) + " couldn't be opened: " + clean(said.Text, 200)}
	}
	return data, err
}

// place is how far a mailbox has been read.
type place struct {
	// Validity is the server's word for whether UIDs still mean what they did.
	Validity uint32 `json:"validity"`
	// Last is the last UID read.
	Last uint32 `json:"last"`
	// At is when the mailbox was last read, and Began when it first was.
	At    time.Time `json:"at"`
	Began time.Time `json:"began"`
	// Renumbered is the last UID there was when the server numbered its
	// messages anew: up to it are some from before Began, which are left
	// alone.
	Renumbered uint32 `json:"renumbered,omitempty"`
	// Later are the messages whose sender couldn't be checked yet.
	Later []unchecked `json:"later,omitempty"`
}

// unchecked is a message waiting for its sender to be checked.
type unchecked struct {
	UID   uint32    `json:"uid"`
	Since time.Time `json:"since"`
}

const (
	placeKey = "mailbox"
	// maxPull is how many messages one pass reads.
	maxPull = 50
	// checkFor is how long a message waits for DNS before it is given up on
	// and recorded as not heard.
	checkFor = 4 * time.Hour
	// checkEvery is how often it is tried.
	checkEvery = time.Minute
)

// pull takes in the messages that came since the last pass, and says whether
// there are more, and how many wait for their sender to be checked. The first
// pass only notes where the mailbox ends: what is already there is left alone.
func (m *mailbox) pull(ctx context.Context, e *entry) (more bool, waiting int, err error) {
	err = m.with(ctx, func(c *imapclient.Client) error {
		more, waiting = false, 0
		data, err := m.open(c)
		if err != nil {
			return err
		}
		at, begun, err := e.place(ctx)
		if err != nil {
			return err
		}
		now := e.x.now().UTC()
		uids, err := m.fresh(c, data, at, begun)
		if err != nil {
			return err
		}
		if !begun {
			return e.keepPlace(ctx, place{Validity: data.UIDValidity, Last: slices.Max(append(uids, 0)), At: now, Began: now.Truncate(time.Second)})
		}
		if at.Validity != data.UIDValidity {
			at = place{Validity: data.UIDValidity, At: at.At, Began: at.Began, Renumbered: slices.Max(append(uids, 0))}
		}
		more = len(uids) > maxPull
		uids = uids[:min(len(uids), maxPull)]
		// The held ones first: they came first.
		held := at.Later
		at.Later = nil
		for i, h := range held {
			err := m.takeOne(ctx, c, e, h.UID, at, now.Sub(h.Since) >= checkFor)
			switch {
			case errors.Is(err, errCheckLater):
				at.Later = append(at.Later, h)
			case failed(err):
				at.Later = append(at.Later, held[i:]...)
				return errors.Join(err, e.keepPlace(context.WithoutCancel(ctx), at))
			}
		}
		for _, uid := range uids {
			err := m.takeOne(ctx, c, e, uid, at, false)
			if failed(err) {
				// What was read stands, so that a pass that is always cut
				// short still gets on.
				return errors.Join(err, e.keepPlace(context.WithoutCancel(ctx), at))
			}
			if errors.Is(err, errCheckLater) {
				at.Later = append(at.Later, unchecked{UID: uid, Since: now})
			}
			at.Last = uid
		}
		waiting, at.At = len(at.Later), now
		return e.keepPlace(ctx, at)
	})
	return more, waiting, err
}

// failed reports whether err stops a pass: anything but a message that isn't the
// entry's, is gone, or waits for its sender to be checked.
func failed(err error) bool {
	return err != nil && !errors.Is(err, errNotOurs) && !errors.Is(err, errGone) && !errors.Is(err, errCheckLater)
}

// fresh are the UIDs to read, in order: those past the last read, every one
// when none was, and after the server numbered its messages anew, those that
// came since the day before the last pass (known ones are recognised).
func (m *mailbox) fresh(c *imapclient.Client, data *imap.SelectData, at place, begun bool) ([]uint32, error) {
	criteria := &imap.SearchCriteria{}
	same := begun && at.Validity == data.UIDValidity
	switch {
	case data.NumMessages == 0:
		return nil, nil
	case same && data.UIDNext != 0 && uint32(data.UIDNext) == at.Last+1:
		return nil, nil // nothing new, as at most passes
	case !begun && data.UIDNext != 0:
		return []uint32{uint32(data.UIDNext) - 1}, nil
	case same:
		var set imap.UIDSet
		set.AddRange(imap.UID(at.Last+1), 0)
		criteria.UID = []imap.UIDSet{set}
	case begun:
		criteria.Since = at.At.Add(-day)
	}
	found, err := c.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, err
	}
	var out []uint32
	for _, u := range found.AllUIDs() {
		// "n:*" names the last message even when it is below n.
		if !same || uint32(u) > at.Last {
			out = append(out, uint32(u))
		}
	}
	slices.Sort(out)
	return out, nil
}

func ref(validity, uid uint32) string { return fmt.Sprintf("imap:%d/%d", validity, uid) }

// takeOne takes in one message. Its headers are read first, and nothing more of
// one that isn't for the entry.
func (m *mailbox) takeOne(ctx context.Context, c *imapclient.Client, e *entry, uid uint32, in place, lastTry bool) error {
	header := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true}
	head, err := fetch(c, uid, header, true)
	if err != nil {
		return err
	}
	if uid <= in.Renumbered && head.InternalDate.Before(in.Began) {
		return errNotOurs
	}
	a := arrival{raw: head.FindBodySection(header), ref: ref(in.Validity, uid), at: head.InternalDate, lastTry: lastTry}
	h, err := readHeader(a.raw)
	if err != nil {
		return errNotOurs // nothing in it says whose it is
	}
	if to, _ := parseHeader(h).writtenTo(e.settings().Owns); to == "" {
		return errNotOurs
	}
	if head.RFC822Size > MaxMessage {
		a.headerOnly = true
	} else {
		whole := &imap.FetchItemBodySection{Peek: true}
		msg, err := fetch(c, uid, whole, false)
		if err != nil {
			return err
		}
		a.raw = msg.FindBodySection(whole)
	}
	_, err = e.take(ctx, a)
	return err
}

// fetch reads a section of one message.
func fetch(c *imapclient.Client, uid uint32, section *imap.FetchItemBodySection, about bool) (*imapclient.FetchMessageBuffer, error) {
	got, err := c.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{UID: true, InternalDate: about, RFC822Size: about, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(got, func(b *imapclient.FetchMessageBuffer) bool {
		return uint32(b.UID) == uid && b.FindBodySection(section) != nil
	})
	if i < 0 {
		return nil, errGone
	}
	return got[i], nil
}

// raw reads a message again: by its place, or by its Message-ID once the server
// has numbered its messages anew.
func (m *mailbox) raw(ctx context.Context, r record) (raw []byte, err error) {
	err = m.with(ctx, func(c *imapclient.Client) error {
		data, err := m.open(c)
		if err != nil {
			return err
		}
		var validity, uid uint32
		if n, _ := fmt.Sscanf(r.Ref, "imap:%d/%d", &validity, &uid); n != 2 || validity != data.UIDValidity {
			if uid = 0; r.MessageID != "" {
				found, err := c.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-Id", Value: "<" + r.MessageID + ">"}}}, nil).Wait()
				if err != nil {
					return err
				}
				if all := found.AllUIDs(); len(all) > 0 {
					uid = uint32(all[0])
				}
			}
		}
		if uid == 0 || data.NumMessages == 0 {
			return errGone
		}
		whole := &imap.FetchItemBodySection{Peek: true}
		msg, err := fetch(c, uid, whole, true)
		if err != nil {
			return err
		}
		raw = msg.FindBodySection(whole)
		return nil
	})
	return raw, err
}

// errNoIdle is a server that can't say when mail comes.
var errNoIdle = errors.New("the IMAP server doesn't offer IDLE")

// watch waits for the server to say there is new mail and calls news for it,
// until ctx ends, connecting again whenever the connection is lost. up is told
// whether the server is being listened to. It returns at once for a server
// without IDLE, whose mailbox is only read on its interval.
func (m *mailbox) watch(ctx context.Context, news func(), up func(bool)) {
	for wait := time.Second; ctx.Err() == nil; wait = min(2*wait, 5*time.Minute) {
		began := time.Now()
		err := m.listen(ctx, news, up)
		up(false)
		if errors.Is(err, errNoIdle) {
			return
		}
		if time.Since(began) > time.Minute {
			wait = time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// listen is one connection of watch's.
func (m *mailbox) listen(ctx context.Context, news func(), up func(bool)) error {
	arrived := make(chan struct{}, 1)
	c, err := m.signIn(ctx, &imapclient.UnilateralDataHandler{Mailbox: func(d *imapclient.UnilateralDataMailbox) {
		if d.NumMessages != nil {
			select {
			case arrived <- struct{}{}:
			default:
			}
		}
	}})
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if !c.Caps().Has(imap.CapIdle) {
		return errNoIdle
	}
	if _, err := m.open(c); err != nil {
		return err
	}
	// The library begins IDLE again every 28 minutes, before a server may
	// give up on it.
	idle, err := c.Idle()
	if err != nil {
		return err
	}
	defer func() { _ = idle.Close() }()
	up(true)
	news() // whatever came while nothing listened
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.Closed():
			return net.ErrClosed
		case <-arrived:
			news()
		}
	}
}

// check signs in to both servers.
func (m *mailbox) check(ctx context.Context) (string, error) {
	c, err := m.signIn(ctx, nil)
	if err != nil {
		return "", err
	}
	defer c.Close()
	if _, err := m.open(c); err != nil {
		return "", err
	}
	said := "signed in to " + m.cfg.IMAP.Host
	if !c.Caps().Has(imap.CapIdle) {
		said += " (without IDLE, so mail is only read on the entry's interval)"
	}
	s, err := m.submission(ctx)
	if err != nil {
		return "", err
	}
	defer s.Close()
	return said + " and " + m.cfg.SMTP.Host, nil
}

// place reads how far the entry's mailbox has been read.
func (e *entry) place(ctx context.Context) (at place, begun bool, err error) {
	err = e.view(ctx, func(tx storage.Tx) error {
		at, begun, err = get[place](tx, e.book.ns, placeKey+e.mailboxID())
		return err
	})
	return at, begun, err
}

func (e *entry) keepPlace(ctx context.Context, at place) error {
	return e.transact(ctx, func(tx storage.Tx) error { return put(tx, e.book.ns, placeKey+e.mailboxID(), at) })
}

// mailboxID tells the entry's mailbox from another it is pointed at later,
// whose messages have UIDs of their own.
func (e *entry) mailboxID() string {
	m, ok := e.mail().(*mailbox)
	if !ok {
		return ""
	}
	return "/" + digest(strings.ToLower(m.cfg.IMAP.Host), m.cfg.IMAP.Username, m.cfg.IMAP.Folder)[:16]
}
