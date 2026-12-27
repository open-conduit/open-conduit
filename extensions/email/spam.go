package email

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/open-conduit/open-conduit/extension/inproc"
)

// A provider puts what it takes for spam in a folder of its own, where the
// daemon reads nothing, so a message there gets no answer and leaves no record.
// Whether it is spam is the provider's to say and the mailbox's owner's to
// overrule: the daemon only counts, when doctor asks, what it would have heard.

// spam is what a mailbox's spam folder has that the entry would have heard.
type spam struct {
	// folder is the folder's name, "" when the server marks none.
	folder string
	count  int
	// partly is that the folder had more than maxSpam to look at.
	partly bool
	// named is that admit.authors lists one of the senders, or their domain.
	named bool
	// from is who the latest says it is from, and at when it arrived.
	from string
	at   time.Time
}

const (
	// maxSpam is how many messages of a spam folder are looked at, the latest.
	maxSpam = 500
	// spamTime is how far into its check doctor still looks in spam folders.
	// The host gives the whole check 20 seconds, and a folder slow to answer
	// mustn't cost what the check has to say of signing in.
	spamTime = 12 * time.Second
)

// spam looks through the spam folder's messages since a time. It reads their
// headers alone, and marks and moves nothing.
//
// It judges them by every rule of who is heard but the one that ties a message
// to its sender's domain, which can take the whole message. So a forged one may
// be counted; moved to where it is read, it still isn't heard.
func (m *mailbox) spam(ctx context.Context, set Settings, since time.Time) (out spam, err error) {
	c, err := m.signIn(ctx, nil)
	if err != nil {
		return out, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if out.folder, err = spamFolder(c); err != nil || out.folder == "" || out.folder == m.cfg.IMAP.Folder {
		return out, inWords(err)
	}
	data, err := examine(c, out.folder)
	if err != nil || data.NumMessages == 0 {
		return out, err
	}
	// The server compares days, in a time zone of its own.
	found, err := c.UIDSearch(&imap.SearchCriteria{Since: since.Add(-day)}, nil).Wait()
	if err != nil {
		return out, inWords(err)
	}
	uids := found.AllUIDs()
	if len(uids) == 0 {
		return out, nil
	}
	slices.Sort(uids)
	if n := len(uids) - maxSpam; n > 0 {
		uids, out.partly = uids[n:], true
	}
	header := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true}
	got := c.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{UID: true, InternalDate: true, BodySection: []*imap.FetchItemBodySection{header}})
	defer got.Close()
	for next := got.Next(); next != nil; next = got.Next() {
		msg, err := next.Collect()
		if err != nil {
			return out, inWords(err)
		}
		from, ok := set.wouldHear(msg.FindBodySection(header), msg.InternalDate)
		if !ok || msg.InternalDate.Before(since) {
			continue
		}
		out.count++
		out.named = out.named || set.Names(from)
		if !msg.InternalDate.Before(out.at) {
			out.from, out.at = from, msg.InternalDate
		}
	}
	return out, inWords(got.Close())
}

// wouldHear reports whether a message with this header, arrived at at, is one
// the entry hears if it is from who it says, and who that is.
func (s Settings) wouldHear(header []byte, at time.Time) (from string, ok bool) {
	h, err := readHeader(header)
	if err != nil {
		return "", false
	}
	p := parseHeader(h)
	address, named := p.writtenTo(s.Owns)
	if address == "" {
		return "", false
	}
	if _, settled := s.judgeKind(p, nil); settled {
		return "", false
	}
	from = p.from.Address
	asSaid := Verdicts{SPF: &Verdict{Result: "pass", Domain: domainOf(from)}}
	return from, s.judgeSender(p, asSaid, named, at).heard
}

// spamFolder is the folder the server marks as the one for spam (RFC 6154), ""
// when it marks none. A name is nothing to go by: it is in the account's
// language.
func spamFolder(c *imapclient.Client) (string, error) {
	var options *imap.ListOptions
	if caps := c.Caps(); caps.Has(imap.CapSpecialUse) && caps.Has(imap.CapListExtended) {
		options = &imap.ListOptions{ReturnSpecialUse: true}
	}
	// A server without the extended LIST can have the marks in its plain one.
	folders, err := c.List("", "*", options).Collect()
	if err != nil {
		return "", err
	}
	for _, f := range folders {
		if slices.Contains(f.Attrs, imap.MailboxAttrJunk) && !slices.Contains(f.Attrs, imap.MailboxAttrNoSelect) {
			return f.Mailbox, nil
		}
	}
	return "", nil
}

// spamNote is what doctor says of the mailbox's spam folder, "" when that is
// the folder the entry reads.
func (m *mailbox) spamNote(ctx context.Context, set Settings, now time.Time, raise func(status, code string)) string {
	s, err := m.spam(ctx, set, now.Add(-lately))
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err() // which is why the connection was closed
		}
		_, detail := failure(err)
		raise(inproc.CheckInfo, "spam_unchecked")
		return "its spam folder couldn't be looked in: " + detail
	}
	switch s.folder {
	case "":
		return "its server doesn't say which folder is for spam, so nobody looked there for mail the entry would hear"
	case m.cfg.IMAP.Folder:
		return ""
	}
	in, of := "the spam folder "+strconv.Quote(s.folder), "from the last 7 days"
	if s.partly {
		of = fmt.Sprintf("among its latest %d", maxSpam)
	}
	if s.count == 0 {
		return in + " has no message " + of + " that the entry would hear"
	}
	// With "*", nobody chose the senders, so the provider's is the only word
	// on them: most of what is there is spam, and no fault of the setup.
	status := inproc.CheckInfo
	if s.named {
		status = inproc.CheckWarn
	}
	raise(status, "mail_in_spam")
	to := "the inbox"
	if !strings.EqualFold(m.cfg.IMAP.Folder, "INBOX") {
		to = strconv.Quote(m.cfg.IMAP.Folder)
	}
	return fmt.Sprintf("%s has %s %s that the entry would hear, and nothing there is read (the last says it is from %s, at %s). Move what isn't spam to %s, by marking it as not spam, and it is read",
		in, counted(s.count, "message", "messages"), of, s.from, stamp(s.at), to)
}
