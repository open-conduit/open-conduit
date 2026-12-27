package email

import (
	"bytes"
	"html"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
)

// answer is a message the entry sends: an agent's answer to a message, the
// entry's own (an acknowledgement, a failure reply), or one that answers none.
type answer struct {
	from    string
	to, cc  []Person
	subject string
	// text is what it says, in Markdown.
	text      string
	messageID string
	at        time.Time
	// parent is the message it answers, the zero record for none.
	parent record
}

// maxReferences is how many messages an answer names before it: the first,
// which a thread is called after, and the latest.
const maxReferences = 30

// references are the messages an answer to r names: those r did, and r.
func references(r record) []string {
	refs := slices.Clone(r.Refs)
	if r.MessageID != "" {
		refs = append(refs, r.MessageID)
	}
	if len(refs) > maxReferences {
		refs = append(refs[:1:1], refs[len(refs)-maxReferences+1:]...)
	}
	return refs
}

// replyAll is who an answer to r goes to: its sender, whom the entry has
// checked, and as copies everyone else on it but the entry itself (own). It
// never goes to a Reply-To, which a signature may not cover. The copies give
// nobody a say: only somebody the entry heard can have put them there, and one
// who writes back is heard only if the entry admits them.
func replyAll(r record, own func(string) bool, senderOnly bool) (to, cc []Person) {
	to = []Person{r.From}
	if senderOnly {
		return to, nil
	}
	for _, p := range append(slices.Clone(r.To), r.Cc...) {
		same := func(q Person) bool { return q.Address == p.Address }
		if !own(p.Address) && !slices.ContainsFunc(to, same) && !slices.ContainsFunc(cc, same) {
			cc = append(cc, p)
		}
	}
	return to, cc
}

// raw composes the message: the agent's Markdown as HTML and as plain text,
// with the earlier message quoted below it as a mail client does, and the
// headers that keep it in its thread.
//
// Auto-Submitted is half of why no loop can form (judge.go): it tells every
// system that keeps to RFC 3834 not to answer. X-Auto-Response-Suppress is how
// Exchange is told the same.
func (a answer) raw() ([]byte, error) {
	var h mail.Header
	// A field is added on top of those before it, so the last set comes first.
	h.SetContentType("multipart/alternative", nil)
	h.Set("Mime-Version", "1.0")
	h.Set("X-Auto-Response-Suppress", "All")
	if a.parent.Message == "" {
		h.Set("Auto-Submitted", "auto-generated")
	} else {
		h.Set("Auto-Submitted", "auto-replied")
	}
	if refs := references(a.parent); len(refs) > 0 {
		h.SetMsgIDList("References", refs)
	}
	if a.parent.MessageID != "" {
		h.SetMsgIDList("In-Reply-To", []string{a.parent.MessageID})
	}
	h.SetMessageID(a.messageID)
	h.SetDate(a.at)
	h.SetSubject(a.subject)
	if len(a.cc) > 0 {
		h.SetAddressList("Cc", addresses(a.cc))
	}
	h.SetAddressList("To", addresses(a.to))
	h.SetAddressList("From", []*mail.Address{{Address: a.from}})
	plain, rich := a.bodies()
	var b bytes.Buffer
	w, err := message.CreateWriter(&b, h.Header)
	if err != nil {
		return nil, err
	}
	// The last alternative is the one a client prefers.
	for _, part := range []struct{ mediaType, body string }{{"text/plain", plain}, {"text/html", rich}} {
		var ph message.Header
		ph.Set("Content-Transfer-Encoding", "quoted-printable")
		ph.SetContentType(part.mediaType, map[string]string{"charset": "utf-8"})
		pw, err := w.CreatePart(ph)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(pw, strings.ReplaceAll(part.body, "\n", "\r\n")); err != nil {
			return nil, err
		}
		if err := pw.Close(); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func addresses(list []Person) []*mail.Address {
	out := make([]*mail.Address, len(list))
	for i, p := range list {
		out[i] = &mail.Address{Name: p.Name, Address: p.Address}
	}
	return out
}

// bodies are the message as plain text and as HTML.
func (a answer) bodies() (plain, rich string) {
	plain, rich = render(a.text)
	if strings.TrimSpace(a.parent.Text) == "" {
		return plain + "\n", page(rich)
	}
	when := a.parent.Arrived
	if t, err := time.Parse(time.RFC3339, a.parent.SentAt); err == nil {
		when = t
	}
	wrote := "On " + when.UTC().Format("Mon, 2 Jan 2006 at 15:04 MST") + ", " + a.parent.From.String() + " wrote:"
	earlier := strings.TrimSpace(lineBreaks.Replace(a.parent.Text))
	if a.parent.TextBytes > 0 {
		earlier += "\n[…]"
	}
	plain += "\n\n" + wrote + "\n" + quotation(earlier) + "\n"
	// The class is the one clients fold a quotation away by.
	rich += "\n<div class=\"gmail_quote\">\n<p>" + html.EscapeString(wrote) + "</p>\n<blockquote type=\"cite\" class=\"gmail_quote\">" +
		strings.ReplaceAll(html.EscapeString(earlier), "\n", "<br>\n") + "</blockquote>\n</div>"
	return plain, page(rich)
}

func page(body string) string {
	return "<!DOCTYPE html>\n<html><head><meta charset=\"utf-8\"></head><body>\n" + body + "\n</body></html>\n"
}

var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n")

// quotation is what somebody wrote, each line marked, so that none of it reads
// as anyone else's.
func quotation(text string) string {
	text = strings.TrimSpace(lineBreaks.Replace(text))
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight("> "+l, " ")
	}
	return strings.Join(lines, "\n")
}
